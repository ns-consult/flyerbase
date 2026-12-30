package firestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const listMapHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

func listMapImport(t *testing.T, wantTranslated bool, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := listMapHead + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate(%s): %v", src, err)
	}
	if wantTranslated {
		if r := res.Report; r.Translated != r.Allows || len(r.Issues) != 0 {
			t.Fatalf("expected all %d allows translated without issues, got translated=%d partial=%d dropped=%d:\n%s",
				r.Allows, r.Translated, r.Partial, r.Dropped, r.Markdown())
		}
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

type listMapStore map[string]struct {
	data  map[string]any
	types map[string]string
}

func (s listMapStore) attach(eng *rules.Engine, m *Manifest, op *Op) {
	loader := rules.MapLoader{}
	for p, entry := range s {
		ti, ok := m.Resolve(p)
		if !ok {
			continue
		}
		segs := strings.Split(strings.Trim(p, "/"), "/")
		uid := types.NewEntityUID(types.EntityType(ti.Name), types.String(strings.Join(segs[1:], "/")))
		loader[uid] = rules.Loaded{
			Attrs:   entry.data,
			Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(segs[0]))},
		}
	}
	eng.Loader = loader
	op.Read = func(path string) (map[string]any, error) {
		e, ok := s[path]
		if !ok {
			return nil, nil
		}
		return e.data, nil
	}
	op.ReadTypes = func(path string) map[string]string {
		return s[path].types
	}
}

func listMapEval(t *testing.T, res *Result, eng *rules.Engine, action string, op Op, store listMapStore) bool {
	t.Helper()
	if store != nil {
		store.attach(eng, res.Manifest, &op)
	}
	if op.UID == "" {
		op.UID = "alice"
	}
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
		Subject:  user(op.UID, op.Token),
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if err != nil {
		t.Fatalf("Evaluate(%s, %s): %v", action, op.Path, err)
	}
	return d.Allow
}

func listMapRandTok(r *rand.Rand) string {
	return fmt.Sprintf("tok_%x", r.Uint64()&0xffffffff)
}

func listMapFilterAllows(f *rules.Filter, doc map[string]any) bool {
	if f == nil {
		return false
	}
	if f.Const != nil {
		return *f.Const
	}
	if f.Not != nil {
		return !listMapFilterAllows(f.Not, doc)
	}
	if len(f.And) > 0 {
		for i := range f.And {
			if !listMapFilterAllows(&f.And[i], doc) {
				return false
			}
		}
		return true
	}
	if len(f.Or) > 0 {
		for i := range f.Or {
			if listMapFilterAllows(&f.Or[i], doc) {
				return true
			}
		}
		return false
	}
	v, ok := listMapLookupField(doc, f.Field)
	switch f.Op {
	case "has":
		return ok && v != nil
	case "==":
		return ok && listMapValEqual(v, f.Value)
	case "!=":
		return ok && v != nil && !listMapValEqual(v, f.Value)
	default:
		// Conservative: treat unknown operators as potentially permissive in safety checks.
		return true
	}
}

func listMapLookupField(doc map[string]any, field string) (any, bool) {
	var cur any = doc
	for _, seg := range strings.Split(field, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func listMapValEqual(a, b any) bool {
	ea, ok1 := encode(a)
	eb, ok2 := encode(b)
	return ok1 && ok2 && ea == eb
}

// TestListMapListsSemantics checks ordered list equality and inequality across
// reordering, duplicates, length differences, empty lists, mixed types, numeric
// equivalence (1 == 1.0 != 1.5, large ints), nested lists, odd characters, and
// an `is list` check before the comparison.
func TestListMapListsSemantics(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a, b, c := listMapRandTok(rng), listMapRandTok(rng), listMapRandTok(rng)

	res, eng := listMapImport(t, true,
		fmt.Sprintf("    match /lit_eq/{id} { allow create: if request.resource.data.tags == ['%s', '%s']; }", a, b),
		fmt.Sprintf("    match /lit_eq_rev/{id} { allow create: if ['%s', '%s'] == request.resource.data.tags; }", a, b),
		fmt.Sprintf("    match /lit_ne/{id} { allow create: if request.resource.data.tags != ['%s', '%s']; }", a, b),
		fmt.Sprintf("    match /lit_ne_rev/{id} { allow create: if ['%s', '%s'] != request.resource.data.tags; }", a, b),
		"    match /empty_eq/{id} { allow create: if request.resource.data.tags == []; }",
		"    match /empty_ne/{id} { allow create: if request.resource.data.tags != []; }",
		fmt.Sprintf("    match /mixed_eq/{id} { allow create: if request.resource.data.tags == [1, '%s', true, null]; }", a),
		"    match /nums_eq/{id} { allow create: if request.resource.data.nums == [-1, 1.5, 9007199254740993]; }",
		fmt.Sprintf("    match /nested_eq/{id} { allow create: if request.resource.data.grid == [['%s', '%s'], ['%s']]; }", a, b, c),
		fmt.Sprintf("    match /islist_lit/{id} { allow create: if request.resource.data.tags is list && request.resource.data.tags == ['%s', '%s']; }", a, b),
		fmt.Sprintf("    match /islist_mixed/{id} { allow create: if request.resource.data.tags is list && request.resource.data.tags == [1, '%s']; }", a),
		fmt.Sprintf("    match /islist_deep/{id} { allow get: if resource.data.meta.tags is list && resource.data.meta.tags == ['%s', '%s'] && request.auth.token.roles is list && request.auth.token.roles == ['%s']; }", a, b, c),
		"    match /islist_get/{id} { allow create: if request.resource.data.tags is list && request.resource.data.tags == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.tags; }",
		"    match /odd_eq/{id} { allow create: if request.resource.data.tags == request.resource.data.want; }",
		"    match /teams/{team} { allow read: if true; }",
	)

	// Order, duplicates, length, and both directions of == and !=.
	listCases := []struct {
		name string
		val  any
		eq   bool
		ne   bool
	}{
		{"exact", []any{a, b}, true, false},
		{"reversed_order", []any{b, a}, false, true},
		{"duplicate_element", []any{a, a}, false, true},
		{"extra_duplicate", []any{a, b, a}, false, true},
		{"shorter", []any{a}, false, true},
		{"longer", []any{a, b, c}, false, true},
		{"empty", []any{}, false, true},
		{"null", nil, false, true},
		{"map_not_list", map[string]any{"0": a, "1": b}, false, true},
		{"string_not_list", a + "," + b, false, true},
	}
	for _, tc := range listCases {
		for _, coll := range []string{"lit_eq", "lit_eq_rev"} {
			got := listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: map[string]any{"tags": tc.val}}, nil)
			if got != tc.eq {
				t.Errorf("%s/%s: got %v, want %v", coll, tc.name, got, tc.eq)
			}
		}
		for _, coll := range []string{"lit_ne", "lit_ne_rev"} {
			got := listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: map[string]any{"tags": tc.val}}, nil)
			if got != tc.ne {
				t.Errorf("%s/%s: got %v, want %v", coll, tc.name, got, tc.ne)
			}
		}
	}

	// Empty list vs null vs non-empty vs missing.
	for _, tc := range []struct {
		name string
		doc  map[string]any
		eq   bool
		ne   bool
	}{
		{"empty_list", map[string]any{"tags": []any{}}, true, false},
		{"null_not_empty_list", map[string]any{"tags": nil}, false, true},
		{"empty_map_not_empty_list", map[string]any{"tags": map[string]any{}}, false, true},
		{"single_elem", map[string]any{"tags": []any{a}}, false, true},
		{"missing_fails_both", map[string]any{}, false, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "empty_eq/d1", Next: tc.doc}, nil); got != tc.eq {
			t.Errorf("empty_eq/%s: got %v, want %v", tc.name, got, tc.eq)
		}
		if got := listMapEval(t, res, eng, "create", Op{Path: "empty_ne/d1", Next: tc.doc}, nil); got != tc.ne {
			t.Errorf("empty_ne/%s: got %v, want %v", tc.name, got, tc.ne)
		}
	}

	// Mixed types including int/float equivalence, bool, null.
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"exact_mixed", []any{int64(1), a, true, nil}, true},
		{"float_whole_1_0", []any{1.0, a, true, nil}, true},
		{"float_fraction_1_5", []any{1.5, a, true, nil}, false},
		{"string_1_not_int_1", []any{"1", a, true, nil}, false},
		{"false_not_true", []any{1, a, false, nil}, false},
		{"missing_null_elem", []any{1, a, true}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "mixed_eq/d1", Next: map[string]any{"tags": tc.val}}, nil); got != tc.want {
			t.Errorf("mixed_eq/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Numeric equivalence (-1 == -1.0, -1 != 1, 1 != 1.5, int64 past 2^53).
	for _, tc := range []struct {
		name  string
		val   []any
		types map[string]string
		want  bool
	}{
		{"exact_ints_and_frac", []any{int64(-1), 1.5, int64(9007199254740993)}, nil, true},
		{"double_neg1_0_matches_neg1", []any{float64(-1), 1.5, int64(9007199254740993)}, map[string]string{"nums.0": "double", "nums.1": "double"}, true},
		{"pos_1_differs_from_neg_1", []any{int64(1), 1.5, int64(9007199254740993)}, nil, false},
		{"1_5_differs_from_neg_1", []any{1.5, 1.5, int64(9007199254740993)}, nil, false},
		{"large_int_off_by_one", []any{int64(-1), 1.5, int64(9007199254740992)}, nil, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "nums_eq/d1", Next: map[string]any{"nums": tc.val}, NextTypes: tc.types}, nil); got != tc.want {
			t.Errorf("nums_eq/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Nested lists preserve inner and outer order.
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"exact_nested", []any{[]any{a, b}, []any{c}}, true},
		{"inner_reordered", []any{[]any{b, a}, []any{c}}, false},
		{"outer_reordered", []any{[]any{c}, []any{a, b}}, false},
		{"flat_not_nested", []any{a, b, c}, false},
		{"extra_empty_inner", []any{[]any{a, b}, []any{c}, []any{}}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "nested_eq/d1", Next: map[string]any{"grid": tc.val}}, nil); got != tc.want {
			t.Errorf("nested_eq/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// `is list` before comparison changes nothing for lists and rejects non-lists.
	for _, tc := range []struct {
		coll string
		val  any
		want bool
	}{
		{"islist_lit", []any{a, b}, true},
		{"islist_lit", []any{b, a}, false},
		{"islist_lit", []any{a, a}, false},
		{"islist_lit", a, false},
		{"islist_lit", nil, false},
		{"islist_mixed", []any{1, a}, true},
		{"islist_mixed", []any{1.0, a}, true},
		{"islist_mixed", []any{a, 1}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: tc.coll + "/d1", Next: map[string]any{"tags": tc.val}}, nil); got != tc.want {
			t.Errorf("%s(%#v): got %v, want %v", tc.coll, tc.val, got, tc.want)
		}
	}
	if !listMapEval(t, res, eng, "get", Op{Path: "islist_deep/d1", UID: "bob", Old: map[string]any{"meta": map[string]any{"tags": []any{a, b}}}, Token: map[string]any{"roles": []any{c}}}, nil) {
		t.Error("islist_deep: matching nested stored list and claim list refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "islist_deep/d2", UID: "bob", Old: map[string]any{"meta": map[string]any{"tags": []any{b, a}}}, Token: map[string]any{"roles": []any{c}}}, nil) {
		t.Error("islist_deep: reversed nested stored list allowed")
	}
	store := listMapStore{
		"teams/str": {data: map[string]any{"tags": []any{a, b}}},
		"teams/num": {data: map[string]any{"tags": []any{int64(1), 1.5}}},
		"teams/map": {data: map[string]any{"tags": []any{map[string]any{"k": a}}}},
		"teams/bad": {data: map[string]any{"tags": a}},
	}
	for _, tc := range []struct {
		team string
		tags any
		want bool
	}{
		{"str", []any{a, b}, true},
		{"str", []any{b, a}, false},
		{"num", []any{1.0, 1.5}, true},
		{"map", []any{map[string]any{"k": a}}, true},
		{"bad", a, false}, // both equal string a, but `is list` must refuse non-lists
	} {
		got := listMapEval(t, res, eng, "create", Op{Path: "islist_get/d1", Next: map[string]any{"team": tc.team, "tags": tc.tags}}, store)
		if got != tc.want {
			t.Errorf("islist_get(%s, %#v): got %v, want %v", tc.team, tc.tags, got, tc.want)
		}
	}

	// Odd characters and encoding-like strings must never collide.
	oddA := []any{`a","b`, "c"}
	oddB := []any{"a", `b","c`}
	if listMapEval(t, res, eng, "create", Op{Path: "odd_eq/d1", Next: map[string]any{"tags": oddA, "want": oddB}}, nil) {
		t.Error("odd_eq: quote/comma boundary collision allowed")
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "odd_eq/d2", Next: map[string]any{"tags": oddA, "want": slices.Clone(oddA)}}, nil) {
		t.Error("odd_eq: identical odd-char list refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "odd_eq/d3", Next: map[string]any{"tags": []any{"null"}, "want": []any{nil}}}, nil) {
		t.Error(`odd_eq: ["null"] wrongly equaled [null]`)
	}
	if listMapEval(t, res, eng, "create", Op{Path: "odd_eq/d4", Next: map[string]any{"tags": "l:[]", "want": []any{}}}, nil) {
		t.Error(`odd_eq: string "l:[]" wrongly equaled []`)
	}
}

// TestListMapMapsAndNesting checks map equality regardless of key order, extra
// keys (including null keys), empty maps, nested lists-in-maps and maps-in-lists,
// numeric equivalence inside maps, odd keys, and `is map` before comparison.
func TestListMapMapsAndNesting(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	u1, u2 := listMapRandTok(rng), listMapRandTok(rng)

	res, eng := listMapImport(t, true,
		fmt.Sprintf("    match /map_lit/{id} { allow create: if request.resource.data.scope == {'level': 'private', 'members': ['%s', '%s']}; }", u1, u2),
		fmt.Sprintf("    match /map_lit_rev/{id} { allow create: if {'members': ['%s', '%s'], 'level': 'private'} == request.resource.data.scope; }", u1, u2),
		"    match /map_lit_ne/{id} { allow create: if request.resource.data.scope != {'level': 'private', 'members': []}; }",
		"    match /map_empty/{id} { allow create: if request.resource.data.meta == {}; }",
		fmt.Sprintf("    match /maps_in_list/{id} { allow create: if request.resource.data.items == [{'k': 1, 'v': '%s'}, {'k': 2, 'v': '%s'}]; }", u1, u2),
		"    match /map_null_val/{id} { allow create: if request.resource.data.meta == {'a': null, 'b': 1}; }",
		"    match /ismap/{id} { allow create: if request.resource.data.meta is map && request.resource.data.meta == {'level': 'private', 'members': []}; }",
		"    match /map_pair/{id} { allow create: if request.resource.data.a == request.resource.data.b; }",
	)

	// Map literal equality (both directions) with nested list.
	mapCases := []struct {
		name string
		val  any
		want bool
	}{
		{"exact", map[string]any{"level": "private", "members": []any{u1, u2}}, true},
		{"extra_key", map[string]any{"level": "private", "members": []any{u1, u2}, "extra": true}, false},
		{"extra_null_key", map[string]any{"level": "private", "members": []any{u1, u2}, "extra": nil}, false},
		{"missing_key", map[string]any{"level": "private"}, false},
		{"inner_list_reordered", map[string]any{"level": "private", "members": []any{u2, u1}}, false},
		{"inner_list_duplicate", map[string]any{"level": "private", "members": []any{u1, u1}}, false},
		{"inner_list_empty", map[string]any{"level": "private", "members": []any{}}, false},
		{"wrong_val_kind", map[string]any{"level": "private", "members": u1}, false},
		{"null_not_map", nil, false},
		{"list_not_map", []any{"private", u1, u2}, false},
	}
	for _, tc := range mapCases {
		for _, coll := range []string{"map_lit", "map_lit_rev"} {
			if got := listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: map[string]any{"scope": tc.val}}, nil); got != tc.want {
				t.Errorf("%s/%s: got %v, want %v", coll, tc.name, got, tc.want)
			}
		}
	}

	// Map != literal.
	for _, tc := range []struct {
		name string
		doc  map[string]any
		want bool
	}{
		{"equal_refused", map[string]any{"scope": map[string]any{"members": []any{}, "level": "private"}}, false},
		{"extra_key_allowed", map[string]any{"scope": map[string]any{"level": "private", "members": []any{}, "x": 1}}, true},
		{"different_val_allowed", map[string]any{"scope": map[string]any{"level": "public", "members": []any{}}}, true},
		{"null_allowed", map[string]any{"scope": nil}, true},
		{"missing_refused", map[string]any{}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "map_lit_ne/d1", Next: tc.doc}, nil); got != tc.want {
			t.Errorf("map_lit_ne/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Empty map vs empty list vs null vs one-key map.
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"empty_map", map[string]any{}, true},
		{"empty_list", []any{}, false},
		{"null", nil, false},
		{"one_null_key", map[string]any{"a": nil}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "map_empty/d1", Next: map[string]any{"meta": tc.val}}, nil); got != tc.want {
			t.Errorf("map_empty/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Maps inside lists (list order matters, map key order does not, 1 == 1.0 != 1.5).
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"exact", []any{map[string]any{"v": u1, "k": 1}, map[string]any{"v": u2, "k": 2}}, true},
		{"float_1_0", []any{map[string]any{"v": u1, "k": 1.0}, map[string]any{"v": u2, "k": 2.0}}, true},
		{"float_1_5", []any{map[string]any{"v": u1, "k": 1.5}, map[string]any{"v": u2, "k": 2}}, false},
		{"swapped_list_order", []any{map[string]any{"k": 2, "v": u2}, map[string]any{"k": 1, "v": u1}}, false},
		{"extra_field_in_elem_map", []any{map[string]any{"k": 1, "v": u1, "x": 0}, map[string]any{"k": 2, "v": u2}}, false},
	} {
		if got := listMapEval(t, res, eng, "create", Op{Path: "maps_in_list/d1", Next: map[string]any{"items": tc.val}}, nil); got != tc.want {
			t.Errorf("maps_in_list/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Explicit null entry in map vs omitted key.
	if !listMapEval(t, res, eng, "create", Op{Path: "map_null_val/d1", Next: map[string]any{"meta": map[string]any{"a": nil, "b": 1.0}}}, nil) {
		t.Error("map_null_val: exact map with null entry refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "map_null_val/d2", Next: map[string]any{"meta": map[string]any{"b": 1}}}, nil) {
		t.Error("map_null_val: map missing null key wrongly allowed")
	}

	// `is map` before comparison.
	if !listMapEval(t, res, eng, "create", Op{Path: "ismap/d1", Next: map[string]any{"meta": map[string]any{"members": []any{}, "level": "private"}}}, nil) {
		t.Error("ismap: matching map refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "ismap/d2", Next: map[string]any{"meta": []any{"private"}}}, nil) {
		t.Error("ismap: list wrongly allowed")
	}

	// Odd map keys (dots, quotes, colons, empty key) must never collide.
	if listMapEval(t, res, eng, "create", Op{Path: "map_pair/d1", Next: map[string]any{
		"a": map[string]any{`x":"1`: "2"},
		"b": map[string]any{"x": `1":"2`},
	}}, nil) {
		t.Error("map_pair: key/value delimiter injection wrongly equal")
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "map_pair/d2", Next: map[string]any{
		"a": map[string]any{"": []any{1, map[string]any{"a.b": "c"}}, "k:1": true},
		"b": map[string]any{"k:1": true, "": []any{1.0, map[string]any{"a.b": "c"}}},
	}}, nil) {
		t.Error("map_pair: identical maps with odd keys refused")
	}
}

// TestListMapKindsNullMissingAndNegation checks different value kinds (5 vs '5',
// [] vs null, text vs timestamp), null == null, missing values on either side
// causing both == and != (and their negations) to deny.
func TestListMapKindsNullMissingAndNegation(t *testing.T) {
	res, eng := listMapImport(t, true,
		"    match /pair_eq/{id} { allow create: if request.resource.data.a == request.resource.data.b; }",
		"    match /pair_ne/{id} { allow create: if request.resource.data.a != request.resource.data.b; }",
		"    match /pair_not_eq/{id} { allow create: if !(request.resource.data.a == request.resource.data.b); }",
		"    match /pair_not_ne/{id} { allow create: if !(request.resource.data.a != request.resource.data.b); }",
		"    match /deep_eq/{id} { allow create: if request.resource.data.x.y == request.resource.data.z.y; }",
		"    match /deep_ne/{id} { allow create: if request.resource.data.x.y != request.resource.data.z.y; }",
		"    match /deep_not_eq/{id} { allow create: if !(request.resource.data.x.y == request.resource.data.z.y); }",
		"    match /get_eq/{id} { allow create: if request.resource.data.v == get(/databases/$(database)/documents/refs/$(request.resource.data.ref)).data.v; }",
		"    match /get_ne/{id} { allow create: if request.resource.data.v != get(/databases/$(database)/documents/refs/$(request.resource.data.ref)).data.v; }",
		"    match /get_not_eq/{id} { allow create: if !(request.resource.data.v == get(/databases/$(database)/documents/refs/$(request.resource.data.ref)).data.v); }",
		"    match /get_null_eq/{id} { allow get: if get(/databases/$(database)/documents/refs/$(id)).data.v == null; }",
		"    match /get_null_ne/{id} { allow get: if get(/databases/$(database)/documents/refs/$(id)).data.v != null; }",
		"    match /lits/{id} { allow create: if (5 != '5') && ([] != null) && (null == null) && (1 == 1.0) && (1 != 1.5) && (['a', 'b'] != ['b', 'a']) && ({'a': 1, 'b': 2} == {'b': 2, 'a': 1}); }",
		"    match /refs/{id} { allow read: if true; }",
	)

	// Two-literal constant checks.
	if !listMapEval(t, res, eng, "create", Op{Path: "lits/d1", Next: map[string]any{}}, nil) {
		t.Error("lits: constant Firestore equality identities failed")
	}

	// Cross-kind comparisons and null == null, checking ==, !=, !(==), !(!=).
	kindCases := []struct {
		name      string
		a, b      any
		types     map[string]string
		wantEqual bool
	}{
		{"int_vs_string_5", int64(5), "5", nil, false},
		{"string_vs_int_5", "5", int64(5), nil, false},
		{"empty_list_vs_null", []any{}, nil, nil, false},
		{"empty_map_vs_null", map[string]any{}, nil, nil, false},
		{"empty_list_vs_empty_map", []any{}, map[string]any{}, nil, false},
		{"zero_vs_false", int64(0), false, nil, false},
		{"one_vs_true", int64(1), true, nil, false},
		{"empty_string_vs_null", "", nil, nil, false},
		{"null_vs_null", nil, nil, nil, true},
		{"int_1_vs_float_1_0", int64(1), 1.0, map[string]string{"b": "double"}, true},
		{"int_1_vs_float_1_5", int64(1), 1.5, map[string]string{"b": "double"}, false},
		{"timestamp_vs_same_text", "2026-07-01T00:00:00Z", "2026-07-01T00:00:00Z", map[string]string{"a": "timestamp"}, false},
		{"same_text_vs_timestamp", "2026-07-01T00:00:00Z", "2026-07-01T00:00:00Z", map[string]string{"b": "timestamp"}, false},
		{"two_timestamps_same_instant", "2026-07-01T00:00:00Z", "2026-07-01T02:00:00+02:00", map[string]string{"a": "timestamp", "b": "timestamp"}, true},
		{"two_timestamps_diff_instant", "2026-07-01T00:00:00Z", "2026-07-01T00:00:01Z", map[string]string{"a": "timestamp", "b": "timestamp"}, false},
		{"list_timestamp_vs_list_text", []any{"2026-07-01T00:00:00Z"}, []any{"2026-07-01T00:00:00Z"}, map[string]string{"a.0": "timestamp"}, false},
		{"map_timestamp_vs_map_text", map[string]any{"at": "2026-07-01T00:00:00Z"}, map[string]any{"at": "2026-07-01T00:00:00Z"}, map[string]string{"a.at": "timestamp"}, false},
		{"map_two_timestamps_same", map[string]any{"at": "2026-07-01T00:00:00.000Z"}, map[string]any{"at": "2026-07-01T00:00:00Z"}, map[string]string{"a.at": "timestamp", "b.at": "timestamp"}, true},
	}
	for _, tc := range kindCases {
		op := Op{Path: "pair_eq/d1", Next: map[string]any{"a": tc.a, "b": tc.b}, NextTypes: tc.types}
		if got := listMapEval(t, res, eng, "create", op, nil); got != tc.wantEqual {
			t.Errorf("pair_eq/%s: got %v, want %v", tc.name, got, tc.wantEqual)
		}
		op.Path = "pair_ne/d1"
		if got := listMapEval(t, res, eng, "create", op, nil); got != !tc.wantEqual {
			t.Errorf("pair_ne/%s: got %v, want %v", tc.name, got, !tc.wantEqual)
		}
		op.Path = "pair_not_eq/d1"
		if got := listMapEval(t, res, eng, "create", op, nil); got != !tc.wantEqual {
			t.Errorf("pair_not_eq/%s: got %v, want %v", tc.name, got, !tc.wantEqual)
		}
		op.Path = "pair_not_ne/d1"
		if got := listMapEval(t, res, eng, "create", op, nil); got != tc.wantEqual {
			t.Errorf("pair_not_ne/%s: got %v, want %v", tc.name, got, tc.wantEqual)
		}
	}

	// Missing on either side: ==, !=, !(==), and !(!=) must ALL say no.
	missingDocs := []struct {
		name string
		doc  map[string]any
	}{
		{"a_missing", map[string]any{"b": []any{"x"}}},
		{"b_missing", map[string]any{"a": []any{"x"}}},
		{"a_null_b_missing", map[string]any{"a": nil}},
		{"a_missing_b_null", map[string]any{"b": nil}},
		{"both_missing", map[string]any{}},
	}
	for _, tc := range missingDocs {
		for _, coll := range []string{"pair_eq", "pair_ne", "pair_not_eq", "pair_not_ne"} {
			if listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: tc.doc}, nil) {
				t.Errorf("%s/%s: missing field wrongly allowed", coll, tc.name)
			}
		}
	}

	// Deep missing (parent missing or leaf missing) denies ==, !=, and !(==).
	for _, tc := range []struct {
		name string
		doc  map[string]any
	}{
		{"parent_x_missing", map[string]any{"z": map[string]any{"y": []any{1}}}},
		{"leaf_y_missing", map[string]any{"x": map[string]any{}, "z": map[string]any{"y": []any{1}}}},
		{"parent_not_map", map[string]any{"x": "str", "z": map[string]any{"y": []any{1}}}},
	} {
		for _, coll := range []string{"deep_eq", "deep_ne", "deep_not_eq"} {
			if listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: tc.doc}, nil) {
				t.Errorf("%s/%s: missing nested field wrongly allowed", coll, tc.name)
			}
		}
	}

	// Missing get() document or missing field in get() document denies ==, !=, !(==), and == null / != null.
	store := listMapStore{
		"refs/nofield": {data: map[string]any{"other": 1}},
		"refs/hasnull": {data: map[string]any{"v": nil}},
		"refs/hasts":   {data: map[string]any{"v": "2026-07-01T00:00:00Z"}, types: map[string]string{"v": "timestamp"}},
	}
	for _, ref := range []string{"absent", "nofield"} {
		for _, coll := range []string{"get_eq", "get_ne", "get_not_eq"} {
			if listMapEval(t, res, eng, "create", Op{Path: coll + "/d1", Next: map[string]any{"ref": ref, "v": []any{"x"}}}, store) {
				t.Errorf("%s(%s): missing lookup wrongly allowed", coll, ref)
			}
		}
	}
	// Timestamp in get() vs plain text in request.resource.
	if listMapEval(t, res, eng, "create", Op{Path: "get_eq/d1", Next: map[string]any{"ref": "hasts", "v": "2026-07-01T00:00:00Z"}}, store) {
		t.Error("get_eq: timestamp in get() wrongly equaled plain text")
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "get_ne/d1", Next: map[string]any{"ref": "hasts", "v": "2026-07-01T00:00:00Z"}}, store) {
		t.Error("get_ne: timestamp in get() should != plain text")
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "get_eq/d2", Next: map[string]any{"ref": "hasts", "v": "2026-07-01T00:00:00.000Z"}, NextTypes: map[string]string{"v": "timestamp"}}, store) {
		t.Error("get_eq: identical timestamps in get() and request.resource refused")
	}
	// get().data.v == null vs != null: null present vs missing field.
	if !listMapEval(t, res, eng, "get", Op{Path: "get_null_eq/hasnull", Old: map[string]any{}}, store) {
		t.Error("get_null_eq(hasnull): want true")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "get_null_ne/hasnull", Old: map[string]any{}}, store) {
		t.Error("get_null_ne(hasnull): want false")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "get_null_eq/nofield", Old: map[string]any{}}, store) {
		t.Error("get_null_eq(nofield): missing field wrongly allowed == null")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "get_null_ne/nofield", Old: map[string]any{}}, store) {
		t.Error("get_null_ne(nofield): missing field wrongly allowed != null")
	}
}

// TestListMapSourcesDepthAndFunctions checks every source (resource.data,
// request.resource.data, get().data, claims, literals) at multiple depths, plus
// function parameters and let bindings.
func TestListMapSourcesDepthAndFunctions(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	tok1, tok2 := listMapRandTok(rng), listMapRandTok(rng)

	res, eng := listMapImport(t, true,
		"    function sameVal(a, b) { let x = a; return x == b; }",
		"    function diffVal(a, b) { return a != b; }",
		fmt.Sprintf("    function defaultScope() { let m = {'level': 'private', 'members': ['%s']}; return m; }", tok1),
		"    match /teams/{team} { allow read: if true; }",
		"    match /orgs/{org}/teams/{team} { allow read: if true; }",
		"    match /orgs/{org}/items/{id} { allow create: if request.resource.data.scope == get(/databases/$(database)/documents/orgs/$(org)/teams/$(request.resource.data.team)).data.scope; }",
		"    match /team_scope/{id} { allow create: if request.resource.data.scope == get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.scope; }",
		"    match /deep_sources/{id} {",
		"      allow update: if sameVal(request.resource.data.a.b.scope, resource.data.a.b.scope);",
		"      allow create: if sameVal(request.resource.data['meta']['scope'], get(/databases/$(database)/documents/teams/$(request.resource.data.team)).data.nested.scope);",
		"    }",
		"    match /claim_sources/{id} {",
		"      allow create: if sameVal(request.resource.data.scope, request.auth.token.org.scope);",
		"      allow get: if sameVal(resource.data.scope, request.auth.token.scope);",
		"    }",
		"    match /claim_lit/{id} {",
		fmt.Sprintf("      allow get: if sameVal(request.auth.token.roles, ['%s', '%s']) && diffVal(request.auth.token.meta, {'blocked': true});", tok1, tok2),
		"    }",
		"    match /fn_lit/{id} {",
		"      allow create: if sameVal(request.resource.data.scope, defaultScope());",
		"    }",
		"    match /get_lit/{id} {",
		fmt.Sprintf("      allow get: if get(/databases/$(database)/documents/teams/$(id)).data.scope == ['%s', '%s'];", tok1, tok2),
		"    }",
	)

	// Motivating example: team scope of EVERY Firestore kind (text, list, map, number, bool, null).
	teamValues := []struct {
		name string
		val  any
		diff any
	}{
		{"text", tok1, tok2},
		{"list", []any{tok1, tok2}, []any{tok2, tok1}},
		{"map", map[string]any{"level": "private", "members": []any{tok1}}, map[string]any{"level": "private", "members": []any{tok1}, "extra": 1}},
		{"number", int64(42), int64(43)},
		{"bool", true, false},
		{"null", nil, []any{}},
	}
	store := listMapStore{
		"teams/nested": {data: map[string]any{"nested": map[string]any{"scope": map[string]any{"k": []any{tok1, int64(1)}}}}},
		"teams/litok":  {data: map[string]any{"scope": []any{tok1, tok2}}},
		"teams/litbad": {data: map[string]any{"scope": []any{tok2, tok1}}},
	}
	for _, tv := range teamValues {
		store["teams/"+tv.name] = struct {
			data  map[string]any
			types map[string]string
		}{data: map[string]any{"scope": tv.val}}
	}
	for _, tv := range teamValues {
		if !listMapEval(t, res, eng, "create", Op{Path: "team_scope/d1", Next: map[string]any{"team": tv.name, "scope": tv.val}}, store) {
			t.Errorf("team_scope(%s): matching write refused", tv.name)
		}
		if listMapEval(t, res, eng, "create", Op{Path: "team_scope/d2", Next: map[string]any{"team": tv.name, "scope": tv.diff}}, store) {
			t.Errorf("team_scope(%s): mismatching write allowed", tv.name)
		}
	}

	// Deep nested fields (depth 3) via function parameter & bracket indexing & get().
	deepMatch := map[string]any{"a": map[string]any{"b": map[string]any{"scope": []any{tok1, map[string]any{"n": 1}}}}}
	deepSame := map[string]any{"a": map[string]any{"b": map[string]any{"scope": []any{tok1, map[string]any{"n": 1.0}}}}}
	deepDiff := map[string]any{"a": map[string]any{"b": map[string]any{"scope": []any{map[string]any{"n": 1}, tok1}}}}
	if !listMapEval(t, res, eng, "update", Op{Path: "deep_sources/d1", Old: deepMatch, Next: deepSame}, store) {
		t.Error("deep_sources/update: equal depth-3 scope refused")
	}
	if listMapEval(t, res, eng, "update", Op{Path: "deep_sources/d2", Old: deepMatch, Next: deepDiff}, store) {
		t.Error("deep_sources/update: reordered depth-3 scope allowed")
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "deep_sources/d3", Next: map[string]any{"team": "nested", "meta": map[string]any{"scope": map[string]any{"k": []any{tok1, 1.0}}}}}, store) {
		t.Error("deep_sources/create: matching bracket-indexed vs nested get() refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "deep_sources/d4", Next: map[string]any{"team": "nested", "meta": map[string]any{"scope": map[string]any{"k": []any{1.0, tok1}}}}}, store) {
		t.Error("deep_sources/create: mismatched bracket-indexed vs nested get() allowed")
	}

	// Claims (top-level and nested) vs document fields and literals.
	tokClaims := map[string]any{
		"scope": map[string]any{"t": tok1, "ids": []any{1, 2}},
		"org":   map[string]any{"scope": []any{tok1, tok2}},
	}
	if !listMapEval(t, res, eng, "create", Op{Path: "claim_sources/d1", Next: map[string]any{"scope": []any{tok1, tok2}}, Token: tokClaims}, nil) {
		t.Error("claim_sources/create: matching nested claim refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "claim_sources/d2", Next: map[string]any{"scope": []any{tok2, tok1}}, Token: tokClaims}, nil) {
		t.Error("claim_sources/create: reordered nested claim allowed")
	}
	if !listMapEval(t, res, eng, "get", Op{Path: "claim_sources/d3", Old: map[string]any{"scope": map[string]any{"ids": []any{1.0, 2.0}, "t": tok1}}, Token: tokClaims}, nil) {
		t.Error("claim_sources/get: matching map claim refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "claim_sources/d4", Old: map[string]any{"scope": map[string]any{"ids": []any{2, 1}, "t": tok1}}, Token: tokClaims}, nil) {
		t.Error("claim_sources/get: mismatched map claim allowed")
	}

	// Claim vs literal through function parameters.
	if !listMapEval(t, res, eng, "get", Op{Path: "claim_lit/d1", Old: map[string]any{}, Token: map[string]any{"roles": []any{tok1, tok2}, "meta": map[string]any{"blocked": false}}}, nil) {
		t.Error("claim_lit: valid claim literals refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "claim_lit/d2", Old: map[string]any{}, Token: map[string]any{"roles": []any{tok2, tok1}, "meta": map[string]any{"blocked": false}}}, nil) {
		t.Error("claim_lit: reordered roles claim allowed")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "claim_lit/d3", Old: map[string]any{}, Token: map[string]any{"roles": []any{tok1, tok2}, "meta": map[string]any{"blocked": true}}}, nil) {
		t.Error("claim_lit: blocked meta claim allowed")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "claim_lit/d4", Old: map[string]any{}, Token: map[string]any{"roles": []any{tok1, tok2}}}, nil) {
		t.Error("claim_lit: missing meta claim allowed != check")
	}

	// Function returning a map literal.
	if !listMapEval(t, res, eng, "create", Op{Path: "fn_lit/d1", Next: map[string]any{"scope": map[string]any{"members": []any{tok1}, "level": "private"}}}, nil) {
		t.Error("fn_lit: matching function map literal refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "fn_lit/d2", Next: map[string]any{"scope": map[string]any{"members": []any{}, "level": "private"}}}, nil) {
		t.Error("fn_lit: mismatched function map literal allowed")
	}

	// get() vs list literal and subcollection get().
	if !listMapEval(t, res, eng, "get", Op{Path: "get_lit/litok", UID: "carol", Old: map[string]any{}}, store) {
		t.Error("get_lit(litok): matching get() list literal refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "get_lit/litbad", UID: "carol", Old: map[string]any{}}, store) {
		t.Error("get_lit(litbad): reordered get() list literal allowed")
	}
	store["orgs/acme/teams/eng"] = struct {
		data  map[string]any
		types map[string]string
	}{data: map[string]any{"scope": map[string]any{"tags": []any{tok1, tok2}, "level": "team"}}}
	if !listMapEval(t, res, eng, "create", Op{Path: "orgs/acme/items/i1", UID: "carol", Next: map[string]any{"team": "eng", "scope": map[string]any{"level": "team", "tags": []any{tok1, tok2}}}}, store) {
		t.Error("subcollection get(): matching map scope refused")
	}
	if listMapEval(t, res, eng, "create", Op{Path: "orgs/acme/items/i2", UID: "carol", Next: map[string]any{"team": "eng", "scope": map[string]any{"level": "team", "tags": []any{tok2, tok1}}}}, store) {
		t.Error("subcollection get(): reversed inner list scope allowed")
	}
}

// TestListMapUntranslatableReported checks that translatable list/map rules are
// counted as translated, while comparisons that still cannot be translated are
// reported with their line number, not counted as translated, and fail closed.
func TestListMapUntranslatableReported(t *testing.T) {
	// Positive anchor: valid list and map comparisons translate cleanly (fails on base).
	resOK, engOK := listMapImport(t, true,
		"    match /ok/{id} {",
		"      allow create: if request.resource.data.tags == ['a', 'b'] && request.resource.data.meta == {'level': 'private', 'members': []};",
		"    }",
	)
	if !listMapEval(t, resOK, engOK, "create", Op{Path: "ok/d1", Next: map[string]any{
		"tags": []any{"a", "b"},
		"meta": map[string]any{"members": []any{}, "level": "private"},
	}}, nil) {
		t.Fatal("valid list and map comparison refused")
	}

	// Untranslatable comparisons must be dropped, reported with line 4, and deny at runtime.
	mustDrop := []struct {
		name string
		rule string
	}{
		{"list_concat_eq", "    match /x/{id} { allow create: if request.resource.data.tags.concat(['b']) == ['a', 'b']; }"},
		{"map_values_eq", "    match /x/{id} { allow create: if request.resource.data.meta.values() == ['a']; }"},
		{"list_ordered_lt", "    match /x/{id} { allow create: if request.resource.data.tags < ['a', 'b']; }"},
		{"map_ordered_lt", "    match /x/{id} { allow create: if request.resource.data.meta < {'a': 1}; }"},
		{"map_untranslatable_entry", "    match /x/{id} { allow create: if request.resource.data.meta == {'a': request.resource.data.name.lower()}; }"},
		{"list_untranslatable_elem", "    match /x/{id} { allow create: if request.resource.data.tags == [request.resource.data.name.lower()]; }"},
	}
	for _, tc := range mustDrop {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := listMapImport(t, false, tc.rule)
			if res.Report.Translated != 0 || res.Report.Dropped != 1 {
				t.Fatalf("got translated=%d partial=%d dropped=%d, want 0/0/1\n%s",
					res.Report.Translated, res.Report.Partial, res.Report.Dropped, res.Report.Markdown())
			}
			hasLine4 := false
			for _, is := range res.Report.Issues {
				if is.Line == 4 && strings.TrimSpace(is.Msg) != "" {
					hasLine4 = true
					break
				}
			}
			if !hasLine4 {
				t.Fatalf("expected issue at line 4, got %+v", res.Report.Issues)
			}
			if listMapEval(t, res, eng, "create", Op{Path: "x/d1", Next: map[string]any{
				"tags": []any{"a"},
				"meta": map[string]any{"a": "x"},
				"name": "x",
			}}, nil) {
				t.Fatalf("%s: untranslatable rule allowed write", tc.name)
			}
		})
	}

	// Partial rule: untranslatable branch becomes false and is reported, while translatable branch still works.
	t.Run("partial_or_branch", func(t *testing.T) {
		res, eng := listMapImport(t, false,
			"    match /p/{id} { allow create: if request.resource.data.tags == ['a', 'b'] || request.resource.data.tags.concat(['b']) == ['a', 'b']; }",
		)
		if res.Report.Partial != 1 || res.Report.Translated != 0 || len(res.Report.Issues) == 0 {
			t.Fatalf("want partial=1 translated=0 with issues, got %+v\n%s", res.Report, res.Report.Markdown())
		}
		if !listMapEval(t, res, eng, "create", Op{Path: "p/d1", Next: map[string]any{"tags": []any{"a", "b"}}}, nil) {
			t.Fatal("partial rule refused translatable branch")
		}
		if listMapEval(t, res, eng, "create", Op{Path: "p/d2", Next: map[string]any{"tags": []any{"a"}}}, nil) {
			t.Fatal("partial rule wrongly allowed untranslatable branch")
		}
	})
}

// TestListMapListQueryPlansSafe checks that list queries needing whole-list or
// whole-map checks on stored documents NEVER return more documents than the rule
// allows (either narrowing accurately or refusing), while claim-only list rules,
// get() under allow read, and unchanged scalar list rules continue to work.
func TestListMapListQueryPlansSafe(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a, b := listMapRandTok(rng), listMapRandTok(rng)

	// 1. Rules on stored documents: list must never widen; get under `allow read` still works.
	res, eng := listMapImport(t, false,
		fmt.Sprintf("    match /list_order/{id} { allow read: if resource.data.tags == ['%s', '%s']; }", b, a),
		fmt.Sprintf("    match /list_dup/{id} { allow list: if resource.data.tags == ['%s', '%s']; }", a, a),
		fmt.Sprintf("    match /list_ne/{id} { allow list: if resource.data.tags != ['%s']; }", a),
		fmt.Sprintf("    match /list_not_eq/{id} { allow list: if !(resource.data.tags == ['%s']); }", a),
		fmt.Sprintf("    match /list_map/{id} { allow read: if resource.data.meta == {'role': '%s', 'tier': 1}; }", a),
		"    match /list_claim_doc/{id} { allow list: if resource.data.scope == request.auth.token.scope; }",
		"    match /list_two_fields/{id} { allow list: if resource.data.a == resource.data.b; }",
		fmt.Sprintf("    match /list_or_pub/{id} { allow list: if resource.data.tags == ['%s', '%s'] || resource.data.public == true; }", b, a),
	)

	// Verify `get` under `allow read` works accurately for both list_order and list_map.
	if !listMapEval(t, res, eng, "get", Op{Path: "list_order/d1", Old: map[string]any{"tags": []any{b, a}}}, nil) {
		t.Error("list_order/get: matching list refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "list_order/d2", Old: map[string]any{"tags": []any{a, b}}}, nil) {
		t.Error("list_order/get: reversed list allowed")
	}
	if !listMapEval(t, res, eng, "get", Op{Path: "list_map/d1", Old: map[string]any{"meta": map[string]any{"tier": 1.0, "role": a}}}, nil) {
		t.Error("list_map/get: matching map refused")
	}
	if listMapEval(t, res, eng, "get", Op{Path: "list_map/d2", Old: map[string]any{"meta": map[string]any{"tier": 1, "role": a, "extra": 1}}}, nil) {
		t.Error("list_map/get: extra-key map allowed")
	}

	planOf := func(coll string, token map[string]any) rules.Plan {
		t.Helper()
		typ, rctx, err := res.Manifest.ListAs(coll, Op{UID: "alice", Token: token})
		if err != nil {
			t.Fatalf("ListAs(%s): %v", coll, err)
		}
		p, err := eng.Plan(t.Context(), rules.PlanRequest{
			Subject:      user("alice", token),
			Action:       "list",
			ResourceType: typ,
			Context:      rctx,
			Parents:      []rules.Ref{{Type: "Collection", ID: coll}},
		})
		if err != nil {
			t.Fatalf("Plan(%s): %v", coll, err)
		}
		return p
	}

	assertNeverAllows := func(coll string, token map[string]any, forbidden []map[string]any) {
		t.Helper()
		p := planOf(coll, token)
		if p.Outcome == rules.PlanDenyAll {
			return
		}
		if p.Outcome == rules.PlanAllowAll {
			t.Errorf("%s: Plan returned AllowAll, leaking forbidden documents", coll)
			return
		}
		for _, doc := range forbidden {
			for _, perm := range p.Permits {
				if perm.Filter != nil && listMapFilterAllows(perm.Filter, doc) {
					t.Errorf("%s: plan filter %+v wrongly matched forbidden doc %v", coll, perm.Filter, doc)
				}
			}
		}
	}

	assertNeverAllows("list_order", nil, []map[string]any{
		{"tags": []any{a, b}},
		{"tags": []any{b, b, a}},
		{"tags": []any{b}},
		{"tags": nil},
		{},
	})
	assertNeverAllows("list_dup", nil, []map[string]any{
		{"tags": []any{a}},
		{"tags": []any{a, a, a}},
		{},
	})
	assertNeverAllows("list_ne", nil, []map[string]any{
		{"tags": []any{a}},
		{},
	})
	assertNeverAllows("list_not_eq", nil, []map[string]any{
		{"tags": []any{a}},
		{},
	})
	assertNeverAllows("list_map", nil, []map[string]any{
		{"meta": map[string]any{"role": a, "tier": 1, "extra": true}},
		{"meta": map[string]any{"role": a}},
		{"meta": nil},
		{},
	})
	assertNeverAllows("list_claim_doc", map[string]any{"scope": []any{b, a}}, []map[string]any{
		{"scope": []any{a, b}},
		{"scope": []any{b}},
		{},
	})
	assertNeverAllows("list_two_fields", nil, []map[string]any{
		{"a": []any{a, b}, "b": []any{b, a}},
		{"a": []any{a}},
		{},
	})

	// OR branch with a normal scalar condition must still allow `public == true`
	// while never leaking a non-public doc with reversed tags.
	pOr := planOf("list_or_pub", nil)
	if pOr.Outcome != rules.PlanConditional {
		t.Fatalf("list_or_pub: outcome = %s, want conditional", pOr.Outcome)
	}
	allowedPub := false
	for _, perm := range pOr.Permits {
		if perm.Filter != nil {
			if listMapFilterAllows(perm.Filter, map[string]any{"public": true}) {
				allowedPub = true
			}
			if listMapFilterAllows(perm.Filter, map[string]any{"public": false, "tags": []any{a, b}}) {
				t.Errorf("list_or_pub: filter %+v leaked non-public reversed-tags doc", perm.Filter)
			}
		}
	}
	if !allowedPub {
		t.Errorf("list_or_pub: plan %+v failed to allow public == true", pOr)
	}

	// 2. Claim-only list rule and unchanged scalar list rule must translate cleanly and work.
	res2, eng2 := listMapImport(t, true,
		fmt.Sprintf("    match /claim_only/{id} { allow list: if request.auth.token.roles == ['%s', '%s']; }", a, b),
		"    match /scalar_list/{id} { allow list: if resource.data.owner == request.auth.uid && resource.data.published == true; }",
	)
	for _, tc := range []struct {
		name  string
		token map[string]any
		want  rules.PlanOutcome
	}{
		{"matching_roles", map[string]any{"roles": []any{a, b}}, rules.PlanAllowAll},
		{"reversed_roles", map[string]any{"roles": []any{b, a}}, rules.PlanDenyAll},
		{"short_roles", map[string]any{"roles": []any{a}}, rules.PlanDenyAll},
		{"missing_roles", map[string]any{}, rules.PlanDenyAll},
	} {
		typ, rctx, err := res2.Manifest.ListAs("claim_only", Op{UID: "alice", Token: tc.token})
		if err != nil {
			t.Fatalf("claim_only/%s ListAs: %v", tc.name, err)
		}
		p, err := eng2.Plan(t.Context(), rules.PlanRequest{
			Subject:      user("alice", tc.token),
			Action:       "list",
			ResourceType: typ,
			Context:      rctx,
			Parents:      []rules.Ref{{Type: "Collection", ID: "claim_only"}},
		})
		if err != nil {
			t.Fatalf("claim_only/%s Plan: %v", tc.name, err)
		}
		if p.Outcome != tc.want {
			t.Errorf("claim_only/%s: outcome = %s, want %s", tc.name, p.Outcome, tc.want)
		}
	}

	typ, rctx, err := res2.Manifest.ListAs("scalar_list", Op{UID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	pScalar, err := eng2.Plan(t.Context(), rules.PlanRequest{
		Subject:      user("alice", nil),
		Action:       "list",
		ResourceType: typ,
		Context:      rctx,
		Parents:      []rules.Ref{{Type: "Collection", ID: "scalar_list"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pScalar.Outcome != rules.PlanConditional || len(pScalar.Permits) != 1 || pScalar.Permits[0].Filter == nil {
		t.Fatalf("scalar_list: plan = %+v, want conditional filter", pScalar)
	}
	if !listMapFilterAllows(pScalar.Permits[0].Filter, map[string]any{"owner": "alice", "published": true}) {
		t.Errorf("scalar_list: filter %+v rejected matching scalar doc", pScalar.Permits[0].Filter)
	}
	if listMapFilterAllows(pScalar.Permits[0].Filter, map[string]any{"owner": "bob", "published": true}) {
		t.Errorf("scalar_list: filter %+v matched wrong owner", pScalar.Permits[0].Filter)
	}
}
