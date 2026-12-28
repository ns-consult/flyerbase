package auth_test

import (
	"context"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Somebody who signed in with one address adds another: both are then the
// same user with the same roles, as the console's /auth/link relies on.
func TestLinkSecondSignIn(t *testing.T) {
	e := setup(t)
	signIn := func(sub, email string) string {
		return e.idp.token(t, sub, "flyerbase-app", map[string]any{"email": email, "email_verified": true})
	}
	home := e.signIn(200, signIn("kc-home", "ann@home.example"))
	if _, err := e.svc.Dir.SetClaims(context.Background(), home.UID, []string{"problem-owner"}, nil, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		t.Fatal(err)
	}

	work := signIn("kc-work", "ann@work.example")
	if got := e.call("/v1/accounts:link", 200, nil, home.AccessToken, `{"idToken":"`+work+`"}`); got.UID != home.UID {
		t.Fatalf("linking changed the uid: %s, want %s", got.UID, home.UID)
	}
	for name, id := range map[string]string{"first": signIn("kc-home", "ann@home.example"), "second": work} {
		got := e.signIn(200, id)
		c, _ := payload(t, got.AccessToken)
		if got.UID != home.UID || !slices.Contains(c.Roles, "problem-owner") {
			t.Errorf("%s address: uid %s (want %s), claims %+v", name, got.UID, home.UID, c)
		}
	}

	// Too late for an address with an account of its own.
	other := signIn("kc-other", "ann@other.example")
	if e.signIn(200, other).UID == home.UID {
		t.Fatal("a third address must be somebody else")
	}
	e.call("/v1/accounts:link", 409, nil, home.AccessToken, `{"idToken":"`+other+`"}`)
}
