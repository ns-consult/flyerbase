package dataapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

// Postgres can't store a NUL: a write that holds one is refused before it
// is logged, and a query that holds one is a bad request, not a failure.
func TestNULRefused(t *testing.T) {
	f := setup(t)
	if st, out := f.do(t, call{method: "PUT", path: "posts/ok", who: "alice", body: post("alice", "public", true)}); st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("%d %v", st, out)
	}
	with := func(data map[string]any) map[string]any {
		m := post("alice", "public", true)
		for k, v := range data {
			m[k] = v
		}
		return m
	}
	batch := func(w map[string]any) (int, map[string]any) {
		return f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w}})
	}
	for what, w := range map[string]map[string]any{
		"a value":        {"op": "set", "path": "posts/n", "data": with(map[string]any{"title": "a\x00"})},
		"a nested value": {"op": "set", "path": "posts/n", "data": with(map[string]any{"m": map[string]any{"l": []any{"\x00"}}})},
		"a nested key":   {"op": "set", "path": "posts/n", "data": with(map[string]any{"m": map[string]any{"\x00": 1}})},
		"a key":          {"op": "set", "path": "posts/n", "data": with(map[string]any{"k\x00": 1})},
		"a path":         {"op": "set", "path": "posts/n\x00", "data": with(nil)},
		"a transform": {"op": "update", "path": "posts/ok", "data": map[string]any{},
			"transforms": []any{map[string]any{"field": "tags", "op": "arrayUnion", "value": []any{"\x00"}}}},
	} {
		st, out := batch(w)
		if msg, _ := json.Marshal(out); st != http.StatusBadRequest || !strings.Contains(string(msg), "NUL") {
			t.Errorf("%s: %d %v", what, st, out)
		}
	}
	if st, out := batch(map[string]any{"op": "set", "path": "posts/lit", "data": with(map[string]any{"title": `\u0000`})}); st != http.StatusOK {
		t.Errorf("a string that spells the escape: %d %v", st, out)
	}

	cursor := query.Cursor{Values: []json.RawMessage{json.RawMessage(`"\u0000"`)}, Path: "posts/a"}.Encode()
	for what, q := range map[string]map[string]any{
		"a filter":        {"collection": "posts", "where": []any{map[string]any{"field": "title", "op": "==", "value": "\x00"}}},
		"a nested filter": {"collection": "posts", "where": []any{map[string]any{"or": []any{map[string]any{"field": "title", "op": "in", "value": []any{"\x00"}}}}}},
		"a collection":    {"collection": "posts/a\x00/c"},
		"a cursor":        {"collection": "posts", "orderBy": []any{map[string]any{"field": "title"}}, "startAt": cursor},
	} {
		st, out := f.query(t, "alice", q)
		if msg, _ := json.Marshal(out); st != http.StatusBadRequest || !strings.Contains(string(msg), "NUL") {
			t.Errorf("a query with %s: %d %v", what, st, out)
		}
	}
}
