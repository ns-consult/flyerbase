package auth_test

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
)

// fbToken is a Firebase Auth ID token for a Firebase project, signed by f
// the way securetoken signs them (RS256, iss and aud from the project).
func fbToken(t *testing.T, f *fakeIssuer, project, sub string, extra map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: f.key, KeyID: "rk1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := map[string]any{"user_id": sub, "auth_time": now.Add(-time.Minute).Unix(),
		"firebase": map[string]any{"sign_in_provider": "google.com", "identities": map[string]any{}}}
	for k, v := range extra {
		c[k] = v
	}
	tok, err := jwt.Signed(s).Claims(jwt.Claims{
		Issuer: authn.FirebaseIssuer(project), Subject: sub, Audience: jwt.Audience{project},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Hour)),
	}).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func principalOf(t *testing.T, a caller.Authenticator, tok string) (caller.Principal, error) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	return a.Principal(r)
}

// A request with a Firebase ID token gets the same principal as one with
// the Flyerbase token the Auth API issues for that user, whether the
// Firebase project's upstream preserves the uid or links a new one.
func TestFirebaseIDTokenSamePrincipalAsFlyerbaseToken(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kept, linked := newFakeIssuer(t), newFakeIssuer(t)
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams,
		auth.Upstream{Issuer: authn.FirebaseIssuer("acme-kept"), Audience: "acme-kept", JWKSURL: kept.srv.URL + "/certs",
			Kind: auth.KindUser, PreserveSubject: true},
		auth.Upstream{Issuer: authn.FirebaseIssuer("acme-linked"), Audience: "acme-linked", JWKSURL: linked.srv.URL + "/certs",
			Kind: auth.KindUser})
	live := liveauth.Start(ctx, e.js, "acme", "dev", 5*time.Second)
	fbv := &authn.Verifier{Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.api.URL + "/.well-known/jwks.json"}
	admin := event.Origin{AuthType: event.AuthSystem, AuthID: "test"}

	for _, tc := range []struct {
		project string
		iss     *fakeIssuer
		sub     string
		anon    bool
		sameUID bool
	}{
		{"acme-kept", kept, "fbUidKept", false, true},
		{"acme-linked", linked, "fbUidLinked", false, false},
		{"acme-kept", kept, "fbUidAnon", true, true},
	} {
		t.Run(tc.sub, func(t *testing.T) {
			a := caller.Authenticator{
				Verifier: authn.Accept(fbv, auth.FirebaseTokens(e.js, "acme", "dev", tc.project, tc.iss.srv.URL+"/certs")),
				Live:     live,
			}
			extra := map[string]any{"email": tc.sub + "@example.com", "email_verified": true, "plan": "pro"}
			if tc.anon {
				extra = map[string]any{"firebase": map[string]any{"sign_in_provider": "anonymous"}}
			}
			idToken := fbToken(t, tc.iss, tc.project, tc.sub, extra)
			signedIn := e.signIn(200, idToken)
			if (signedIn.UID == tc.sub) != tc.sameUID {
				t.Fatalf("uid %q for Firebase uid %q", signedIn.UID, tc.sub)
			}
			if _, err := e.svc.Dir.SetClaims(ctx, signedIn.UID, []string{"editor"}, nil, admin); err != nil {
				t.Fatal(err)
			}
			waitRoles(t, live, signedIn.UID, "editor")

			want, err := principalOf(t, a, signedIn.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			got, err := principalOf(t, a, idToken)
			if err != nil {
				t.Fatalf("Firebase ID token refused: %v", err)
			}
			if got.ID != want.ID || got.AuthType != want.AuthType || !slices.Equal(got.Roles, want.Roles) {
				t.Fatalf("Firebase token principal %+v, Flyerbase token principal %+v", got, want)
			}
			if got.ID != signedIn.UID || !slices.Equal(got.Roles, []string{"editor"}) {
				t.Fatalf("principal %+v, want uid %q with live roles", got, signedIn.UID)
			}
			ref := got.Ref()
			if ref.Properties["uid"] != tc.sub {
				t.Fatalf("rules uid %v, want the Firebase uid %q", ref.Properties["uid"], tc.sub)
			}
			if tok, _ := ref.Properties["token"].(map[string]any); !tc.anon && (tok["email"] != tc.sub+"@example.com" || tok["plan"] != "pro") {
				t.Fatalf("rules token %v", ref.Properties["token"])
			}

			// So does signing them out everywhere, for sign-ins from before.
			if _, err := e.svc.Dir.SignOut(ctx, signedIn.UID, time.Now, admin); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				_, err := principalOf(t, a, idToken)
				if errors.Is(err, caller.ErrSignedOut) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("a Firebase token from before the sign-out: %v", err)
				}
			}
			extra["auth_time"] = time.Now().Add(2 * time.Second).Unix()
			if _, err := principalOf(t, a, fbToken(t, tc.iss, tc.project, tc.sub, extra)); err != nil {
				t.Fatalf("a Firebase token of a later sign-in: %v", err)
			}

			// Disabling the user refuses its Firebase tokens too.
			if _, err := e.svc.Dir.SetDisabled(ctx, signedIn.UID, true, admin); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				_, err := principalOf(t, a, idToken)
				if errors.Is(err, caller.ErrDisabled) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("disabled user's Firebase token: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}

	// A token for another Firebase project is refused, not mapped.
	a := caller.Authenticator{Verifier: authn.Accept(fbv, auth.FirebaseTokens(e.js, "acme", "dev", "acme-kept", kept.srv.URL+"/certs"))}
	if _, err := principalOf(t, a, fbToken(t, kept, "acme-linked", "x", nil)); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Fatalf("other project's token: %v", err)
	}
}

func waitRoles(t *testing.T, live *liveauth.Watcher, uid string, roles ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if u, ok := live.Lookup(uid); ok && slices.Equal(u.Roles, roles) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("live roles for %s never became %v", uid, roles)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The flags every service registers give it the same Firebase handling:
// storage and config use Apply, the others Verifier and AppCheckVerifier.
func TestFirebaseFlags(t *testing.T) {
	e := setup(t)
	fb := newFakeIssuer(t)
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams,
		auth.Upstream{Issuer: authn.FirebaseIssuer("acme-svc"), Audience: "acme-svc", JWKSURL: fb.srv.URL + "/certs",
			Kind: auth.KindUser, PreserveSubject: true})
	fbv := &authn.Verifier{Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.api.URL + "/.well-known/jwks.json"}

	parse := func(args ...string) *auth.FirebaseFlags {
		fs := flag.NewFlagSet("svc", flag.ContinueOnError)
		f := auth.RegisterFirebaseFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f
	}
	if err := parse("-require-app-check").Check("https://auth.acme-dev.test"); err == nil {
		t.Fatal("-require-app-check without -firebase-app-check accepted")
	}
	if err := parse("-firebase-project=acme-svc").Check(""); err == nil {
		t.Fatal("-firebase-project without -issuer accepted")
	}

	f := parse("-firebase-project=acme-svc", "-firebase-jwks="+fb.srv.URL+"/certs", "-firebase-app-check=42")
	if err := f.Check("https://auth.acme-dev.test"); err != nil {
		t.Fatal(err)
	}
	var a caller.Authenticator
	f.Apply(&a, e.js, "acme", "dev", fbv)
	if a.AppCheck == nil || a.RequireAppCheck {
		t.Fatalf("App Check not applied: %+v", a)
	}
	idToken := fbToken(t, fb, "acme-svc", "svcUid", nil)
	signedIn := e.signIn(200, idToken)
	want, err := principalOf(t, a, signedIn.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	got, err := principalOf(t, a, idToken)
	if err != nil || got.ID != want.ID || got.AuthType != want.AuthType || got.ID != "svcUid" {
		t.Fatalf("Firebase principal %+v (%v), Flyerbase principal %+v", got, err, want)
	}

	// Without the Firebase flags a service takes Flyerbase tokens only.
	var plain caller.Authenticator
	parse().Apply(&plain, e.js, "acme", "dev", fbv)
	if plain.AppCheck != nil {
		t.Fatal("App Check set without the flag")
	}
	if _, err := principalOf(t, plain, idToken); !errors.Is(err, caller.ErrUnauthenticated) {
		t.Fatalf("Firebase token without -firebase-project: %v", err)
	}
	if _, err := principalOf(t, plain, signedIn.AccessToken); err != nil {
		t.Fatal(err)
	}
}
