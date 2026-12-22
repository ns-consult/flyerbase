package dataapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

func (f fixture) post(t *testing.T, who, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.srv.URL+path, bytes.NewReader(b))
	if who != "" {
		req.Header.Set(PayloadHeader, token(Claims{Sub: who}))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func w(op, path string, data map[string]any) map[string]any {
	m := map[string]any{"op": op, "path": path}
	if data != nil {
		m["data"] = data
	}
	return m
}

func versions(out map[string]any) []uint64 {
	var vs []uint64
	for _, r := range out["writes"].([]any) {
		vs = append(vs, uint64(r.(map[string]any)["version"].(float64)))
	}
	return vs
}

func TestBatch(t *testing.T) {
	f := setup(t)
	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{
		w("create", "posts/a1", post("alice", "private", false)),
		w("create", "posts/a2", post("alice", "private", false)),
		w("set", "posts/a3", post("alice", "private", false)),
	}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	vs := versions(out)
	if len(vs) != 3 || vs[1] != vs[0]+1 || vs[2] != vs[0]+2 || out["transactionId"] == "" {
		t.Fatalf("%v", out)
	}
	ev, _, _, _ := f.log.Current(t.Context(), "posts/a2")
	if ev.TransactionID != out["transactionId"] || ev.TransactionSize != 3 {
		t.Fatalf("%+v", ev)
	}

	before, _ := f.log.Head(t.Context())
	cases := []struct {
		name   string
		status int
		body   map[string]any
	}{
		{"one write denied", 403, map[string]any{"writes": []any{
			w("update", "posts/a1", map[string]any{"title": "x"}),
			w("create", "posts/b1", post("bob", "private", false)),
		}}},
		{"stale version", 409, map[string]any{"writes": []any{
			w("update", "posts/a1", map[string]any{"title": "x"}),
			map[string]any{"op": "delete", "path": "posts/a2", "ifVersion": vs[1] - 1},
		}}},
		{"create over existing", 409, map[string]any{"writes": []any{w("create", "posts/a1", post("alice", "private", false))}}},
		{"same path twice", 400, map[string]any{"writes": []any{w("delete", "posts/a1", nil), w("delete", "posts/a1", nil)}}},
		{"empty", 400, map[string]any{"writes": []any{}}},
		{"bad op", 400, map[string]any{"writes": []any{w("upsert", "posts/a1", nil)}}},
		{"reads not allowed in a batch", 400, map[string]any{"reads": []any{map[string]any{"path": "posts/a1", "version": vs[0]}}, "writes": []any{w("delete", "posts/a1", nil)}}},
	}
	for _, c := range cases {
		if st, out := f.post(t, "alice", "/v1/batch", c.body); st != c.status {
			t.Errorf("%s: %d %v", c.name, st, out)
		}
	}
	if after, _ := f.log.Head(t.Context()); after != before {
		t.Fatalf("failed batches wrote to the log: %d -> %d", before, after)
	}
}

func TestTransaction(t *testing.T) {
	f := setup(t)
	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{
		w("create", "posts/a1", post("alice", "private", false)),
		w("create", "posts/a2", post("alice", "private", false)),
	}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	vs := versions(out)

	// Read a1 and a2, write a1: commits.
	tx := func(readA2 uint64) map[string]any {
		return map[string]any{
			"reads":  []any{map[string]any{"path": "posts/a1", "version": vs[0]}, map[string]any{"path": "posts/a2", "version": readA2}},
			"writes": []any{w("update", "posts/a1", map[string]any{"title": "from tx"})},
		}
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", tx(vs[1])); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	// The same transaction again: a1 has moved on.
	if st, out := f.post(t, "alice", "/v1/transactions/commit", tx(vs[1])); st != 409 {
		t.Fatalf("%d %v", st, out)
	}
	// a2 changes; a transaction that read the old a2 fails.
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/a2?updateMask=title", body: map[string]any{"title": "moved"}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	cur, _ := f.log.Version(t.Context(), "posts/a1")
	stale := map[string]any{
		"reads":  []any{map[string]any{"path": "posts/a1", "version": cur}, map[string]any{"path": "posts/a2", "version": vs[1]}},
		"writes": []any{w("update", "posts/a1", map[string]any{"title": "again"})},
	}
	// The reply names the read that moved and its version in the log, so
	// a retry can read at least that.
	a2now, _ := f.log.Version(t.Context(), "posts/a2")
	if st, out := f.post(t, "alice", "/v1/transactions/commit", stale); st != 409 || out["path"] != "posts/a2" || out["version"] != float64(a2now) {
		t.Fatalf("%d %v, want posts/a2 at %d", st, out, a2now)
	}
	// A write to a document the transaction did not read is no conflict.
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/other", post("alice", "private", false))}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	a2, _ := f.log.Version(t.Context(), "posts/a2")
	fresh := map[string]any{
		"reads":  []any{map[string]any{"path": "posts/a1", "version": cur}, map[string]any{"path": "posts/a2", "version": a2}},
		"writes": []any{w("update", "posts/a1", map[string]any{"title": "again"})},
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", fresh); st != 200 {
		t.Fatalf("unrelated write made the transaction conflict: %d %v", st, out)
	}
	// Reading a document that does not exist (version 0) is a valid read.
	ok := map[string]any{
		"reads":  []any{map[string]any{"path": "posts/none", "version": 0}},
		"writes": []any{w("create", "posts/a3", post("alice", "private", false))},
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", ok); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
}

// A deleted document reads as missing (version 0), so creating it again and
// transactions that read it as missing must work, while a write in between
// still conflicts.
func TestDeletedDocumentIsMissing(t *testing.T) {
	f := setup(t)
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/d1", post("alice", "private", false))}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("delete", "posts/d1", nil)}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	// Read posts/d1 as missing, write posts/d2: commits.
	tx := map[string]any{
		"reads":  []any{map[string]any{"path": "posts/d1", "version": 0}},
		"writes": []any{w("create", "posts/d2", post("alice", "private", false))},
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", tx); st != 200 {
		t.Fatalf("read of a deleted document: %d %v", st, out)
	}
	// Read as missing and create it again in the same transaction.
	again := map[string]any{
		"reads":  []any{map[string]any{"path": "posts/d1", "version": 0}},
		"writes": []any{w("set", "posts/d1", post("alice", "private", false))},
	}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", again); st != 200 {
		t.Fatalf("re-create of a deleted document: %d %v", st, out)
	}
	// Now it exists: the same transaction conflicts.
	if st, out := f.post(t, "alice", "/v1/transactions/commit", again); st != 409 {
		t.Fatalf("stale missing read: %d %v", st, out)
	}
	// create (ifVersion 0) after a delete works too.
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("delete", "posts/d2", nil)}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/d2", post("alice", "private", false))}}); st != 200 {
		t.Fatalf("create after delete: %d %v", st, out)
	}
}

// A transaction that only reads is checked against the log: it commits
// while every read is current, and conflicts once one has moved, even
// though nothing is written.
func TestReadOnlyTransaction(t *testing.T) {
	f := setup(t)
	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{
		w("create", "posts/r1", post("alice", "private", false)),
		w("create", "posts/r2", post("alice", "private", false)),
		w("create", "posts/gone", post("alice", "private", false)),
	}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	vs := versions(out)
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("delete", "posts/gone", nil)}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	read := func(path string, v uint64) map[string]any { return map[string]any{"path": path, "version": v} }
	before, _ := f.log.Head(t.Context())
	current := map[string]any{"reads": []any{read("posts/r1", vs[0]), read("posts/r2", vs[1]), read("posts/none", 0), read("posts/gone", 0)}, "writes": []any{}}
	if st, out := f.post(t, "alice", "/v1/transactions/commit", current); st != 200 || len(out["writes"].([]any)) != 0 {
		t.Fatalf("current reads: %d %v", st, out)
	}
	if after, _ := f.log.Head(t.Context()); after != before {
		t.Fatalf("a read-only transaction wrote to the log: %d -> %d", before, after)
	}

	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/r2?updateMask=title", body: map[string]any{"title": "moved"}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	cases := []struct {
		name   string
		who    string
		status int
		reads  []any
	}{
		{"a read document moved", "alice", 409, []any{read("posts/r1", vs[0]), read("posts/r2", vs[1])}},
		{"read as missing, now exists", "alice", 409, []any{read("posts/r1", 0)}},
		{"read as existing, now deleted", "alice", 409, []any{read("posts/gone", vs[2])}},
		{"the get rule denies", "bob", 403, []any{read("posts/r1", vs[0])}},
		{"read twice", "alice", 400, []any{read("posts/r1", vs[0]), read("posts/r1", vs[0])}},
		{"not a document path", "alice", 400, []any{read("posts", 0)}},
	}
	for _, c := range cases {
		if st, out := f.post(t, c.who, "/v1/transactions/commit", map[string]any{"reads": c.reads, "writes": []any{}}); st != c.status {
			t.Errorf("%s: %d %v", c.name, st, out)
		}
	}
	// No reads and no writes is still an empty batch.
	if st, out := f.post(t, "alice", "/v1/transactions/commit", map[string]any{"writes": []any{}}); st != 400 {
		t.Errorf("empty: %d %v", st, out)
	}
}
