package auth_test

import (
	"net/http"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// What the identity provider says of a person is kept at a sign-in.
func TestSignInKeepsWhatTheProviderSays(t *testing.T) {
	e := setup(t)
	var seen []auth.User
	e.hook = func(_ http.ResponseWriter, req auth.HookRequest) {
		seen = append(seen, *req.User)
	}
	is := func(uid, email string, verified bool, name string) {
		t.Helper()
		u, err := e.svc.Dir.Get(t.Context(), uid)
		if err != nil || u.Email != email || u.EmailVerified != verified || u.DisplayName != name {
			t.Fatalf("have %q %v %q (%v), want %q %v %q", u.Email, u.EmailVerified, u.DisplayName, err, email, verified, name)
		}
	}
	claims := func(email string, verified bool, name string) map[string]any {
		return map[string]any{"email": email, "email_verified": verified, "name": name}
	}
	in := func(sub string, c map[string]any) string {
		t.Helper()
		return e.signIn(200, e.idp.token(t, sub, "flyerbase-app", c)).UID
	}
	updates := func() int { return streamTypes(t, e)[event.UserUpdated] }

	// The first sign-in: in the record and in what the hooks get.
	ana := in("ana", claims("ana@example.com", true, "Ana Ruiz"))
	is(ana, "ana@example.com", true, "Ana Ruiz")
	if len(seen) != 2 || !seen[0].EmailVerified || seen[0].DisplayName != "Ana Ruiz" || !seen[1].EmailVerified {
		t.Fatalf("the hooks got %+v", seen)
	}
	if updates() != 0 {
		t.Fatal("a first sign-in took more than one event")
	}
	// Later ones take nothing back and write nothing.
	in("ana", claims("ana@example.com", false, ""))
	in("ana", claims("other@example.com", true, "Somebody"))
	in("ana", nil)
	is(ana, "ana@example.com", true, "Ana Ruiz")
	if updates() != 0 {
		t.Fatal("a sign-in that said nothing new was written")
	}

	// An address that is confirmed later, and only that very address.
	bo := in("bo", claims("bo@example.com", false, ""))
	is(bo, "bo@example.com", false, "")
	in("bo", claims("bo@elsewhere.example", true, ""))
	is(bo, "bo@example.com", false, "")
	in("bo", claims("Bo@Example.com", true, "Bo"))
	is(bo, "bo@example.com", true, "Bo")

	// A provider that knows no address, then one that does.
	cy := in("cy", nil)
	is(cy, "", false, "")
	in("cy", claims("", true, ""))
	is(cy, "", false, "")
	in("cy", claims("cy@example.com", true, "Cy"))
	is(cy, "cy@example.com", true, "Cy")

	// A link to somebody anonymous, and a user who keeps their Firebase uid.
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	e.call("/v1/accounts:link", 200, nil, anon.AccessToken, `{"idToken":"`+e.idp.token(t, "di", "flyerbase-app", claims("di@example.com", true, "Di"))+`"}`)
	is(anon.UID, "di@example.com", true, "Di")
	e.signIn(200, e.fb.token(t, "fb-ed", "acme-firebase", claims("ed@example.com", true, "Ed")))
	is("fb-ed", "ed@example.com", true, "Ed")
	if made := seen[len(seen)-2]; !made.EmailVerified || made.DisplayName != "Ed" {
		t.Fatalf("beforeUserCreated got %+v", made)
	}

	// Somebody who is disabled gets no change.
	fay := in("fay", claims("fay@example.com", false, ""))
	if _, err := e.svc.Dir.SetDisabled(t.Context(), fay, true, event.Origin{Source: "//t", AuthType: event.AuthSystem}); err != nil {
		t.Fatal(err)
	}
	e.signIn(403, e.idp.token(t, "fay", "flyerbase-app", claims("fay@example.com", true, "Fay")))
	is(fay, "fay@example.com", false, "")
}
