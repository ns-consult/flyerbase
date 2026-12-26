package dataapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

func TestApplyTransforms(t *testing.T) {
	now := time.Date(2026, 12, 23, 1, 2, 3, 456789000, time.UTC)
	doc := map[string]any{"n": 2.0, "tags": []any{"a", "b"}, "m": map[string]any{"hi": 1.0}}
	orig := map[string]any{"hi": 1.0}
	got, _ := applyTransforms(doc, untyped, []Transform{
		{Field: "n", Op: TransformIncrement, Value: 3.0},
		{Field: "m.hi", Op: TransformMaximum, Value: 0.5},
		{Field: "m.lo", Op: TransformMinimum, Value: -1.0},
		{Field: "missing", Op: TransformIncrement, Value: 1.5},
		{Field: "tags", Op: TransformArrayUnion, Value: []any{"b", "c", "c"}},
		{Field: "gone", Op: TransformArrayRemove, Value: []any{"x"}},
		{Field: "at", Op: TransformServerTimestamp},
	}, now)
	want := map[string]any{
		"n": 5.0, "tags": []any{"a", "b", "c"}, "m": map[string]any{"hi": 1.0, "lo": -1.0},
		"missing": 1.5, "gone": []any{}, "at": "2026-12-23T01:02:03.456789Z",
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("doc %v", doc)
	}
	if !reflect.DeepEqual(got, []any{5.0, 1.0, -1.0, 1.5, nil, nil, "2026-12-23T01:02:03.456789Z"}) {
		t.Fatalf("results %v", got)
	}
	doc2 := map[string]any{"m": orig}
	applyTransforms(doc2, untyped, []Transform{{Field: "m.hi", Op: TransformIncrement, Value: 1.0}}, now)
	if orig["hi"] != 1.0 {
		t.Fatal("transform changed a map shared with the old document")
	}
	tags := map[string]any{"t": []any{"a", "b", "a"}}
	applyTransforms(tags, untyped, []Transform{{Field: "t", Op: TransformArrayRemove, Value: []any{"a"}}}, now)
	if !reflect.DeepEqual(tags["t"], []any{"b"}) {
		t.Fatalf("arrayRemove %v", tags)
	}
}

func TestMaskPaths(t *testing.T) {
	old := map[string]any{"a": map[string]any{"x": 1.0, "y": 2.0}, "b": 3.0}
	doc := map[string]any{"a": old["a"], "b": 3.0}
	applyMask(doc, map[string]any{"a": map[string]any{"x": 9.0}, "c": map[string]any{"d": true}}, []string{"a.x", "a.y", "b", "c.d"})
	want := map[string]any{"a": map[string]any{"x": 9.0}, "c": map[string]any{"d": true}}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("%v", doc)
	}
	if !reflect.DeepEqual(old["a"], map[string]any{"x": 1.0, "y": 2.0}) {
		t.Fatal("mask changed a map shared with the old document")
	}
	if got := leafPaths(map[string]any{"a": map[string]any{"x": 1, "e": map[string]any{}}, "b": 2}); !reflect.DeepEqual(got, []string{"a.e", "a.x", "b"}) {
		t.Fatalf("leafPaths %v", got)
	}
	if got := topLevel([]string{"b.c", "a"}, []Transform{{Field: "b.d"}, {Field: "z.y"}}); !reflect.DeepEqual(got, []string{"a", "b", "z"}) {
		t.Fatalf("topLevel %v", got)
	}
}

func untyped([]string) string { return "" }

func TestQuotedFieldPaths(t *testing.T) {
	doc := map[string]any{"a.b": map[string]any{"c d": 1.0}, "x": 1.0}
	applyMask(doc, map[string]any{"a.b": map[string]any{"c d": 2.0}, "n-1": true}, []string{"`a.b`.`c d`", "n-1", "x"})
	applyTransforms(doc, untyped, []Transform{{Field: "`a.b`.`e\\`f`", Op: TransformIncrement, Value: 1.0}}, time.Now())
	want := map[string]any{"a.b": map[string]any{"c d": 2.0, "e`f": 1.0}, "n-1": true}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("%v", doc)
	}
	if got := leafPaths(map[string]any{"a.b": map[string]any{"c": 1}, "2x": 1}); !reflect.DeepEqual(got, []string{"`2x`", "`a.b`.c"}) {
		t.Fatalf("leafPaths %v", got)
	}
	if got := topLevel([]string{"`a.b`.c"}, []Transform{{Field: "`x y`"}}); !reflect.DeepEqual(got, []string{"a.b", "x y"}) {
		t.Fatalf("topLevel %v", got)
	}
	if got := topFields(map[string]any{"a b": 1, "c": 2}); !reflect.DeepEqual(got, []string{"`a b`", "c"}) {
		t.Fatalf("topFields %v", got)
	}
	for _, c := range []struct {
		mask []string
		ts   []Transform
	}{
		{[]string{"a..b"}, nil},
		{[]string{"a b"}, nil},
		{nil, []Transform{{Field: "`open", Op: TransformServerTimestamp}}},
		{nil, []Transform{{Field: "`a`", Op: TransformServerTimestamp}, {Field: "a", Op: TransformServerTimestamp}}},
	} {
		if err := checkTransforms(c.ts, c.mask); !errors.Is(err, ErrBadInput) {
			t.Errorf("checkTransforms(%v, %v) = %v, want ErrBadInput", c.ts, c.mask, err)
		}
	}
	// Server timestamps keep six fraction digits, so they order as strings.
	got, _ := applyTransforms(map[string]any{}, untyped, []Transform{{Field: "at", Op: TransformServerTimestamp}}, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if got[0] != "2026-01-02T03:04:05.000000Z" {
		t.Fatalf("server timestamp %v", got[0])
	}
}

func current(t *testing.T, f fixture, path string) (*event.Event, map[string]any) {
	t.Helper()
	ev, _, _, err := f.log.Current(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var dd event.DocumentData
	if err := json.Unmarshal(ev.Data, &dd); err != nil {
		t.Fatal(err)
	}
	return ev, dd.New
}

func TestBatchTransforms(t *testing.T) {
	f := setup(t)
	p := post("alice", "private", false)
	p["body"] = map[string]any{"n": 1, "tags": []any{"a"}, "keep": true}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/t1", p)}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}

	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{map[string]any{
		"op": "update", "path": "posts/t1",
		"transforms": []any{
			map[string]any{"field": "body.n", "op": "increment", "value": 4},
			map[string]any{"field": "body.tags", "op": "arrayUnion", "value": []any{"b", "a"}},
			map[string]any{"field": "title", "op": "serverTimestamp"},
		},
	}}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	res := out["writes"].([]any)[0].(map[string]any)["transformResults"].([]any)
	ev, doc := current(t, f, "posts/t1")
	if !reflect.DeepEqual(doc["body"], map[string]any{"n": 5.0, "tags": []any{"a", "b"}, "keep": true}) {
		t.Fatalf("body %v", doc["body"])
	}
	if doc["title"] != ev.Time.UTC().Format(timestampLayout) || res[2] != doc["title"] || res[0] != 5.0 || res[1] != nil {
		t.Fatalf("title %v, event time %v, results %v", doc["title"], ev.Time, res)
	}
	var dd event.DocumentData
	_ = json.Unmarshal(ev.Data, &dd)
	if !reflect.DeepEqual(dd.UpdateMask, []string{"body", "title"}) {
		t.Fatalf("event mask %v", dd.UpdateMask)
	}

	// A field in the mask and the transforms is written first, or removed
	// when the data has no value for it, and then transformed.
	st, out = f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{map[string]any{
		"op": "merge", "path": "posts/t1", "data": map[string]any{"body": map[string]any{"tags": []any{"a"}}},
		"updateMask": []any{"body.n", "body.tags"},
		"transforms": []any{
			map[string]any{"field": "body.n", "op": "increment", "value": 6},
			map[string]any{"field": "body.tags", "op": "arrayUnion", "value": []any{"c"}},
		},
	}}})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if _, doc := current(t, f, "posts/t1"); !reflect.DeepEqual(doc["body"], map[string]any{"n": 6.0, "tags": []any{"a", "c"}, "keep": true}) {
		t.Fatalf("masked and transformed: body %v", doc["body"])
	}

	// A nested mask entry missing from the data removes that field only.
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{map[string]any{
		"op": "update", "path": "posts/t1", "updateMask": []any{"body.keep"},
	}}}); st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if _, doc := current(t, f, "posts/t1"); !reflect.DeepEqual(doc["body"], map[string]any{"n": 6.0, "tags": []any{"a", "c"}}) {
		t.Fatalf("body %v", doc["body"])
	}

	// Merge creates a missing document and keeps the fields it doesn't name.
	m := post("alice", "private", false)
	m["body"] = map[string]any{"x": 1}
	for range 2 {
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("merge", "posts/t2", m)}}); st != 200 {
			t.Fatalf("%d %v", st, out)
		}
		m = map[string]any{"body": map[string]any{"y": 2}}
	}
	if _, doc := current(t, f, "posts/t2"); !reflect.DeepEqual(doc["body"], map[string]any{"x": 1.0, "y": 2.0}) || doc["owner"] != "alice" {
		t.Fatalf("merged %v", doc)
	}

	before, _ := f.log.Head(t.Context())
	tr := func(tf ...any) map[string]any {
		return map[string]any{"op": "update", "path": "posts/t1", "transforms": tf}
	}
	for _, c := range []struct {
		name   string
		status int
		write  map[string]any
	}{
		{"transform on a field the rules forbid", 403, tr(map[string]any{"field": "owner", "op": "serverTimestamp"})},
		{"increment by a string", 400, tr(map[string]any{"field": "title", "op": "increment", "value": "1"})},
		{"unknown op", 400, tr(map[string]any{"field": "title", "op": "double"})},
		{"empty field segment", 400, tr(map[string]any{"field": "body..n", "op": "serverTimestamp"})},
		{"transformed twice", 400, tr(map[string]any{"field": "title", "op": "serverTimestamp"}, map[string]any{"field": "title", "op": "increment", "value": 1})},
		{"delete with a transform", 400, map[string]any{"op": "delete", "path": "posts/t1", "transforms": []any{map[string]any{"field": "title", "op": "serverTimestamp"}}}},
	} {
		if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{c.write}}); st != c.status {
			t.Errorf("%s: %d %v", c.name, st, out)
		}
	}
	if after, _ := f.log.Head(t.Context()); after != before {
		t.Fatal("a rejected write reached the log")
	}
}

func TestDocumentTimes(t *testing.T) {
	f := setup(t)
	st, created := f.do(t, call{who: "alice", method: "PUT", path: "posts/tt", body: post("alice", "private", false)})
	if st != 200 {
		t.Fatalf("%d %v", st, created)
	}
	ev, _ := current(t, f, "posts/tt")
	if created["updateTime"] != ev.Time.Format(time.RFC3339Nano) {
		t.Fatalf("write result updateTime %v, event time %v", created["updateTime"], ev.Time)
	}
	st, updated := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("update", "posts/tt", map[string]any{"title": "u"})}})
	if st != 200 {
		t.Fatalf("%d %v", st, updated)
	}
	res := updated["writes"].([]any)[0].(map[string]any)
	st, doc := f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/tt?minVersion=%v", res["version"])})
	if st != 200 || doc["createTime"] != created["updateTime"] || doc["updateTime"] != res["updateTime"] || doc["createTime"] == doc["updateTime"] {
		t.Fatalf("%d %v; created %v, updated %v", st, doc, created["updateTime"], res["updateTime"])
	}
}
