package caller

import (
	"errors"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

type liveMap map[string]LiveUser

func (m liveMap) Lookup(uid string) (LiveUser, bool) { u, ok := m[uid]; return u, ok }

func TestApplyLive(t *testing.T) {
	d := liveMap{
		"alice": {Roles: []string{"editor"}},
		"bob":   {Disabled: true},
		"gone":  {Deleted: true},
	}
	user := func(id string) Principal {
		return Principal{AuthType: event.AuthUser, ID: id, Roles: []string{"admin"}}
	}
	if p, err := ApplyLive(d, user("alice")); err != nil || !slices.Equal(p.Roles, []string{"editor"}) {
		t.Fatalf("alice: %+v %v", p, err)
	}
	for _, id := range []string{"bob", "gone"} {
		if _, err := ApplyLive(d, user(id)); !errors.Is(err, ErrDisabled) || !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if p, _ := ApplyLive(d, user("carol")); !slices.Equal(p.Roles, []string{"admin"}) {
		t.Fatalf("unknown user keeps token roles: %+v", p)
	}
	if p, _ := ApplyLive(nil, user("bob")); p.ID != "bob" {
		t.Fatal("nil directory changed the principal")
	}

	agent := Principal{AuthType: event.AuthAgent, ID: "triage", Roles: []string{"agent"}, OnBehalfOf: "alice", OnBehalfRoles: []string{"admin"}}
	p, err := ApplyLive(d, agent)
	if err != nil || !slices.Equal(p.OnBehalfRoles, []string{"editor"}) || !slices.Equal(p.Roles, []string{"agent"}) {
		t.Fatalf("agent for alice: %+v %v", p, err)
	}
	agent.OnBehalfOf = "bob"
	if _, err := ApplyLive(d, agent); !errors.Is(err, ErrDisabled) {
		t.Fatalf("agent for a disabled user: %v", err)
	}
	if !agent.Concerns("bob") || agent.Concerns("triage") || !user("alice").Concerns("alice") {
		t.Fatal("Concerns")
	}
	wl := Principal{AuthType: event.AuthWorkload, ID: "bob", Roles: []string{"admin"}}
	if p, err := ApplyLive(d, wl); err != nil || !slices.Equal(p.Roles, []string{"admin"}) || wl.Concerns("bob") {
		t.Fatalf("workloads are not users: %+v %v", p, err)
	}
}
