package dataapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// TestGetLookupNumberInequalityOtherKindsHTTP checks the Data API for the
// same Firestore rule: once a get() field is numeric, != 5 must allow a
// write when the looked-up value is text, null, bool, list or map.
func TestGetLookupNumberInequalityOtherKindsHTTP(t *testing.T) {
	d := newListMapDocs(t, true,
		"    match /teams/{team} { allow read, write: if true; }",
		"    match /force/{id} { allow get: if get(/databases/$(database)/documents/teams/t).data.n == 5; }",
		"    match /items/{id} { allow create: if get(/databases/$(database)/documents/teams/a).data.n != request.resource.data.m; }",
		"    match /force_m/{id} { allow create: if request.resource.data.m == 5; }",
	)
	colls := map[string]string{}
	for _, part := range strings.Split(d.m.EntitiesFlag(), ",") {
		typ, coll, ok := strings.Cut(part, "=")
		if ok {
			colls[typ] = coll
		}
	}
	d.eng.Loader = ruledata.Loader{Log: d.api.Log, Collections: colls}
	alice := listMapClaimsHeader("alice", nil)

	if st, said := d.batchWrite(alice, "set", "teams/t", map[string]any{"n": 5}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/t: %d %s", st, said)
	}

	for _, tc := range []struct {
		id  string
		val any
	}{
		{"text", "5"},
		{"null", nil},
		{"bool", true},
		{"list", []any{5}},
		{"map", map[string]any{"x": 1}},
	} {
		if st, said := d.batchWrite(alice, "set", "teams/a", map[string]any{"n": tc.val}, nil); st != http.StatusOK {
			t.Fatalf("seed teams/a %s: %d %s", tc.id, st, said)
		}
		st, said := d.batchWrite(alice, "create", "items/"+tc.id, map[string]any{"m": 5}, nil)
		if st != http.StatusOK {
			t.Errorf("create items/%s with get(a).n %#v != m 5: got HTTP %d (%s), want 200", tc.id, tc.val, st, said)
		}
	}

	if st, said := d.batchWrite(alice, "set", "teams/a", map[string]any{"n": 5}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/a number: %d %s", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "items/same", map[string]any{"m": 5}, nil); st != http.StatusForbidden {
		t.Errorf("create items/same with equal numbers: got HTTP %d (%s), want 403", st, said)
	}
}
