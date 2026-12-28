package caller

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// The user an agent acts for has their uid for Firestore rules, and none of
// the agent's claims.
func TestDelegatedUserHasUID(t *testing.T) {
	p := Principal{ID: "agent-1", AuthType: event.AuthAgent, OnBehalfOf: "alice", Token: map[string]any{"admin": true}}
	u := p.User()
	if u.Properties["uid"] != "alice" {
		t.Errorf("uid = %v, want alice", u.Properties["uid"])
	}
	if _, ok := u.Properties["token"]; ok {
		t.Errorf("the user got the agent's token: %v", u.Properties["token"])
	}
}
