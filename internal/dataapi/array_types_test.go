package dataapi

import (
	"maps"
	"reflect"
	"strings"
	"testing"
)

// TestArrayTransformsKeepTypes: a timestamp in a list stays one when a
// transform changes the list, and a new element brings its own types.
func TestArrayTransformsKeepTypes(t *testing.T) {
	const t1, t2 = "2026-01-02T03:04:05.000000Z", "2026-01-02T03:04:06.000000Z"
	f := setup(t)
	p := post("alice", "private", false)
	p["body"] = map[string]any{"log": []any{t1, "x", map[string]any{"at": t2, "by": "posts/a"}, "NaN"}}
	write := func(op map[string]any) {
		t.Helper()
		op["path"] = "posts/at1"
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{op}}); st != 200 {
			t.Fatalf("%d %v", st, out)
		}
	}
	check := func(log []any, types map[string]string) {
		t.Helper()
		st, out := f.do(t, call{who: "alice", method: "GET", path: "posts/at1?consistency=strong"})
		if st != 200 {
			t.Fatalf("%d %v", st, out)
		}
		if got := out["data"].(map[string]any)["body"].(map[string]any)["log"]; !reflect.DeepEqual(got, log) {
			t.Errorf("log %v, want %v", got, log)
		}
		got := map[string]string{}
		for k, v := range out["types"].(map[string]any) {
			got[strings.TrimPrefix(k, "body.log.")] = v.(string)
		}
		if !maps.Equal(got, types) {
			t.Errorf("types %v, want %v", got, types)
		}
	}
	transform := func(op string, types map[string]string, v ...any) {
		t.Helper()
		tr := map[string]any{"field": "body.log", "op": op, "value": v}
		if types != nil {
			tr["types"] = types
		}
		write(map[string]any{"op": "update", "transforms": []any{tr}})
	}
	entry := map[string]any{"at": t2, "by": "posts/a"}
	write(map[string]any{"op": "create", "data": p, "types": map[string]string{
		"body.log.0": "timestamp", "body.log.2.at": "timestamp", "body.log.2.by": "reference", "body.log.3": "double",
	}})

	// Plain values beside typed ones; "NaN" the text isn't NaN the number.
	transform("arrayUnion", nil, "y", "x", "NaN")
	check([]any{t1, "x", entry, "NaN", "y", "NaN"}, map[string]string{"0": "timestamp", "2.at": "timestamp", "2.by": "reference", "3": "double"})
	// Typed ones: one that is there, the same text as a text, and a new one.
	transform("arrayUnion", map[string]string{"value.0": "timestamp", "value.2.at": "timestamp"}, t1, t1, map[string]any{"at": t1})
	check([]any{t1, "x", entry, "NaN", "y", "NaN", t1, map[string]any{"at": t1}},
		map[string]string{"0": "timestamp", "2.at": "timestamp", "2.by": "reference", "3": "double", "7.at": "timestamp"})
	// What is removed is only the value of that type, and the rest move up with their types.
	transform("arrayRemove", map[string]string{"value.0": "timestamp"}, t1, "x", "NaN")
	check([]any{entry, "NaN", "y", t1, map[string]any{"at": t1}},
		map[string]string{"0.at": "timestamp", "0.by": "reference", "1": "double", "4.at": "timestamp"})
	// A list that the same write replaces has the write's types.
	write(map[string]any{
		"op": "merge", "data": map[string]any{"body": map[string]any{"log": []any{t2}}}, "types": map[string]string{"body.log.0": "timestamp"},
		"transforms": []any{map[string]any{"field": "body.log", "op": "arrayUnion", "value": []any{"z"}}},
	})
	check([]any{t2, "z"}, map[string]string{"0": "timestamp"})

	for name, tr := range map[string]map[string]any{
		"no such element": {"op": "arrayUnion", "value": []any{t1}, "types": map[string]string{"value.1": "timestamp"}},
		"wrong shape":     {"op": "arrayUnion", "value": []any{"x"}, "types": map[string]string{"value.0": "timestamp"}},
		"not a list":      {"op": "increment", "value": 1, "types": map[string]string{"value": "double"}},
	} {
		tr["field"] = "body.log"
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{map[string]any{"op": "update", "path": "posts/at1", "transforms": []any{tr}}}}); st != 400 {
			t.Errorf("%s: %d %v", name, st, out)
		}
	}
}
