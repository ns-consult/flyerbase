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
	// Later ones that say less take nothing back and write nothing.
	in("ana", claims("ana@example.com", false, ""))
	in("ana", claims("ANA@example.com", true, "Ana Ruiz"))
	in("ana", nil)
	is(ana, "ana@example.com", true, "Ana Ruiz")
	if updates() != 0 {
		t.Fatal("a sign-in that said nothing new was written")
	}

	// What changed at the provider changes here. A new address is only theirs
	// if the provider says so of that one.
	in("ana", claims("ana@new.example", true, "Ana Ruiz Gil"))
	is(ana, "ana@new.example", true, "Ana Ruiz Gil")
	in("ana", claims("ana@third.example", false, "Ana Ruiz Gil"))
	is(ana, "ana@third.example", false, "Ana Ruiz Gil")
	if updates() != 2 {
		t.Fatalf("two changes took %d events", updates())
	}

	// An address that is confirmed later.
	bo := in("bo", claims("bo@example.com", false, ""))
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

// Only the account at a provider that an address or a name came from changes
// it, not another one of the same person. What an import brought stays until
// a provider has said the same.
func TestOnlyWhereItCameFromChangesTheProfile(t *testing.T) {
	e := setup(t)
	by := event.Origin{Source: "//t", AuthType: event.AuthSystem}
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
	in := func(sub string, c map[string]any) *auth.Token {
		t.Helper()
		return e.signIn(200, e.idp.token(t, sub, "flyerbase-app", c))
	}

	// The first account knows no name, so that comes from the second.
	gus := in("gus", claims("gus@example.com", true, ""))
	e.call("/v1/accounts:link", 200, nil, gus.AccessToken, `{"idToken":"`+e.idp.token(t, "gus-work", "flyerbase-app", claims("gus@work.example", true, "Gus"))+`"}`)
	is(gus.UID, "gus@example.com", true, "Gus")
	in("gus-work", claims("gus@other.example", true, "Gus W."))
	is(gus.UID, "gus@example.com", true, "Gus W.")
	in("gus", claims("gus@home.example", true, "Augustus"))
	is(gus.UID, "gus@home.example", true, "Gus W.")

	// An import, whose name isn't the provider's.
	iss := in("hal-first", nil)
	first, err := e.svc.Dir.Get(t.Context(), iss.UID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Dir.Import(t.Context(), []auth.ImportUser{{UID: "hal", Email: "hal@example.com", EmailVerified: true, DisplayName: "Captain Hal",
		Providers: []auth.ProviderLink{{Issuer: first.Providers[0].Issuer, Subject: "hal"}}}}, false, nil, by); err != nil {
		t.Fatal(err)
	}
	in("hal", claims("hal@old.example", true, "Hal"))
	is("hal", "hal@example.com", true, "Captain Hal")
	in("hal", claims("hal@example.com", true, "Hal")) // now it is known whose address it is
	in("hal", claims("hal@new.example", true, "Hal"))
	is("hal", "hal@new.example", true, "Captain Hal")
}
