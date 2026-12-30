package projection

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// noon is the time of the first event in these tests.
var noon = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// minute is n minutes after noon.
func minute(n int) time.Time { return noon.Add(time.Duration(n) * time.Minute) }

// past makes a write that says it was made at a time.
func past(typ, path string, at time.Time, data map[string]any) commitlog.Write {
	e, _ := event.New(typ, "documents/"+path, event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"}, event.DocumentData{New: data})
	e.Time = at
	return commitlog.Write{Path: path, Expect: commitlog.Any, Event: e}
}

func appendPast(t *testing.T, l *commitlog.Log, w commitlog.Write) uint64 {
	t.Helper()
	seq, err := l.Append(context.Background(), w.Path, w.Expect, w.Event)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

// titles are the titles of the documents in a generation.
func titles(t *testing.T, st *Store, gen int) map[string]string {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(), `SELECT path, data->>'title' FROM `+Table(gen)+` WHERE NOT deleted`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, title string
		if err := rows.Scan(&p, &title); err != nil {
			t.Fatal(err)
		}
		out[p] = title
	}
	return out
}

func title(s string) map[string]any { return map[string]any{"title": s} }

// history writes three versions of posts/p1 and deletes posts/p2, a minute
// apart, and returns the last sequence.
func history(t *testing.T, l *commitlog.Log) uint64 {
	t.Helper()
	appendPast(t, l, past(event.DocumentCreated, "posts/p1", minute(0), title("one")))
	appendPast(t, l, past(event.DocumentCreated, "posts/p2", minute(1), title("kept")))
	appendPast(t, l, past(event.DocumentUpdated, "posts/p1", minute(2), title("two")))
	appendPast(t, l, past(event.DocumentUpdated, "posts/p1", minute(4), title("three")))
	appendPast(t, l, past(event.DocumentDeleted, "posts/p2", minute(5), nil))
	return appendPast(t, l, past(event.DocumentCreated, "posts/p3", minute(6), title("later")))
}

func TestACopyIsTheDatabaseAsItWas(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	last := history(t, e.log)
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	before := titles(t, e.store, 1)
	durables := consumers(t, e.log)

	c := &Copy{JS: e.log.JS, Scope: scope, Store: e.store, At: minute(3)}
	got, err := c.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"posts/p1": "two", "posts/p2": "kept"}; !maps.Equal(titles(t, e.store, got.Gen), want) {
		t.Errorf("the copy has %v, want %v", titles(t, e.store, got.Gen), want)
	}
	if got.Documents != 2 || len(got.Cuts) != 1 || got.Cuts[0].Last != 3 || got.Cuts[0].Next != 4 || got.Cuts[0].Events != 3 || !got.Cuts[0].LastTime.Equal(minute(2)) {
		t.Errorf("copied %+v", got)
	}

	// The live database, its projection and its consumers are as they were.
	if live, _ := e.store.Live(ctx); live != 1 || !maps.Equal(titles(t, e.store, 1), before) {
		t.Errorf("live is %d with %v, was 1 with %v", live, titles(t, e.store, 1), before)
	}
	if now := consumers(t, e.log); !slices.Equal(now, durables) {
		t.Errorf("consumers %v, were %v", now, durables)
	}
	// It stays as it is when more is written, and can't go live.
	if err := e.store.WaitFor(ctx, appendPast(t, e.log, past(event.DocumentUpdated, "posts/p1", minute(7), title("four"))), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if got := titles(t, e.store, got.Gen)["posts/p1"]; got != "two" {
		t.Errorf("the copy followed the log: %q", got)
	}

	for _, tc := range []struct {
		name string
		c    Copy
		want map[string]string
	}{
		{"at the very time of an event", Copy{At: minute(4)}, map[string]string{"posts/p1": "three", "posts/p2": "kept"}},
		{"before everything", Copy{At: minute(-1)}, map[string]string{}},
		{"after everything", Copy{At: minute(60)}, map[string]string{"posts/p1": "four", "posts/p3": "later"}},
		{"by sequence", Copy{AtSeq: 1}, map[string]string{"posts/p1": "one"}},
		{"in small batches", Copy{At: minute(3), maxBatch: 1}, map[string]string{"posts/p1": "two", "posts/p2": "kept"}},
	} {
		tc.c.JS, tc.c.Scope, tc.c.Store = e.log.JS, scope, e.store
		got, err := tc.c.Run(ctx)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if have := titles(t, e.store, got.Gen); !maps.Equal(have, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, have, tc.want)
		}
	}

	for name, c := range map[string]*Copy{
		"no time":        {JS: e.log.JS, Scope: scope, Store: e.store},
		"a time to come": {JS: e.log.JS, Scope: scope, Store: e.store, At: time.Now().Add(time.Hour)},
	} {
		if _, err := c.Run(ctx); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func consumers(t *testing.T, l *commitlog.Log) []string {
	t.Helper()
	s, err := l.JS.Stream(context.Background(), scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	li := s.ListConsumers(context.Background())
	for c := range li.Info() {
		if c.Config.Durable != "" {
			out = append(out, c.Name)
		}
	}
	slices.Sort(out)
	return out
}

// An atomic batch is in a copy as a whole or not at all, also if its events
// have different times.
func TestACopyNeverSplitsABatch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	appendPast(t, e.log, past(event.DocumentCreated, "posts/p0", minute(0), title("before")))
	var ws []commitlog.Write
	for i, p := range []string{"posts/a", "posts/b", "posts/c"} {
		w := past(event.DocumentCreated, p, minute(1).Add(time.Duration(i)*time.Second), title(p))
		w.Expect, w.Event.TransactionID, w.Event.TransactionSize = 0, "tx1", 3
		ws = append(ws, w)
	}
	if _, err := e.log.AppendBatch(ctx, "tx1", ws, nil); err != nil {
		t.Fatal(err)
	}
	appendPast(t, e.log, past(event.DocumentCreated, "posts/z", minute(2), title("after")))
	for _, tc := range []struct {
		c    Copy
		want int
	}{
		{Copy{At: minute(1).Add(-time.Second)}, 1},
		{Copy{At: minute(1)}, 4},
		{Copy{At: minute(1).Add(1500 * time.Millisecond)}, 4},
		{Copy{AtSeq: 1}, 1}, {Copy{AtSeq: 2}, 4}, {Copy{AtSeq: 3}, 4}, {Copy{AtSeq: 4}, 4}, {Copy{AtSeq: 5}, 5},
	} {
		for _, most := range []int{0, 1} {
			tc.c.JS, tc.c.Scope, tc.c.Store, tc.c.maxBatch = e.log.JS, scope, e.store, most
			got, err := tc.c.Run(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if have := titles(t, e.store, got.Gen); len(have) != tc.want {
				t.Errorf("at %v/%d: %v, want %d documents", tc.c.At, tc.c.AtSeq, have, tc.want)
			}
		}
	}
}

// Once the log is compacted, the old versions come from the archive. Without
// it the copy is refused instead of being wrong.
func TestACopyOfACompactedLog(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	last := history(t, e.log)
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	store := &memStore{}
	archiveUpTo(t, e.log.JS, store, last)
	if _, err := (&archive.Compactor{JS: e.log.JS, Scope: scope, Store: store, Prefix: "arch", Keep: time.Nanosecond}).Pass(ctx); err != nil {
		t.Fatal(err)
	}
	s, _ := e.log.JS.Stream(ctx, scope.Stream())
	if info, _ := s.Info(ctx); info.State.Msgs != 3 {
		t.Fatalf("the compacted log has %d events, want 3", info.State.Msgs)
	}
	appendPast(t, e.log, past(event.DocumentUpdated, "posts/p3", minute(8), title("newer")))

	c := Copy{JS: e.log.JS, Scope: scope, Store: e.store, At: minute(3)}
	if _, err := c.Run(ctx); !errors.Is(err, ErrEventsMissing) {
		t.Errorf("without the archive: %v, want ErrEventsMissing", err)
	}
	if gens, _ := e.store.Generations(ctx); len(gens) != 1 {
		t.Errorf("a copy that failed is still there: %+v", gens)
	}
	c.Archive, c.ArchivePrefix = store, "arch"
	got, err := c.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"posts/p1": "two", "posts/p2": "kept"}; !maps.Equal(titles(t, e.store, got.Gen), want) {
		t.Errorf("the copy has %v, want %v", titles(t, e.store, got.Gen), want)
	}
	// From the archive on into the log.
	c.At = minute(9)
	if got, err = c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"posts/p1": "three", "posts/p3": "newer"}; !maps.Equal(titles(t, e.store, got.Gen), want) {
		t.Errorf("the copy has %v, want %v", titles(t, e.store, got.Gen), want)
	}
	// An archive that begins later can't say what was before.
	for k := range store.objs {
		if strings.Contains(k, fmt.Sprintf("/%020d-", 1)) {
			delete(store.objs, k)
		}
	}
	if _, err := c.Run(ctx); !errors.Is(err, ErrEventsMissing) {
		t.Errorf("with half an archive: %v, want ErrEventsMissing", err)
	}
}

func archiveUpTo(t *testing.T, js jetstream.JetStream, store archive.Store, last uint64) {
	t.Helper()
	actx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan archive.Segment, 100)
	done := make(chan error, 1)
	go func() {
		done <- (&archive.Archiver{JS: js, Scope: scope, Store: store, Prefix: "arch", MaxRecords: 2, MaxAge: 50 * time.Millisecond,
			OnSegment: func(s archive.Segment) { got <- s }}).Run(actx)
	}()
	for {
		select {
		case s := <-got:
			if s.Last >= last {
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				return
			}
		case err := <-done:
			t.Fatalf("the archiver stopped: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("not archived")
		}
	}
}

// Each shard has its own sequences and is cut by itself.
func TestACopyOfAShardedDatabase(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	sh, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	used := map[int]bool{}
	for round, name := range []string{"one", "two", "three"} {
		for i := range 20 {
			p := fmt.Sprintf("posts/s%d", i)
			typ := event.DocumentUpdated
			if round == 0 {
				typ = event.DocumentCreated
			}
			// A shard gets more events than another, so their sequences part.
			if round == 2 && i%3 == 0 {
				typ = event.DocumentDeleted
			}
			w := past(typ, p, minute(10*round+i%10), title(name))
			v, err := sh.Append(ctx, p, commitlog.Any, w.Event)
			if err != nil {
				t.Fatal(err)
			}
			used[v.Shard] = true
			if round < 2 {
				want[p] = name
			}
		}
	}
	if len(used) < 2 {
		t.Fatalf("all documents are on %d shard", len(used))
	}
	got, err := (&Copy{JS: js, Scope: scope, Store: st, Shards: n, At: minute(19)}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if have := titles(t, st, got.Gen); !maps.Equal(have, want) {
		t.Errorf("the copy has %v, want %v", have, want)
	}
	if len(got.Cuts) != n {
		t.Errorf("cuts %+v", got.Cuts)
	}
	if _, err := (&Copy{JS: js, Scope: scope, Store: st, Shards: n, AtSeq: 5}).Run(ctx); err == nil {
		t.Error("a sequence for four shards was taken")
	}
	if err := st.MarkDropping(ctx, got.Gen); err != nil {
		t.Fatal(err)
	}
	if err := (&Supervisor{JS: js, Scope: scope, Store: st, Shards: n}).drop(ctx, got.Gen); err != nil {
		t.Fatalf("drop: %v", err)
	}
}

func TestDiffOfACopy(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	appendPast(t, e.log, past(event.DocumentCreated, "posts/p1/comments/c1", minute(0), title("a comment")))
	appendPast(t, e.log, past(event.DocumentCreated, "posts/same", minute(0), title("same")))
	appendPast(t, e.log, past(event.DocumentCreated, "postscript/x", minute(0), title("x")))
	history(t, e.log)
	appendPast(t, e.log, past(event.DocumentDeleted, "posts/p1/comments/c1", minute(7), nil))
	appendPast(t, e.log, past(event.DocumentUpdated, "posts/same", minute(8), title("same")))
	last := appendPast(t, e.log, past(event.DocumentDeleted, "postscript/x", minute(9), nil))
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := (&Copy{JS: e.log.JS, Scope: scope, Store: e.store, At: minute(3)}).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sel  []Selection
		want string
	}{
		{nil, "posts/p1 changed, posts/p1/comments/c1 gone, posts/p2 gone, posts/p3 new, postscript/x gone"},
		{[]Selection{{Path: "posts"}}, "posts/p1 changed, posts/p2 gone, posts/p3 new"},
		{[]Selection{{Path: "posts/p1"}}, "posts/p1 changed"},
		{[]Selection{{Path: "posts/p1", Below: true}}, "posts/p1 changed, posts/p1/comments/c1 gone"},
		{[]Selection{{Path: "posts", Below: true}}, "posts/p1 changed, posts/p1/comments/c1 gone, posts/p2 gone, posts/p3 new"},
		{[]Selection{{Path: "posts/p2"}, {Path: "postscript"}}, "posts/p2 gone, postscript/x gone"},
		{[]Selection{{Path: "nothing"}}, ""},
	} {
		var all []string
		for after := ""; ; {
			ds, err := e.store.Diff(ctx, got.Gen, tc.sel, after, 2)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range ds {
				all, after = append(all, d.Path+" "+d.Change), d.Path
				if (d.LiveSeq == 0) != (d.Change == DiffGone) || (d.Data == nil) != (d.Change == DiffNew) {
					t.Errorf("%+v", d)
				}
			}
			if len(ds) < 2 {
				break
			}
		}
		if s := strings.Join(all, ", "); s != tc.want {
			t.Errorf("%+v: %s\nwant %s", tc.sel, s, tc.want)
		}
	}
	for _, gen := range []int{1, 99} {
		if _, err := e.store.Diff(ctx, gen, nil, "", 1); err == nil {
			t.Errorf("generation %d is no copy, and there was no error", gen)
		}
	}
}

// An erasure waits for a copy that is being built, since that one can have
// read the document already, and then takes it out of every copy.
func TestErasingFromCopies(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	history(t, e.log)
	c := &Copy{JS: e.log.JS, Scope: scope, Store: e.store, At: minute(3)}
	c.built = func(int) {
		if _, err := e.store.EraseFromCopies(ctx, []string{"posts/p2"}); !errors.Is(err, ErrCopyRunning) {
			t.Errorf("while a copy is built: %v, want ErrCopyRunning", err)
		}
	}
	a, err := c.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c.built = nil
	b, err := c.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.store.EraseFromCopies(ctx, []string{"posts/p2", "posts/none"}); err != nil || n != 2 {
		t.Errorf("erased %d, %v; want 2", n, err)
	}
	for _, gen := range []int{a.Gen, b.Gen} {
		if have := titles(t, e.store, gen); !maps.Equal(have, map[string]string{"posts/p1": "two"}) {
			t.Errorf("generation %d has %v", gen, have)
		}
	}
	if have := titles(t, e.store, 1); len(have) == 0 {
		t.Error("the live generation was touched")
	}
}
