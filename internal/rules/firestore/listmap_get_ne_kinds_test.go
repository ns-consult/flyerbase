package firestore

import "testing"

// TestGetLookupNumberInequalityOtherKinds checks Firestore's answer for
// get() != a number after another rule makes the lookup field numeric:
// a present text, null, bool, list or map is unequal to 5, so the write
// is allowed. A missing field still denies.
func TestGetLookupNumberInequalityOtherKinds(t *testing.T) {
	res, eng := listMapImport(t, true,
		"    match /teams/{team} { allow read: if true; }",
		"    match /force/{id} { allow get: if get(/databases/$(database)/documents/teams/t).data.n == 5; }",
		"    match /items/{id} { allow create: if get(/databases/$(database)/documents/teams/a).data.n != request.resource.data.m; }",
		"    match /force_m/{id} { allow create: if request.resource.data.m == 5; }",
		"    match /pair/{id} { allow create: if get(/databases/$(database)/documents/teams/a).data.n != get(/databases/$(database)/documents/teams/b).data.n; }",
	)

	for _, tc := range []struct {
		name string
		val  any
	}{
		{"text", "5"},
		{"null", nil},
		{"bool", true},
		{"list", []any{int64(5)}},
		{"map", map[string]any{"x": int64(1)}},
	} {
		store := listMapStore{
			"teams/t": {data: map[string]any{"n": int64(5)}},
			"teams/a": {data: map[string]any{"n": tc.val}},
			"teams/b": {data: map[string]any{"n": int64(5)}},
		}
		if !listMapEval(t, res, eng, "create", Op{Path: "items/d1", Next: map[string]any{"m": int64(5)}}, store) {
			t.Errorf("get(a).n %#v != request m 5: denied, Firestore allows a present value of another kind", tc.val)
		}
		if !listMapEval(t, res, eng, "create", Op{Path: "pair/d1", Next: map[string]any{}}, store) {
			t.Errorf("get(a).n %#v != get(b).n 5: denied, Firestore allows a present value of another kind", tc.val)
		}
	}

	missing := listMapStore{
		"teams/t": {data: map[string]any{"n": int64(5)}},
		"teams/a": {data: map[string]any{"other": int64(1)}},
		"teams/b": {data: map[string]any{"n": int64(5)}},
	}
	if listMapEval(t, res, eng, "create", Op{Path: "items/d1", Next: map[string]any{"m": int64(5)}}, missing) {
		t.Error("missing get(a).n != 5: allowed, Firestore denies a missing value")
	}

	same := listMapStore{
		"teams/t": {data: map[string]any{"n": int64(5)}},
		"teams/a": {data: map[string]any{"n": int64(5)}},
		"teams/b": {data: map[string]any{"n": int64(5)}},
	}
	if listMapEval(t, res, eng, "create", Op{Path: "items/d1", Next: map[string]any{"m": int64(5)}}, same) {
		t.Error("get(a).n 5 != request m 5: allowed, equal numbers")
	}
}
