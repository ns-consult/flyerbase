package dataapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// TestListMapGetNumberOrUID checks that get() of a number beside a literal
// still gives Firestore's answer when the looked-up field is another kind:
// "5" == 5 is false, so a true || sibling must still allow the write.
func TestListMapGetNumberOrUID(t *testing.T) {
	d := newListMapDocs(t, true,
		"    match /teams/{team} { allow read, write: if true; }",
		"    match /items/{id} { allow create: if get(/databases/$(database)/documents/teams/t).data.n == 5 || request.auth.uid == 'alice'; }",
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
	if st, said := d.batchWrite(alice, "set", "teams/t", map[string]any{"n": "5"}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/t: %d %s", st, said)
	}

	st, said := d.batchWrite(alice, "create", "items/i1", map[string]any{"ok": true}, nil)
	if st != http.StatusOK {
		t.Fatalf("create items/i1 with get().n == 5 || uid == alice, teams/t.n = \"5\": got HTTP %d (%s), want 200", st, said)
	}

	if st, said := d.batchWrite(alice, "set", "teams/t", map[string]any{"n": 5}, nil); st != http.StatusOK {
		t.Fatalf("seed teams/t with n=5: %d %s", st, said)
	}
	if st, said := d.batchWrite(alice, "create", "items/i2", map[string]any{"ok": true}, nil); st != http.StatusOK {
		t.Fatalf("create items/i2 with matching numeric get().n: got HTTP %d (%s), want 200", st, said)
	}
}
