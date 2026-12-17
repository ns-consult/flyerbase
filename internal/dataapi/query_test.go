package dataapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

func (f fixture) query(t *testing.T, who string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.srv.URL+"/v1/query", bytes.NewReader(b))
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

func TestQueryThroughAPI(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct{ who, id string }{{"alice", "a1"}, {"alice", "a2"}, {"bob", "b1"}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, "private", false)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}

	// Alice's own posts: every result passes the owner-only list rule.
	st, out := f.query(t, "alice", map[string]any{
		"collection": "posts", "minVersion": last, "limit": 10,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	docs := out["documents"].([]any)
	if len(docs) != 2 || docs[0].(map[string]any)["path"] != "posts/a1" || out["readAt"].(float64) < last {
		t.Fatalf("%v", out)
	}

	// Paging carries a cursor.
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 1,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 || out["nextCursor"] == nil {
		t.Fatalf("%d %v", st, out)
	}
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 1, "startAfter": out["nextCursor"],
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 || out["documents"].([]any)[0].(map[string]any)["path"] != "posts/a2" {
		t.Fatalf("%d %v", st, out)
	}

	// Without the filter the query could return bob's post: rejected.
	if st, out = f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10}); st != 403 {
		t.Fatalf("%d %v", st, out)
	}
	// The list-page-cap rule forbids pages over 50.
	if st, out = f.query(t, "alice", map[string]any{"collection": "posts",
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}}); st != 403 {
		t.Fatalf("%d %v", st, out)
	}
	// Bad queries are 400, including one that needs an undeclared index.
	for _, q := range []map[string]any{
		{"collection": "posts", "limit": 10, "orderBy": []any{map[string]any{"field": "title"}},
			"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}},
		{"collection": "posts/p1"},
		{"collection": "posts", "where": []any{map[string]any{"field": "a b", "op": "==", "value": 1}}},
		{"collection": "posts", "where": []any{map[string]any{"field": "a", "op": "like", "value": 1}}},
		{"collection": "posts", "limit": 5000},
		{"collection": "posts", "startAfter": "nope"},
		{"collection": "posts", "bogus": true},
	} {
		if st, out = f.query(t, "alice", q); st != 400 {
			t.Errorf("%v: %d %v", q, st, out)
		}
	}
}
