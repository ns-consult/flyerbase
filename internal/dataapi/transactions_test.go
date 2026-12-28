package dataapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// writeAll commits one write per path as one batch and returns the versions.
func writeAll(t *testing.T, a *API, who Principal, writes ...BatchWrite) CommitResult {
	t.Helper()
	r, err := a.Commit(context.Background(), who, CommitRequest{Writes: writes})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func set(path string, n int) BatchWrite {
	return BatchWrite{Op: "set", Path: path, Data: map[string]any{"n": n}}
}

// GET /v1/transactions lists the commits that wrote a document after a
// version, whole, page by page, and says when the log lost some.
func TestTransactionsAfter(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	f := setupTransactions(t, &API{Log: l})
	by := Principal{AuthType: event.AuthWorkload, ID: "w1"}

	first := writeAll(t, f.api, by, set("items/a", 1))
	three := writeAll(t, f.api, by, set("items/b", 1), set("items/a", 2), set("items/c", 1))
	writeAll(t, f.api, by, set("items/b", 2)) // not of a
	next := writeAll(t, f.api, by, set("items/c", 2), set("items/b", 3))
	gone := writeAll(t, f.api, by, BatchWrite{Op: "delete", Path: "items/a"}, set("items/c", 3))
	// One write of two changes nothing: the other is all of the commit.
	alone := writeAll(t, f.api, by, set("items/c", 3), set("items/a", 9))

	got := f.list(t, "items/a", 0, 100)
	if got.More || got.Lost || len(got.Transactions) != 4 {
		t.Fatalf("all of a: %+v", got)
	}
	for i, want := range []struct {
		r     CommitResult
		paths []string
	}{
		{first, []string{"items/a"}},
		{three, []string{"items/b", "items/a", "items/c"}},
		{gone, []string{"items/a", "items/c"}},
		{alone, []string{"items/a"}},
	} {
		tx := got.Transactions[i]
		if tx.TransactionID != want.r.TransactionID || tx.Size != len(want.paths) || !tx.Complete || len(tx.Writes) != len(want.paths) ||
			tx.AuthType != event.AuthWorkload || tx.AuthID != "w1" || time.Since(tx.Time) > time.Minute {
			t.Fatalf("commit %d: %+v, want %v of %+v", i, tx, want.paths, want.r)
		}
		for k, w := range tx.Writes {
			res := want.r.Writes[k]
			if len(want.paths) == 1 {
				res = want.r.Writes[len(want.r.Writes)-1]
			}
			if w.Path != want.paths[k] || w.Version != res.Version || w.EventID != res.EventID {
				t.Fatalf("commit %d, write %d: %+v, want %s in %+v", i, k, w, want.paths[k], res)
			}
		}
	}
	if typ := got.Transactions[2].Writes[0].Type; typ != event.DocumentDeleted {
		t.Errorf("the delete is %s", typ)
	}
	// Neighbors aren't taken for a part of it.
	if c := f.list(t, "items/c", three.Writes[2].Version, 1); len(c.Transactions) != 1 || !c.More || c.Lost ||
		c.Transactions[0].TransactionID != next.TransactionID || len(c.Transactions[0].Writes) != 2 {
		t.Errorf("c after its first: %+v", c)
	}
	// Page by page it is the same list.
	after, n := uint64(0), 0
	for more := true; more; n++ {
		page := f.list(t, "items/a", after, 1)
		if len(page.Transactions) != 1 || page.Transactions[0].Writes[0].EventID != got.Transactions[n].Writes[0].EventID {
			t.Fatalf("page %d: %+v", n, page)
		}
		for _, w := range page.Transactions[0].Writes {
			if w.Path == "items/a" {
				after = w.Version
			}
		}
		more = page.More
	}
	if n != 4 {
		t.Errorf("%d pages", n)
	}
	if e := f.list(t, "items/a", after, 5); e.Transactions == nil || len(e.Transactions) != 0 || e.More || e.Lost {
		t.Errorf("nothing left: %+v", e)
	}
	if e := f.list(t, "nobody/x", 0, 5); e.Transactions == nil || len(e.Transactions) != 0 || e.Lost {
		t.Errorf("no such document: %+v", e)
	}

	// Compaction keeps each document's last event only.
	s, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	for path, last := range map[string]uint64{"items/a": alone.Writes[1].Version, "items/b": next.Writes[1].Version} {
		subj, _ := scope.Document(path)
		if err := s.Purge(ctx, jetstream.WithPurgeSubject(subj), jetstream.WithPurgeSequence(last)); err != nil {
			t.Fatal(err)
		}
	}
	for after, lost := range map[uint64]bool{0: true, first.Writes[0].Version: true, three.Writes[1].Version: true, gone.Writes[0].Version: false} {
		if g := f.list(t, "items/a", after, 5); len(g.Transactions) != 1 || g.Lost != lost {
			t.Errorf("a after %d, compacted: %+v, want lost %v", after, g, lost)
		}
	}
	c := f.list(t, "items/c", 0, 5)
	if len(c.Transactions) != 3 || c.Lost {
		t.Fatalf("c, compacted: %+v", c)
	}
	if tx := c.Transactions[0]; tx.Complete || tx.Size != 3 || len(tx.Writes) != 1 || tx.Writes[0].Path != "items/c" {
		t.Errorf("two of three are gone: %+v", tx)
	}
	if !c.Transactions[1].Complete || c.Transactions[2].Complete {
		t.Errorf("which are whole: %+v", c.Transactions[1:])
	}
	// A new document in a compacted database has lost nothing.
	writeAll(t, f.api, by, set("items/new", 1), set("items/new2", 1))
	if g := f.list(t, "items/new2", 0, 5); len(g.Transactions) != 1 || g.Lost || !g.Transactions[0].Complete {
		t.Errorf("a new one: %+v", g)
	}
	// What is around a commit in part isn't taken for its other half: here the
	// read check of the next one.
	half := writeAll(t, f.api, by, set("items/q1", 1), set("items/q2", 1))
	r, err := f.api.Commit(ctx, by, CommitRequest{
		Reads: []ReadVersion{{Path: "items/q2", Version: half.Writes[1].Version}}, Writes: []BatchWrite{set("items/q1", 2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	subj, _ := scope.Document("items/q1")
	if err := s.Purge(ctx, jetstream.WithPurgeSubject(subj), jetstream.WithPurgeSequence(r.Writes[0].Version)); err != nil {
		t.Fatal(err)
	}
	if g := f.list(t, "items/q2", 0, 5); len(g.Transactions) != 1 || g.Transactions[0].Complete || len(g.Transactions[0].Writes) != 1 {
		t.Errorf("half of a commit before a read check: %+v", g)
	}
	// A write that doesn't name the version before it: something may be gone.
	e, err := event.New(event.DocumentCreated, "documents/items/any", event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, "items/any", commitlog.Any, e); err != nil {
		t.Fatal(err)
	}
	if g := f.list(t, "items/any", 0, 5); len(g.Transactions) != 1 || !g.Lost || g.Transactions[0].TransactionID != "" {
		t.Errorf("a write that names none: %+v", g)
	}

	admin := Claims{Sub: "root", Roles: []string{"admin"}}
	for _, c := range []struct {
		who    Claims
		q      string
		status int
	}{
		{admin, "path=items/a&after=0", 200},
		{Claims{Sub: "u1"}, "path=items/a&after=0", 403},
		{admin, "path=items&after=0", 400},
		{admin, "after=0", 400},
		{admin, "path=items/a", 400},
		{admin, "path=items/a&after=-1", 400},
		{admin, "path=items/a&after=18446744073709551615", 400},
		{admin, "path=items/a&after=0&limit=0", 400},
		{admin, "path=items/a&after=0&limit=101", 400},
		{admin, "path=items/a&after=0&limit=x", 400},
	} {
		if status, _ := f.get(t, c.who, c.q); status != c.status {
			t.Errorf("%s as %s: %d, want %d", c.q, c.who.Sub, status, c.status)
		}
	}
}

// In a sharded database versions name the shard, in the question and the answer.
func TestTransactionsAfterSharded(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	s, err := commitlog.NewSharded(js, scope, 4, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	f := setupTransactions(t, &API{Shards: s})
	by := Principal{AuthType: event.AuthWorkload, ID: "w1"}
	for i := range 6 {
		p := fmt.Sprintf("items/p%d", i)
		a := writeAll(t, f.api, by, set(p, 1), set(p+"/lines/x", 1))
		b := writeAll(t, f.api, by, set(p+"/lines/x", 2), set(p, 2))
		g := f.list(t, p, a.Writes[0].Version, 5)
		if len(g.Transactions) != 1 || g.Lost || g.Transactions[0].TransactionID != b.TransactionID || !g.Transactions[0].Complete ||
			g.Transactions[0].Writes[0].Version != b.Writes[0].Version || g.Transactions[0].Writes[1].Version != b.Writes[1].Version {
			t.Errorf("%s: %+v, want %+v", p, g, b)
		}
	}
}

// A page ends before its limit once it lists very many writes.
func TestTransactionsAfterEndsEarly(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	f := setupTransactions(t, &API{Log: l})
	by := Principal{AuthType: event.AuthWorkload, ID: "w1"}
	for n := range 3 {
		ws := make([]BatchWrite, commitlog.MaxBatch)
		for i := range ws {
			ws[i] = set(fmt.Sprintf("items/%d", i), n)
		}
		writeAll(t, f.api, by, ws...)
	}
	g := f.list(t, "items/250", 0, 100)
	if len(g.Transactions) != 2 || !g.More {
		t.Fatalf("%d commits, more %v", len(g.Transactions), g.More)
	}
	for _, tx := range g.Transactions {
		if !tx.Complete || len(tx.Writes) != commitlog.MaxBatch || tx.Writes[250].Path != "items/250" {
			t.Errorf("a commit of %d writes, complete %v", len(tx.Writes), tx.Complete)
		}
	}
}

// transactionsFixture is a Data API without a projection: listing commits
// needs only the log.
type transactionsFixture struct {
	api *API
	url string
}

const anyoneRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /items/{id} { allow read, write: if true; }
    match /items/{id}/lines/{line} { allow read, write: if true; }
  }
}`

func setupTransactions(t *testing.T, api *API) transactionsFixture {
	t.Helper()
	res, err := firestore.Translate(anyoneRules, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if api.Firestore, err = firestore.LoadManifest(dir); err != nil {
		t.Fatal(err)
	}
	api.Rules, api.Source, api.TrustPayloadHeader = rules.New(rs), "//test", true
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	t.Cleanup(srv.Close)
	return transactionsFixture{api: api, url: srv.URL}
}

func (f transactionsFixture) get(t *testing.T, who Claims, query string) (int, Transactions) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.url+"/v1/transactions?"+query, nil)
	req.Header.Set(PayloadHeader, token(who))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out Transactions
	if res.StatusCode == http.StatusOK {
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return res.StatusCode, out
}

func (f transactionsFixture) list(t *testing.T, path string, after uint64, limit int) Transactions {
	t.Helper()
	q := url.Values{"path": {path}, "after": {fmt.Sprint(after)}, "limit": {fmt.Sprint(limit)}}
	status, out := f.get(t, Claims{Sub: "root", Roles: []string{"admin"}}, q.Encode())
	if status != http.StatusOK {
		t.Fatalf("%s after %d: %d", path, after, status)
	}
	return out
}
