package auth_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// flyerbaseCaller reads callers as the APIs do, from Flyerbase tokens.
func (e *env) flyerbaseCaller(tok string) caller.Principal {
	e.t.Helper()
	a := caller.Authenticator{Verifier: &authn.Verifier{
		Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.api.URL + "/.well-known/jwks.json"}}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	p, err := a.Principal(r)
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func importedRules(t *testing.T, src string) (*rules.Engine, *firestore.Manifest) {
	t.Helper()
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Issues) > 0 {
		t.Fatalf("not translated: %+v", res.Report.Issues)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs), m
}

// A rule that reads the ID token decides the same for a user with a Firebase ID
// token and with the Flyerbase token that they get for it.
func TestRulesDecideTheSameForBothTokens(t *testing.T) {
	e := setup(t)
	eng, m := importedRules(t, `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /email/{id} { allow get: if request.auth.token.email == 'ana@example.com'; }
    match /domain/{id} { allow get: if request.auth.token.email.matches('.*@example[.]com') && request.auth.token.email_verified; }
    match /verified/{id} { allow get: if request.auth.token.email_verified == true; }
    match /unverified/{id} { allow get: if request.auth.token.email_verified == false; }
    match /name/{id} { allow get: if request.auth.token.name == 'Ana Ruiz'; }
    match /google/{id} { allow get: if request.auth.token.firebase.sign_in_provider == 'google.com'; }
    match /anonymous/{id} { allow get: if request.auth.token.firebase.sign_in_provider == 'anonymous'; }
    match /person/{id} { allow get: if request.auth != null && request.auth.token.firebase.sign_in_provider != 'anonymous'; }
    match /custom/{id} { allow get: if request.auth.token.plan == 'pro'; }
    match /sub/{id} { allow get: if request.auth.token.sub == request.auth.uid && request.auth.token.user_id == id; }
    match /since/{id} { allow get: if request.auth.token.auth_time > 1000; }
  }
}`)
	sees := func(p caller.Principal) string {
		t.Helper()
		var may []string
		for _, coll := range []string{"email", "domain", "verified", "unverified", "name", "google", "anonymous", "person", "custom", "sub", "since"} {
			uid := p.Ref().Properties["uid"].(string)
			resource, ctx, err := m.Request(firestore.Op{Path: coll + "/" + uid, UID: uid, Token: p.Token, Old: map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			d, err := eng.Evaluate(t.Context(), rules.Request{Subject: p.Ref(), Action: "get", Resource: resource, Context: ctx})
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow {
				may = append(may, coll)
			}
		}
		return strings.Join(may, " ")
	}
	google := map[string]any{"sign_in_provider": "google.com", "identities": map[string]any{}}
	for _, c := range []struct {
		name   string
		claims map[string]any
		custom string
		want   string
	}{
		{"verified", map[string]any{"email": "ana@example.com", "email_verified": true, "name": "Ana Ruiz", "firebase": google}, `{"plan":"pro"}`,
			"email domain verified name google person custom sub since"},
		{"not verified", map[string]any{"email": "ana@example.com", "email_verified": false, "firebase": google}, `{}`,
			"email unverified google person sub since"},
		{"nothing known", map[string]any{"firebase": google}, `{}`, "google person sub since"},
		{"anonymous", map[string]any{"firebase": map[string]any{"sign_in_provider": "anonymous"}}, `{}`, "anonymous sub since"},
	} {
		uid := "fb-" + strings.ReplaceAll(c.name, " ", "-")
		direct := map[string]any{"auth_time": 1700000000, "sub": uid, "user_id": uid}
		for k, v := range c.claims {
			direct[k] = v
		}
		tok := e.signIn(200, e.fb.token(t, uid, "acme-firebase", c.claims))
		if c.custom != "{}" {
			direct["plan"] = "pro"
			e.call("/v1/accounts:setClaims", 200, nil, e.workload(sa4), `{"uid":"`+uid+`","claims":`+c.custom+`}`)
		}
		// The refreshed token says the same, claims included.
		tok = e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}, "", "")
		own := e.flyerbaseCaller(tok.AccessToken)
		b, err := json.Marshal(map[string]any{"sub": uid, "firebase_uid": uid, "anonymous": c.name == "anonymous", "token": direct})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		firebase, err := caller.PrincipalFrom(req) // as authn.FirebaseVerifier hands it on
		if err != nil {
			t.Fatal(err)
		}
		if a, b := own.Ref().Properties["emailVerified"], firebase.Ref().Properties["emailVerified"]; a != b || a != (c.name == "verified") {
			t.Errorf("%s: emailVerified is %v with a Flyerbase token and %v with Firebase's", c.name, a, b)
		}
		if got := sees(own); got != c.want {
			t.Errorf("%s, Flyerbase token: %q, want %q", c.name, got, c.want)
		}
		if got := sees(firebase); got != c.want {
			t.Errorf("%s, Firebase token: %q, want %q", c.name, got, c.want)
		}
	}
}

// How somebody signed in is in the token, stays over refreshes, and is that of
// the newest sign-in. emailVerified is what the provider said.
func TestTokenSaysHowSomebodySignedIn(t *testing.T) {
	e, minter := setupMint(t)
	is := func(name string, tok *auth.Token, provider string, verified bool) {
		t.Helper()
		for range 2 {
			c, _ := payload(t, tok.AccessToken)
			if c.SignInProvider != provider || c.EmailVerified == nil || *c.EmailVerified != verified {
				t.Errorf("%s: %q %v, want %q %v", name, c.SignInProvider, c.EmailVerified, provider, verified)
			}
			if got := e.flyerbaseCaller(tok.AccessToken).Ref().Properties["emailVerified"]; got != verified {
				t.Errorf("%s: rules see emailVerified %v, want %v", name, got, verified)
			}
			if tok.RefreshToken == "" {
				return
			}
			tok = e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}, "", "")
		}
	}
	idp := e.idp.token(t, "ana", "flyerbase-app", map[string]any{"email": "ana@example.com", "email_verified": true, "name": "Ana"})
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	is("anonymous", anon, "anonymous", false)
	ana := e.call("/v1/accounts:link", 200, nil, anon.AccessToken, `{"idToken":"`+idp+`"}`)
	is("linked", ana, e.idp.srv.URL, true)
	is("a provider that says nothing", e.signIn(200, e.idp.token(t, "bo", "flyerbase-app", nil)), e.idp.srv.URL, false)
	minted := e.call(mintPath, 200, nil, minter, `{"uid":"`+ana.UID+`"}`)
	is("minted", minted, "custom", true)
	for i := range e.svc.Upstream.Upstreams {
		if up := &e.svc.Upstream.Upstreams[i]; up.Issuer == e.idp.srv.URL {
			up.SignInProvider = "oidc.acme"
		}
	}
	again := e.signIn(200, idp)
	is("named in the config", again, "oidc.acme", true)

	// An agent passes on what is known of the user it acts for.
	for name, c := range map[string]struct {
		tok  string
		want bool
	}{"ana": {again.AccessToken, true}, "bo": {e.signIn(200, e.idp.token(t, "bo", "flyerbase-app", nil)).AccessToken, false}} {
		p := e.flyerbaseCaller(e.delegate(200, c.tok, sa1, "flyers:read").AccessToken)
		if got := p.User().Properties["emailVerified"]; got != c.want {
			t.Errorf("%s through an agent: emailVerified %v, want %v", name, got, c.want)
		}
	}

	// What is too long for a token is left out.
	long := e.signIn(200, e.idp.token(t, "cy", "flyerbase-app", map[string]any{"email": "cy@example.com", "name": strings.Repeat("n", 257)}))
	if c, _ := payload(t, long.AccessToken); c.Name != "" || c.Email != "cy@example.com" {
		t.Errorf("name %q, email %q", c.Name, c.Email)
	}
}
