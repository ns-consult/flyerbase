package auth_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// What a hook answers beside roles and claims, as a Firebase blocking function can.
func TestHooksChangeTheUserAndTheSession(t *testing.T) {
	e := setup(t)
	answers := map[string]string{
		auth.BeforeUserCreated:  `{"displayName":"Ana of Acme","emailVerified":true,"roles":["editor"]}`,
		auth.BeforeUserSignedIn: `{"sessionClaims":{"via":"acme","tier":"trial"}}`,
	}
	e.hook = func(w http.ResponseWriter, req auth.HookRequest) { _, _ = w.Write([]byte(answers[req.Hook])) }
	in := func(want int) *auth.Token {
		t.Helper()
		return e.signIn(want, e.idp.token(t, "ana", "flyerbase-app", map[string]any{"email": "ana@example.com", "name": "ana1"}))
	}
	claims := func(tok *auth.Token) map[string]any {
		t.Helper()
		c, _ := payload(t, tok.AccessToken)
		return c.Custom
	}
	refresh := func(tok *auth.Token) *auth.Token {
		t.Helper()
		return e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}, "", "")
	}

	first := in(200)
	u, err := e.svc.Dir.Get(context.Background(), first.UID)
	if err != nil || u.DisplayName != "Ana of Acme" || !u.EmailVerified || !slices.Equal(u.Roles, []string{"editor"}) || u.Custom != nil {
		t.Fatalf("user %+v, %v", u, err)
	}
	if c := claims(refresh(refresh(first))); claims(first)["via"] != "acme" || c["via"] != "acme" || len(c) != 2 {
		t.Errorf("session claims %v, refreshed %v", claims(first), c)
	}

	// Claims of the user stay beside those of the session, which win. The next
	// sign-in has its own.
	answers[auth.BeforeUserSignedIn] = `{"claims":{"tier":"gold","org":"acme"},"sessionClaims":{"tier":"trial"}}`
	second := in(200)
	if c := claims(second); c["tier"] != "trial" || c["org"] != "acme" || c["via"] != nil {
		t.Errorf("claims of the second sign-in %v", c)
	}
	events := len(e.events(first.UID))
	answers[auth.BeforeUserSignedIn] = `{"claims":{"tier":"gold","org":"acme"}}`
	if c := claims(in(200)); c["tier"] != "gold" {
		t.Errorf("claims of the third sign-in %v", c)
	}
	if c := claims(refresh(second)); c["tier"] != "trial" {
		t.Errorf("the second session has %v after the third sign-in", c)
	}
	if got := len(e.events(first.UID)); got != events {
		t.Errorf("a hook that changed nothing wrote %d events", got-events)
	}

	// A hook can block somebody for good, and can't give what it doesn't have.
	answers[auth.BeforeUserSignedIn] = `{"disabled":true}`
	in(403)
	answers[auth.BeforeUserSignedIn] = ``
	in(403)
	answers[auth.BeforeUserCreated] = `{"sessionClaims":{"a":1}}`
	e.signIn(403, e.idp.token(t, "bo", "flyerbase-app", nil))
}
