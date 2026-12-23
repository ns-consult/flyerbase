package caller

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

func TestPerson(t *testing.T) {
	ann := Principal{AuthType: event.AuthUser, ID: "ann"}
	annAgent := Principal{AuthType: event.AuthAgent, ID: "client:claude-code:ann", OnBehalfOf: "ann"}
	annOther := Principal{AuthType: event.AuthAgent, ID: "client:codex:ann", OnBehalfOf: "ann"}
	bob := Principal{AuthType: event.AuthAgent, ID: "client:claude-code:bob", OnBehalfOf: "bob"}
	house := Principal{AuthType: event.AuthAgent, ID: "lead"}
	anon := Principal{AuthType: event.AuthAnonymous, ID: "x"}
	for _, c := range []struct {
		a, b Principal
		same bool
	}{
		{ann, annAgent, true},      // a person and their agent
		{annAgent, annOther, true}, // two agents of one person
		{annAgent, bob, false},
		{house, house, false}, // no person: compare agents instead
		{anon, anon, false},
		{ann, house, false},
	} {
		if got := SamePerson(c.a, c.b); got != c.same {
			t.Errorf("SamePerson(%s, %s) = %v, want %v", c.a.ID, c.b.ID, got, c.same)
		}
	}
}
