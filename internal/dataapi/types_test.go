package dataapi

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

func eventTypes(t *testing.T, f fixture, path string) map[string]string {
	t.Helper()
	ev, _, _, err := f.log.Current(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var dd event.DocumentData
	if err := json.Unmarshal(ev.Data, &dd); err != nil {
		t.Fatal(err)
	}
	return dd.Types
}

func docTypes(out map[string]any) map[string]string {
	m, _ := out["types"].(map[string]any)
	if m == nil {
		return nil
	}
	r := map[string]string{}
	for k, v := range m {
		r[k], _ = v.(string)
	}
	return r
}

// The type map (ADR-0016) travels with writes, events, the projection and
// reads, and writes keep it in step with the data (#317).
func TestTypeMap(t *testing.T) {
	f := setup(t)
	p := post("alice", "private", false)
	p["body"] = map[string]any{
		"at": "2026-12-23T01:02:03.456789Z", "blob": "aGVsbG8=", "author": "users/u1",
		"loc": map[string]any{"latitude": 1.5, "longitude": 2}, "score": 3,
		"log": []any{"x", "2026-01-01T00:00:00.000000Z"},
	}
	types := map[string]any{"body.at": "timestamp", "body.blob": "bytes", "body.author": "reference",
		"body.loc": "geopoint", "body.score": "double", "body.log.1": "timestamp"}
	want := map[string]string{}
	for k, v := range types {
		want[k] = v.(string)
	}
	set := w("set", "posts/ty", p)
	set["types"] = types
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{set}}); st != 200 {
		t.Fatalf("set: %d %v", st, out)
	}
	if got := eventTypes(t, f, "posts/ty"); !reflect.DeepEqual(got, want) {
		t.Fatalf("event types %v, want %v", got, want)
	}
	read := func() map[string]string {
		t.Helper()
		st, out := f.do(t, call{who: "alice", method: "GET", path: "posts/ty?consistency=strong"})
		if st != 200 {
			t.Fatalf("get: %d %v", st, out)
		}
		return docTypes(out)
	}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("get types %v, want %v", got, want)
	}
	st, out := f.query(t, "alice", map[string]any{"collection": "posts", "consistency": "strong", "limit": 10,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}})
	if st != 200 {
		t.Fatalf("query: %d %v", st, out)
	}
	var found bool
	for _, d := range out["documents"].([]any) {
		if d := d.(map[string]any); d["path"] == "posts/ty" {
			found = reflect.DeepEqual(docTypes(d), want)
		}
	}
	if !found {
		t.Fatalf("query result lacks the types: %v", out["documents"])
	}

	// An update keeps the entries its mask doesn't touch, drops those it
	// writes without a type, and takes the ones it gives.
	upd := func(data map[string]any, mask []any, types map[string]any, ts ...any) (int, map[string]any) {
		m := map[string]any{"op": "update", "path": "posts/ty"}
		if data != nil {
			m["data"] = data
		}
		if mask != nil {
			m["updateMask"] = mask
		}
		if types != nil {
			m["types"] = types
		}
		if ts != nil {
			m["transforms"] = ts
		}
		return f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{m}})
	}
	if st, out := upd(map[string]any{"body": map[string]any{"at": "later", "loc": map[string]any{"latitude": 3}}},
		[]any{"body.at", "body.loc.latitude"}, map[string]any{"body.loc": "geopoint"}); st != 200 {
		t.Fatalf("update: %d %v", st, out)
	}
	delete(want, "body.at")
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after update %v, want %v", got, want)
	}
	if st, out := upd(nil, []any{}, nil, map[string]any{"field": "body.at", "op": "serverTimestamp"},
		map[string]any{"field": "body.score", "op": "increment", "value": 1}); st != 200 {
		t.Fatalf("transforms: %d %v", st, out)
	}
	want["body.at"] = "timestamp"
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after transforms %v, want %v", got, want)
	}
	// A transformed field may be typed: an increment by a double.
	if st, out := upd(nil, []any{}, map[string]any{"body.hits": "double"},
		map[string]any{"field": "body.hits", "op": "increment", "value": 2}); st != 200 {
		t.Fatalf("typed transform: %d %v", st, out)
	}
	want["body.hits"] = "double"
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after a typed transform %v, want %v", got, want)
	}

	// A set that changes only a type is a change.
	_, cur := current(t, f, "posts/ty")
	set = w("set", "posts/ty", cur)
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{set}}); st != 200 {
		t.Fatalf("set without types: %d %v", st, out)
	}
	ev, _ := current(t, f, "posts/ty")
	var dd event.DocumentData
	_ = json.Unmarshal(ev.Data, &dd)
	if dd.Types != nil || !reflect.DeepEqual(dd.UpdateMask, []string{"body"}) || read() != nil {
		t.Fatalf("set dropping types: types %v, mask %v", dd.Types, dd.UpdateMask)
	}

	for name, bad := range map[string]map[string]any{
		"not a timestamp":   {"op": "update", "path": "posts/ty", "data": map[string]any{"title": "x"}, "types": map[string]any{"title": "timestamp"}},
		"outside the mask":  {"op": "update", "path": "posts/ty", "data": map[string]any{"title": "x"}, "types": map[string]any{"body.blob": "bytes"}},
		"no value":          {"op": "set", "path": "posts/ty2", "data": post("alice", "private", false), "types": map[string]any{"nope": "double"}},
		"unknown type":      {"op": "set", "path": "posts/ty2", "data": post("alice", "private", false), "types": map[string]any{"title": "decimal"}},
		"bad geopoint":      {"op": "update", "path": "posts/ty", "data": map[string]any{"title": map[string]any{"latitude": 100.0, "longitude": 0.0}}, "types": map[string]any{"title": "geopoint"}},
		"types on a delete": {"op": "delete", "path": "posts/ty", "types": map[string]any{"title": "double"}},
		"a string double":   {"op": "update", "path": "posts/ty", "data": map[string]any{"title": "nan"}, "types": map[string]any{"title": "double"}},
	} {
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{bad}}); st != 400 {
			t.Errorf("%s: %d %v, want 400", name, st, out)
		}
	}
	// JSON has no NaN or infinities: a double spells them as strings.
	for _, v := range []string{"NaN", "Infinity", "-Infinity"} {
		w := map[string]any{"op": "update", "path": "posts/ty", "data": map[string]any{"title": v}, "types": map[string]any{"title": "double"}}
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w}}); st != 200 {
			t.Errorf("double %s: %d %v", v, st, out)
		}
	}
}
