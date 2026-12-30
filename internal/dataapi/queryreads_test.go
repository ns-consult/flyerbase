package dataapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func titled(owner, title string, rank any) map[string]any {
	d := post(owner, "private", false)
	d["title"] = title
	if rank != nil {
		d["body"] = rank // a field that the rules let an update change
	}
	return d
}

// asRead is a query's result as the read of a transaction.
func asRead(q, out map[string]any) map[string]any {
	r := map[string]any{"readAt": out["readAt"]}
	for k, v := range q {
		if k != "aggregations" && k != "consistency" {
			r[k] = v
		}
	}
	if p, ok := out["positions"]; ok {
		r["positions"] = p
	}
	if c, ok := out["nextCursor"]; ok {
		r["until"] = c
	}
	return r
}

// A transaction that read a query commits only if no write since changed what
// the query returns.
func TestTransactionReadsAQuery(t *testing.T) {
	where := func(field, op string, v any) map[string]any {
		return map[string]any{"field": field, "op": op, "value": v}
	}
	mine := where("owner", "==", "alice")
	holds := map[string]any{"collection": "posts", "where": []any{mine, where("title", "==", "hold")}, "limit": 50}
	byRank := func(dir string, limit int) map[string]any {
		return map[string]any{"collection": "posts", "where": []any{mine}, "orderBy": []any{map[string]any{"field": "body", "direction": dir}}, "limit": limit}
	}
	seed := []any{
		w("create", "posts/one", titled("alice", "one", 1)),
		w("create", "posts/three", titled("alice", "three", 3)),
		w("create", "posts/five", titled("alice", "five", 5)),
		w("create", "posts/held", titled("alice", "held", nil)),
		w("create", "posts/one/orders/o1", titled("alice", "held", nil)),
	}
	rank := func(path string, n any) map[string]any { return w("update", path, map[string]any{"body": n}) }
	for _, c := range []struct {
		name  string
		query map[string]any
		who   string // who writes meanwhile, alice if empty
		// meanwhile is written after the query and before the commit.
		meanwhile map[string]any
		conflict  bool
	}{
		{"nothing written", holds, "", nil, false},
		{"a match is created", holds, "", w("create", "posts/h", titled("alice", "hold", nil)), true},
		{"a document starts to match", holds, "", w("update", "posts/held", map[string]any{"title": "hold"}), true},
		{"another is created beside it", holds, "", w("create", "posts/h", titled("alice", "held", nil)), false},
		{"another collection", holds, "", w("create", "posts/one/orders/hold", titled("alice", "hold", nil)), false},
		{"below the collection", holds, "", w("create", "posts/one/posts/h", titled("alice", "hold", nil)), false},
		{"one that the caller may not list", holds, "bob", w("create", "posts/h", titled("bob", "hold", nil)), false},
		{"one that the caller may not list, of a query without an owner", map[string]any{"collection": "posts", "where": []any{where("title", "==", "hold")}, "limit": 50}, "bob", w("create", "posts/h", titled("bob", "hold", nil)), false},
		{"one that the caller may list, of a query without an owner", map[string]any{"collection": "posts", "where": []any{where("title", "==", "hold")}, "limit": 50}, "", w("create", "posts/h", titled("alice", "hold", nil)), true},
		{"a document in it stops matching", map[string]any{"collection": "posts", "where": []any{mine, where("title", "==", "one")}, "limit": 50}, "", w("update", "posts/one", map[string]any{"title": "x"}), true},
		{"a document in it is deleted", byRank("asc", 10), "", w("delete", "posts/three", nil), true},
		{"a document in it changes elsewhere", byRank("asc", 10), "", w("update", "posts/three", map[string]any{"title": "x"}), true},
		{"sorts into a result cut by its limit", byRank("asc", 2), "", w("create", "posts/two", titled("alice", "two", 2)), true},
		{"sorts after a result cut by its limit", byRank("asc", 2), "", w("create", "posts/four", titled("alice", "four", 4)), false},
		{"moves behind the limit", byRank("asc", 2), "", rank("posts/three", 9), true},
		{"moves before the limit", byRank("asc", 2), "", rank("posts/five", 0), true},
		{"descending, sorts in", byRank("desc", 2), "", w("create", "posts/four", titled("alice", "four", 4)), true},
		{"descending, sorts after", byRank("desc", 2), "", w("create", "posts/two", titled("alice", "two", 2)), false},
		{"sorts last, and the limit wasn't reached", byRank("asc", 5), "", w("create", "posts/nine", titled("alice", "nine", 9)), true},
		{"a collection group", map[string]any{"collectionGroup": "comments", "where": []any{mine, where("title", "==", "hold")}, "limit": 50}, "", w("create", "posts/one/comments/h", titled("alice", "hold", nil)), true},
		{"a count", map[string]any{"collection": "posts", "where": holds["where"], "limit": 50, "aggregations": []any{map[string]any{"alias": "n", "op": "count"}}}, "", w("create", "posts/h", titled("alice", "hold", nil)), true},
		{"a sum of others", map[string]any{"collection": "posts", "where": holds["where"], "limit": 50, "aggregations": []any{map[string]any{"alias": "n", "op": "sum", "field": "body"}}}, "", w("create", "posts/h", titled("alice", "held", 7)), false},
	} {
		for _, writes := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, writes=%v", c.name, writes), func(t *testing.T) {
				t.Parallel()
				f := setup(t)
				f.api.AllowUnindexed = true
				if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": seed}); st != 200 {
					t.Fatal(st, out)
				}
				q := map[string]any{"consistency": "strong"}
				for k, v := range c.query {
					q[k] = v
				}
				path := "/v1/query"
				if q["aggregations"] != nil {
					path = "/v1/aggregate"
				}
				st, res := f.post(t, "alice", path, q)
				if st != 200 {
					t.Fatal(st, res)
				}
				if c.meanwhile != nil {
					who := c.who
					if who == "" {
						who = "alice"
					}
					if st, out := f.post(t, who, "/v1/batch", map[string]any{"writes": []any{c.meanwhile}}); st != 200 {
						t.Fatal(st, out)
					}
				}
				tx := map[string]any{"queries": []any{asRead(q, res)}, "writes": []any{}}
				if writes {
					tx["writes"] = []any{w("update", "posts/one/orders/o1", map[string]any{"title": "released"})}
				}
				want := 200
				if c.conflict {
					want = 409
				}
				st, out := f.post(t, "alice", "/v1/transactions/commit", tx)
				if st != want {
					t.Fatalf("%d %v, want %d", st, out, want)
				}
				if c.conflict {
					// Whoever runs it again reads the query from there on.
					if p := c.meanwhile["path"]; out["path"] != p || out["version"] == nil {
						t.Errorf("the conflict names %v at %v, want %v", out["path"], out["version"], p)
					}
				}
				_, o := f.do(t, call{who: "alice", method: "GET", path: "posts/one/orders/o1?consistency=strong"})
				state := "held"
				if writes && !c.conflict {
					state = "released"
				}
				if got := o["data"].(map[string]any)["title"]; got != state {
					t.Errorf("the order is %v, want %v", got, state)
				}
			})
		}
	}
}

func TestQueryReadRequests(t *testing.T) {
	f := setup(t)
	write := []any{w("create", "posts/a", titled("alice", "a", nil))}
	q := func(more map[string]any) map[string]any {
		r := map[string]any{"collection": "posts", "readAt": 0}
		for k, v := range more {
			r[k] = v
		}
		return r
	}
	for _, c := range []struct {
		name   string
		path   string
		query  map[string]any
		status int
	}{
		{"in a batch", "/v1/batch", q(nil), 400},
		{"a query that can't be", "/v1/transactions/commit", q(map[string]any{"where": []any{map[string]any{"field": "a", "op": "~", "value": 1}}}), 400},
		{"a cursor that can't be", "/v1/transactions/commit", q(map[string]any{"until": "?"}), 400},
		{"another number of shards", "/v1/transactions/commit", q(map[string]any{"positions": []any{1, 2}}), 400},
		{"after the end of the log", "/v1/transactions/commit", q(map[string]any{"readAt": 1000}), 409},
		{"in order", "/v1/transactions/commit", q(nil), 200},
	} {
		if st, out := f.post(t, "alice", c.path, map[string]any{"queries": []any{c.query}, "writes": write}); st != c.status {
			t.Errorf("%s: %d %v, want %d", c.name, st, out, c.status)
		}
	}
}

// An event's old document has no types, so a NaN in it looks like the text.
func TestQueryReadOfNaN(t *testing.T) {
	f := setup(t)
	f.api.AllowUnindexed = true
	nan := w("create", "posts/nan", titled("alice", "n", "NaN"))
	nan["types"] = map[string]any{"body": "double"}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{nan}}); st != 200 {
		t.Fatal(st, out)
	}
	q := map[string]any{"collection": "posts", "limit": 50, "where": []any{
		map[string]any{"field": "body", "op": "==", "value": "NaN", "types": map[string]any{"value": "double"}},
	}}
	q["consistency"] = "strong"
	st, res := f.post(t, "alice", "/v1/query", q)
	if st != 200 || len(res["documents"].([]any)) != 1 {
		t.Fatal(st, res)
	}
	if st, out := f.do(t, call{who: "alice", method: "DELETE", path: "posts/nan"}); st >= 300 {
		t.Fatal(st, out)
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", map[string]any{"queries": []any{asRead(q, res)}, "writes": []any{}}); st != 409 {
		t.Fatalf("%d %v, want 409", st, out)
	}
}

// A transaction that has been open for too long beside a busy collection fails
// rather than read the log without end.
func TestQueryReadBesideTooMuch(t *testing.T) {
	f := setup(t)
	for i := range 5 {
		var ws []any
		for j := range maxQueryChanges/5 + 1 {
			ws = append(ws, w("create", fmt.Sprintf("posts/p%d-%d", i, j), titled("alice", "other", nil)))
		}
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": ws}); st != 200 {
			t.Fatal(st, out)
		}
	}
	read := func(readAt int) (int, map[string]any) {
		return f.post(t, "alice", "/v1/transactions/commit", map[string]any{"writes": []any{}, "queries": []any{map[string]any{
			"collection": "posts", "limit": 50, "readAt": readAt,
			"where": []any{map[string]any{"field": "title", "op": "==", "value": "hold"}},
		}}})
	}
	if st, out := read(0); st != 409 {
		t.Errorf("%d %v, want 409", st, out)
	}
	if st, out := read(500); st != 200 {
		t.Errorf("fewer writes: %d %v, want 200", st, out)
	}
}

// Repeating a commit with its key returns the first one's result, although what
// it wrote changed the result of its own query.
func TestRepeatOfATransactionWithAQuery(t *testing.T) {
	f := setup(t)
	tx := map[string]any{
		"queries":        []any{map[string]any{"collection": "posts", "readAt": 0, "limit": 50}},
		"writes":         []any{w("create", "posts/a", titled("alice", "a", nil))},
		"idempotencyKey": "0123456789abcdef0123456789abcdef",
	}
	st, first := f.post(t, "alice", "/v1/transactions/commit", tx)
	if st != 200 {
		t.Fatal(st, first)
	}
	st, again := f.post(t, "alice", "/v1/transactions/commit", tx)
	if st != 200 || versions(again)[0] != versions(first)[0] {
		t.Fatalf("%d %v, want %v", st, again, first)
	}
	tx["idempotencyKey"] = "another-0123456789abcdef01234567"
	tx["writes"] = []any{w("create", "posts/b", titled("alice", "b", nil))}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", tx); st != 409 {
		t.Fatalf("another transaction: %d %v, want 409", st, out)
	}
}

// An erased document's event doesn't say what the document was. It may have been
// in the result.
func TestErasureChangesAQuery(t *testing.T) {
	f := setup(t)
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/a", titled("alice", "a", nil))}}); st != 200 {
		t.Fatal(st, out)
	}
	at, _ := f.log.Head(t.Context())
	if _, err := f.api.Erase(t.Context(), Principal{AuthType: event.AuthSystem}, "posts/a", at); err != nil {
		t.Fatal(err)
	}
	st, out := f.post(t, "alice", "/v1/transactions/commit", map[string]any{"writes": []any{}, "queries": []any{map[string]any{"collection": "posts", "readAt": at}}})
	if st != 409 || out["path"] != nil {
		t.Fatalf("%d %v, want a 409 that names nothing", st, out)
	}
}

// On a sharded database a transaction writes to one shard, and its queries must
// be answered by that one too. One that writes nothing may query them all.
func TestQueryReadsOnShards(t *testing.T) {
	f := setupSharded(t)
	f.api.AllowUnindexed = true
	comments := map[string]any{"collection": "posts/a/comments", "consistency": "strong", "limit": 50, "where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}}
	all := map[string]any{"collection": "posts", "consistency": "strong", "limit": 50, "where": comments["where"]}
	run := func(q map[string]any) map[string]any {
		t.Helper()
		st, out := f.postJSON(t, "alice", "/v1/query", q)
		if st != 200 {
			t.Fatal(st, out)
		}
		return asRead(q, out)
	}
	commit := func(want int, name string, q map[string]any, writes ...any) {
		t.Helper()
		if writes == nil {
			writes = []any{}
		}
		if st, out := f.postJSON(t, "alice", "/v1/transactions/commit", map[string]any{"queries": []any{q}, "writes": writes}); st != want {
			t.Errorf("%s: %d %v, want %d", name, st, out, want)
		}
	}
	create := func(path string) {
		t.Helper()
		if st, out := f.postJSON(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", path, titled("alice", "x", nil))}}); st != 200 {
			t.Fatal(st, out)
		}
	}
	other := otherShardPost(t)
	c, a := run(comments), run(all)
	commit(200, "below one document", c, w("create", "posts/a", titled("alice", "a", nil)))
	commit(400, "all shards", a, w("create", "posts/a/x/y", titled("alice", "a", nil)))
	commit(400, "another shard", c, w("create", other, titled("alice", "a", nil)))
	commit(409, "all shards, after a write, without writes", a)
	c, a = run(comments), run(all)
	commit(200, "all shards, without writes", a)
	create("posts/a/comments/c1")
	commit(409, "a new comment", c, w("update", "posts/a", map[string]any{"title": "b"}))
	commit(200, "a comment is no post", a)
	create(other)
	commit(409, "one shard of all", a)
}

// A transaction with a query commits beside clients that write to other
// collections all the time. Each of its tries needs a moment in which none does.
func TestQueryReadsBesideOtherWriters(t *testing.T) {
	f := setup(t)
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	var others atomic.Int64
	for i := range 4 {
		wg.Go(func() {
			for n := 0; ctx.Err() == nil; n++ {
				if _, err := f.api.Create(ctx, alice, fmt.Sprintf("posts/x/orders/%d-%d", i, n), titled("alice", "x", nil), ""); err == nil {
					others.Add(1)
				}
			}
		})
	}
	began, took := time.Now(), time.Duration(0)
	for i := range 50 {
		s := time.Now()
		end, err := f.log.LastFromLeader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.api.Commit(ctx, alice, CommitRequest{
			Queries: []QueryRead{{Query: query.Query{Collection: "posts", Where: []query.Filter{{Field: "title", Op: "==", Value: fmt.Sprint(i)}}, Limit: 50}, ReadAt: end}},
			Writes:  []BatchWrite{{Op: "create", Path: fmt.Sprintf("posts/%d", i), Data: titled("alice", fmt.Sprint(i), nil)}},
		})
		if err != nil {
			t.Errorf("commit %d: %v", i, err)
		}
		took = max(took, time.Since(s))
	}
	t.Logf("%.0f other writes a second, slowest commit %v", float64(others.Load())/time.Since(began).Seconds(), took)
	stop()
	wg.Wait()
}

// TestEmptyChecksUnderFailures runs clients that each look for a post with a
// title and create one only if there is none, under the faults of
// TestWritesUnderFailures. No title may have two. Other clients write to the same
// collection meanwhile.
func TestEmptyChecksUnderFailures(t *testing.T) {
	if testing.Short() {
		t.Skip("fault test")
	}
	faults.EachSeed(t, []uint64{1, 2, 3}, 4*time.Second, emptyChecksUnderFailures)
}

func emptyChecksUnderFailures(t *testing.T, rng *rand.Rand, dur time.Duration) {
	pool := testenv.Postgres(t)
	ctx := context.Background()
	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	if err := (&commitlog.Log{JS: admin, Scope: scope}).Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	matLog := &lastLines{n: 20}
	mctx, stopMat := context.WithCancel(ctx)
	matDone := make(chan struct{})
	go func() {
		defer close(matDone)
		_ = (&projection.Materializer{JS: admin, Scope: scope, Store: st, Gen: 1, Logger: slog.New(matLog)}).Run(mctx)
	}()
	t.Cleanup(func() { stopMat(); <-matDone })
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	proxies := faults.Proxies(t, c)
	_, js := faults.ConnectVia(t, proxies)
	l := &commitlog.Log{JS: js, Scope: scope, Timeout: 300 * time.Millisecond, Retries: 2}
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Post": "posts"}}
	api := &API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default", AllowUnindexed: true}
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}
	if _, err := api.Create(ctx, alice, "posts/first", titled("alice", "first", nil), ""); err != nil {
		t.Fatal(err)
	}
	waitProjection(t, st, admin, matLog)

	runCtx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	var title, committed, conflicts, found atomic.Int64
	workCtx, stopWork := context.WithCancel(ctx)
	defer stopWork()
	var wg sync.WaitGroup
	seeds := make([]*rand.Rand, 8)
	for i := range seeds {
		seeds[i] = rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64()))
	}
	for i, r := range seeds {
		wg.Go(func() {
			for n := 0; workCtx.Err() == nil; n++ {
				if i >= 6 { // a writer that checks nothing, with titles of its own
					opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					_, _ = api.Create(opCtx, alice, fmt.Sprintf("posts/w%d-%d", i, n), titled("alice", fmt.Sprintf("w%d-%d", i, n), nil), "")
					cancel()
					time.Sleep(time.Duration(r.IntN(5)) * time.Millisecond)
					continue
				}
				want := fmt.Sprint(title.Load())
				q := query.Query{Collection: "posts", Where: []query.Filter{{Field: "owner", Op: "==", Value: "alice"}, {Field: "title", Op: "==", Value: want}}, Limit: 50}
				opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				res, err := api.Query(opCtx, alice, QueryRequest{Query: q})
				if err != nil {
					cancel()
					continue
				}
				if len(res.Documents) > 0 {
					cancel()
					found.Add(1)
					title.CompareAndSwap(atoi(want), atoi(want)+1)
					continue
				}
				_, err = api.Commit(opCtx, alice, CommitRequest{
					Queries:        []QueryRead{{Query: q, ReadAt: res.ReadAt, Until: res.NextCursor}},
					Writes:         []BatchWrite{{Op: "create", Path: fmt.Sprintf("posts/c%d-%d", i, n), Data: titled("alice", want, nil)}},
					IdempotencyKey: fmt.Sprintf("key-%d-%d", i, n),
				})
				cancel()
				switch {
				case err == nil:
					committed.Add(1)
				case errors.Is(err, ErrConflict):
					conflicts.Add(1)
				}
			}
		})
	}
	nemesisDone := make(chan struct{})
	go func() { defer close(nemesisDone); apiNemesis(runCtx, t, rng, c, admin, proxies) }()
	<-nemesisDone
	for _, p := range proxies {
		p.Down(false)
	}
	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)
	// On a slow machine little gets through beside the failures.
	enough := func() bool { return committed.Load() >= 20 && conflicts.Load() >= 20 }
	for end := time.Now().Add(time.Minute); !enough() && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	stopWork()
	wg.Wait()

	al := &commitlog.Log{JS: admin, Scope: scope}
	end, err := al.LastFromLeader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]string{}
	for after := uint64(0); ; {
		ch, ok, err := al.NextChange(ctx, commitlog.Documents{Collection: "posts"}, after, end)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		after = ch.Seq
		dd, err := ch.Event.Document()
		if err != nil {
			t.Fatal(err)
		}
		k := dd.New["title"].(string)
		if p, dup := by[k]; dup {
			t.Errorf("title %s has two posts, %s and %s at %d", k, p, ch.Path, ch.Seq)
		}
		by[k] = ch.Path
	}
	t.Logf("%d created, %d conflicts, %d found one", committed.Load(), conflicts.Load(), found.Load())
	if !enough() {
		t.Error("too few to prove anything")
	}
}

func atoi(s string) int64 {
	var n int64
	_, _ = fmt.Sscan(s, &n)
	return n
}
