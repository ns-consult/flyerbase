package dataapi

import (
	"context"
	"errors"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

func TestGovernanceStampsEvents(t *testing.T) {
	f := setup(t)
	f.api.Governance = map[string]Governance{
		"posts":    {Sensitivity: event.Confidential, Purpose: []string{"support", "analytics"}},
		"projects": {Sensitivity: event.Public},
	}
	if st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/g1", body: post("alice", "private", false)}); st != 201 {
		t.Fatal(st, out)
	}
	ev, _, ok, err := f.log.Current(context.Background(), "posts/g1")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ev.Sensitivity != event.Confidential || ev.Purpose != "support,analytics" {
		t.Fatalf("sensitivity %q purpose %q", ev.Sensitivity, ev.Purpose)
	}
	if st, out := f.do(t, call{who: "alice", method: "PATCH", path: "posts/g1?updateMask=title", body: map[string]any{"title": "n"}}); st != 200 {
		t.Fatal(st, out)
	}
	if ev, _, _, _ = f.log.Current(context.Background(), "posts/g1"); ev.Sensitivity != event.Confidential {
		t.Fatalf("update: %q", ev.Sensitivity)
	}

	// A contract never lowers the platform's level.
	e := &event.Event{Sensitivity: event.Internal}
	f.api.govern(e, "projects/x")
	if e.Sensitivity != event.Internal || e.Purpose != "" {
		t.Fatalf("lowered: %+v", e)
	}
	// Collections without a contract are untouched.
	e = &event.Event{Sensitivity: event.Internal}
	f.api.govern(e, "tasks/t1")
	if e.Sensitivity != event.Internal || e.Purpose != "" {
		t.Fatalf("ungoverned: %+v", e)
	}
}

func TestParseGovernance(t *testing.T) {
	m, err := ParseGovernance([]byte(`{"tickets": {"sensitivity": "internal", "purpose": ["support"]}}`))
	if err != nil || m["tickets"].Sensitivity != event.Internal {
		t.Fatal(m, err)
	}
	for _, bad := range []string{`{"t": {"sensitivity": "secret"}}`, `{"t": {"purpose": ["a,b"]}}`, `[]`} {
		if _, err := ParseGovernance([]byte(bad)); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
