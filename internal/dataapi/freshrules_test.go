package dataapi

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
)

const lookupRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /flags/{id} { allow read, write: if request.auth != null; }
    match /parents/{id} { allow read, write: if request.auth != null; }
    match /children/{id} {
      allow create: if exists(/databases/$(database)/documents/parents/$(request.auth.uid));
    }
    match /notes/{id} {
      allow read, write: if get(/databases/$(database)/documents/flags/notes).data.open == true;
    }
  }
}`

// overHTTP asks f's engine as a rules service of its own.
func overHTTP(t *testing.T, f fixture) (*rules.Engine, caller.Authorizer) {
	t.Helper()
	eng := f.api.Rules.(*rules.Engine)
	srv := httptest.NewServer(rules.Handler(eng))
	t.Cleanup(srv.Close)
	return eng, &rules.Client{BaseURL: srv.URL}
}

// What a rule looks up is as the commit log has it, however far behind the
// projection is. Here it stands still.
func TestRulesLookUpWhatIsCommitted(t *testing.T) {
	f, stop := setupFirestoreRules(t, lookupRules)
	_, f.api.Rules = overHTTP(t, f)
	other := *f.api
	srv := httptest.NewServer(other.Handler())
	t.Cleanup(srv.Close)
	g := fixture{srv: srv, log: f.log, api: &other}

	must := func(f fixture, want int, c call) float64 {
		t.Helper()
		st, out := f.do(t, c)
		if st != want {
			t.Fatalf("%s %s: status %d, want %d: %v", c.method, c.path, st, want, out)
		}
		v, _ := out["version"].(float64)
		return v
	}
	must(f, 201, call{who: "ann", method: "POST", path: "flags/notes", body: map[string]any{"open": true}})
	v := must(f, 201, call{who: "ann", method: "POST", path: "notes/n", body: map[string]any{"text": "x"}})
	must(f, 200, call{who: "ann", method: "GET", path: fmt.Sprintf("notes/n?minVersion=%d", int64(v))})
	stop()

	// A parent and at once its child, through two replicas.
	for i := range 50 {
		who, a, b := fmt.Sprintf("u%d", i), f, g
		if i%2 == 1 {
			a, b = g, f
		}
		must(b, 403, call{who: who, method: "POST", path: "children/early" + who, body: map[string]any{}})
		must(a, 201, call{who: who, method: "POST", path: "parents/" + who, body: map[string]any{}})
		must(b, 201, call{who: who, method: "POST", path: "children/" + who, body: map[string]any{}})
		must(a, 200, call{who: who, method: "DELETE", path: "parents/" + who})
		must(b, 403, call{who: who, method: "POST", path: "children/late" + who, body: map[string]any{}})
	}

	// A right that is taken away is gone for everything that follows.
	must(g, 200, call{who: "ann", method: "PATCH", path: "flags/notes?updateMask=open", body: map[string]any{"open": false}})
	must(f, 403, call{who: "ann", method: "PATCH", path: "notes/n?updateMask=text", body: map[string]any{"text": "y"}})
	must(f, 403, call{who: "ann", method: "GET", path: "notes/n"})
	must(g, 200, call{who: "ann", method: "PATCH", path: "flags/notes?updateMask=open", body: map[string]any{"open": true}})
	must(f, 200, call{who: "ann", method: "GET", path: "notes/n"})
}

// If the documents that a rule needs can't be read, nothing is decided: the
// answer is neither yes nor no.
func TestRulesThatCantLookUpAreUnavailable(t *testing.T) {
	f, _ := setupFirestoreRules(t, lookupRules)
	eng, client := overHTTP(t, f)
	if st, out := f.do(t, call{who: "ann", method: "POST", path: "flags/notes", body: map[string]any{"open": true}}); st != 201 {
		t.Fatal(st, out)
	}
	st, out := f.do(t, call{who: "ann", method: "POST", path: "notes/n", body: map[string]any{"text": "x"}})
	if st != 201 {
		t.Fatal(st, out)
	}
	if err := f.api.WaitStrong(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	l := eng.Loader.(ruledata.Loader)
	gone := scope
	gone.Env = "gone" // a log that nobody answers for
	l.Log, l.Timeout = &commitlog.Log{JS: f.log.JS, Scope: gone}, 200*time.Millisecond
	eng.Loader = l
	for name, az := range map[string]caller.Authorizer{"in process": eng, "over HTTP": client} {
		f.api.Rules = az
		for _, c := range []call{
			{who: "ann", method: "GET", path: "notes/n"},
			{who: "ann", method: "PATCH", path: "notes/n?updateMask=text", body: map[string]any{"text": "y"}},
			{who: "ann", method: "POST", path: "children/c", body: map[string]any{}},
		} {
			if st, out := f.do(t, c); st != 503 {
				t.Errorf("%s: %s %s: status %d, want 503: %v", name, c.method, c.path, st, out)
			}
		}
		// Rules that look nothing up go on.
		if st, out := f.do(t, call{who: "ann", method: "GET", path: "flags/notes"}); st != 200 {
			t.Errorf("%s: a rule without a lookup: status %d: %v", name, st, out)
		}
	}
}
