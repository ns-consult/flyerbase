package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/erasure"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// fakeIssuer is an OIDC issuer (an IdP realm or a cluster's service
// account issuer) that signs RS256 tokens, like Keycloak and Kubernetes.
type fakeIssuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIssuer{key: k}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.srv.URL, "jwks_uri": f.srv.URL + "/certs"})
	})
	mux.HandleFunc("/certs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &k.PublicKey, KeyID: "rk1", Algorithm: "RS256", Use: "sig"}}})
	})
	return f
}

func (f *fakeIssuer) token(t *testing.T, sub, aud string, extra map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: f.key, KeyID: "rk1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, err := jwt.Signed(s).Claims(jwt.Claims{
		Issuer: f.srv.URL, Subject: sub, Audience: jwt.Audience{aud},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type env struct {
	t       *testing.T
	api     *httptest.Server
	idp     *fakeIssuer
	fb      *fakeIssuer // a Firebase project's securetoken issuer, preserveSubject
	cluster *fakeIssuer
	svc     *auth.Service
	js      jetstream.JetStream
	hook    func(w http.ResponseWriter, req auth.HookRequest)
}

const (
	sa1 = "system:serviceaccount:flyers:extractor"
	sa2 = "system:serviceaccount:flyers:checker"
	sa3 = "system:serviceaccount:flyers:publisher"
	sa4 = "system:serviceaccount:flyers:admin"
)

func setup(t *testing.T) *env {
	t.Helper()
	_, js := testenv.NATS(t)
	e := &env{t: t, idp: newFakeIssuer(t), fb: newFakeIssuer(t), cluster: newFakeIssuer(t), js: js}
	hooks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req auth.HookRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if e.hook != nil {
			e.hook(w, req)
		}
	}))
	t.Cleanup(hooks.Close)
	keys, err := auth.EphemeralKeys("test-1")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &auth.Config{
		Upstreams: []auth.Upstream{
			{Issuer: e.idp.srv.URL, Audience: "flyerbase-app", Kind: auth.KindUser},
			{Issuer: e.idp.srv.URL, Audience: "flyerbase-console", Kind: auth.KindUser}, // a second client of the same issuer
			{Issuer: e.fb.srv.URL, Audience: "acme-firebase", Kind: auth.KindUser, PreserveSubject: true},
			{Issuer: e.cluster.srv.URL, Audience: "flyerbase-auth", Kind: auth.KindWorkload},
		},
		Agents: []auth.Agent{
			{Name: "extractor", Revision: "extractor-r3", Workload: sa1, Scopes: []string{"flyers:read", "events:write", "calendar:read"},
				Triggers: []string{event.ObjectFinalized}},
			{Name: "checker", Revision: "checker-r1", Workload: sa2, Scopes: []string{"events:write", "calendar:read", "mail:send"}},
		},
		Workloads: []auth.Workload{
			{Name: "publisher", Workload: sa3, Roles: []string{"publisher"}},
			{Name: "admin", Workload: sa4, Roles: []string{auth.AdminRole}},
		},
		Clients: []auth.Client{
			{Name: "claude-code", Roles: []string{"contributor"}},
			{Name: "pinned2"},
			{Name: "pinned", Scopes: []string{"desk", "desk:lock"}, Models: []string{"claude-opus-5-5"}},
		},
		MaxHops: 2,
	}
	dir := &auth.Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := dir.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, dir.Stream(), nil) })
	e.svc = &auth.Service{
		Project: "acme", Env: "dev",
		Issuer:   &auth.Issuer{URL: "https://auth.acme-dev.test", Audience: "fb-acme-dev", Keys: keys, TTL: 15 * time.Minute, RefreshTTL: time.Hour},
		Upstream: &auth.Verifier{Upstreams: cfg.Upstreams},
		Dir:      dir,
		Hooks: &auth.Hooks{URLs: map[string]string{
			auth.BeforeUserCreated: hooks.URL + "/created", auth.BeforeUserSignedIn: hooks.URL + "/signedin",
		}, Timeout: 300 * time.Millisecond},
		Config: cfg,
	}
	e.api = httptest.NewServer(e.svc.Handler())
	t.Cleanup(e.api.Close)
	return e
}

// call posts to the Auth API and decodes the answer into a token or fails
// the test if the status differs from want.
func (e *env) call(path string, want int, form url.Values, bearer, jsonBody string) *auth.Token {
	e.t.Helper()
	var body *strings.Reader
	ct := "application/x-www-form-urlencoded"
	if jsonBody != "" {
		body, ct = strings.NewReader(jsonBody), "application/json"
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(http.MethodPost, e.api.URL+path, body)
	req.Header.Set("Content-Type", ct)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	if resp.StatusCode != want {
		e.t.Fatalf("POST %s: status %d, want %d: %s", path, resp.StatusCode, want, raw)
	}
	var tok auth.Token
	_ = json.Unmarshal(raw, &tok)
	return &tok
}

func (e *env) signIn(want int, idpToken string) *auth.Token {
	return e.call("/v1/token", want, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {idpToken}, "subject_token_type": {auth.TokenTypeIDToken},
	}, "", "")
}

func (e *env) delegate(want int, subjectToken, sa, scope string) *auth.Token {
	return e.call("/v1/token", want, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {subjectToken}, "subject_token_type": {auth.TokenTypeJWT},
		"actor_token": {e.cluster.token(e.t, sa, "flyerbase-auth", nil)}, "actor_token_type": {auth.TokenTypeJWT},
		"scope": {scope},
	}, "", "")
}

// payload decodes a token's claims without verifying, as the gateway would
// forward them after verifying.
func payload(t *testing.T, tok string) (auth.Claims, string) {
	t.Helper()
	parts := strings.Split(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c auth.Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c, parts[1]
}

// principal runs the Data API's header parsing on a token, which is the
// contract between the two services.
func principal(t *testing.T, tok string) dataapi.Principal {
	t.Helper()
	_, p64 := payload(t, tok)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(dataapi.PayloadHeader, p64)
	p, err := dataapi.PrincipalFrom(r)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestJWKSVerifiesIssuedTokens(t *testing.T) {
	e := setup(t)
	tok := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")

	resp, err := http.Get(e.api.URL + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatal(err)
	}
	var disc map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&disc)
	_ = resp.Body.Close()
	if disc["issuer"] != "https://auth.acme-dev.test" || disc["jwks_uri"] != "https://auth.acme-dev.test/.well-known/jwks.json" {
		t.Fatalf("discovery: %v", disc)
	}

	resp, err = http.Get(e.api.URL + "/.well-known/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	var set jose.JSONWebKeySet
	_ = json.NewDecoder(resp.Body).Decode(&set)
	_ = resp.Body.Close()
	if len(set.Keys) != 1 || !set.Keys[0].IsPublic() || set.Keys[0].Algorithm != "ES256" {
		t.Fatalf("jwks: %+v", set.Keys)
	}
	parsed, err := jwt.ParseSigned(tok.AccessToken, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	var c jwt.Claims
	if err := parsed.Claims(set.Key(parsed.Headers[0].KeyID)[0].Key, &c); err != nil {
		t.Fatalf("token does not verify against the published JWKS: %v", err)
	}
	if err := c.Validate(jwt.Expected{Issuer: "https://auth.acme-dev.test", AnyAudience: jwt.Audience{"fb-acme-dev"}}); err != nil {
		t.Fatal(err)
	}
	if left := time.Until(c.Expiry.Time()); left > 15*time.Minute || left < 14*time.Minute {
		t.Fatalf("lifetime %v, want 15m", left)
	}
}

func TestAnonymousThenUpgrade(t *testing.T) {
	e := setup(t)
	var created []auth.HookRequest
	e.hook = func(w http.ResponseWriter, req auth.HookRequest) {
		if req.Hook == auth.BeforeUserCreated {
			created = append(created, req)
			_, _ = w.Write([]byte(`{"roles":["member"]}`))
		}
	}
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	if p := principal(t, anon.AccessToken); p.AuthType != event.AuthAnonymous || p.ID != anon.UID {
		t.Fatalf("anonymous principal: %+v", p)
	}
	if len(created) != 0 {
		t.Fatal("hooks must not run for anonymous sign-in")
	}

	idTok := e.idp.token(t, "kc-user-1", "flyerbase-app", map[string]any{"email": "a@example.com"})
	up := e.call("/v1/accounts:link", 200, nil, anon.AccessToken, `{"idToken":"`+idTok+`"}`)
	if up.UID != anon.UID {
		t.Fatalf("upgrade changed uid %s -> %s", anon.UID, up.UID)
	}
	c, _ := payload(t, up.AccessToken)
	if c.Anonymous || len(c.Roles) != 1 || c.Roles[0] != "member" {
		t.Fatalf("upgraded claims: %+v", c)
	}
	if len(created) != 1 || !created[0].Upgrading {
		t.Fatalf("beforeUserCreated on upgrade: %+v", created)
	}
	if p := principal(t, up.AccessToken); p.AuthType != event.AuthUser {
		t.Fatalf("upgraded principal: %+v", p)
	}

	// Signing in with the same IdP account now lands on the same user.
	if again := e.signIn(200, idTok); again.UID != anon.UID {
		t.Fatalf("sign-in after upgrade: uid %s, want %s", again.UID, anon.UID)
	}
	// Another anonymous user cannot claim the same IdP account.
	other := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	e.call("/v1/accounts:link", 409, nil, other.AccessToken, `{"idToken":"`+idTok+`"}`)

	// The log holds the history.
	u, err := e.svc.Dir.Get(context.Background(), anon.UID)
	if err != nil || u.Anonymous || u.UpgradedAt == nil || u.Email != "a@example.com" {
		t.Fatalf("user record %+v, %v", u, err)
	}
	types := streamTypes(t, e)
	for _, want := range []string{event.UserCreated, event.IdentityLinked, event.UserUpdated, event.UserLinked} {
		if types[want] == 0 {
			t.Errorf("no %s event in the identity stream: %v", want, types)
		}
	}
}

func streamTypes(t *testing.T, e *env) map[string]int {
	t.Helper()
	ctx := context.Background()
	st, err := e.svc.Dir.JS.Stream(ctx, e.svc.Dir.Stream())
	if err != nil {
		t.Fatal(err)
	}
	info, _ := st.Info(ctx)
	out := map[string]int{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) { // only the newest of some subjects is kept
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if err := ev.Validate(); err != nil {
			t.Fatalf("identity event fails envelope validation: %v", err)
		}
		out[ev.Type]++
	}
	return out
}

func TestSignInHooks(t *testing.T) {
	e := setup(t)
	e.hook = func(w http.ResponseWriter, req auth.HookRequest) {
		switch {
		case req.Hook == auth.BeforeUserCreated && req.User.Email == "blocked@example.com":
			_, _ = w.Write([]byte(`{"deny":"domain not allowed"}`))
		case req.Hook == auth.BeforeUserSignedIn && req.User.Email == "slow@example.com":
			time.Sleep(time.Second)
		case req.Hook == auth.BeforeUserSignedIn && req.User.Email == "broken@example.com":
			w.WriteHeader(500)
		case req.Hook == auth.BeforeUserSignedIn:
			_, _ = w.Write([]byte(`{"roles":["editor"],"claims":{"tier":"gold"}}`))
		}
	}
	e.signIn(403, e.idp.token(t, "u-blocked", "flyerbase-app", map[string]any{"email": "blocked@example.com"}))
	if _, err := e.svc.Dir.ByProvider(context.Background(), auth.ProviderLink{Issuer: e.idp.srv.URL, Subject: "u-blocked"}); err == nil {
		t.Fatal("a blocked user was created")
	}
	e.signIn(403, e.idp.token(t, "u-slow", "flyerbase-app", map[string]any{"email": "slow@example.com"}))
	e.signIn(403, e.idp.token(t, "u-broken", "flyerbase-app", map[string]any{"email": "broken@example.com"}))

	ok := e.signIn(200, e.idp.token(t, "u-ok", "flyerbase-app", map[string]any{"email": "ok@example.com"}))
	c, _ := payload(t, ok.AccessToken)
	if c.Kind != auth.KindUser || c.Roles[0] != "editor" || c.Custom["tier"] != "gold" {
		t.Fatalf("claims: %+v", c)
	}
	// Second sign-in: same user, not recreated.
	if again := e.signIn(200, e.idp.token(t, "u-ok", "flyerbase-app", nil)); again.UID != ok.UID {
		t.Fatal("second sign-in made a new user")
	}

	// Refresh keeps the user and the stored roles.
	ref := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {ok.RefreshToken}}, "", "")
	if c, _ := payload(t, ref.AccessToken); ref.UID != ok.UID || c.Roles[0] != "editor" {
		t.Fatalf("refresh: %+v", c)
	}
	// A refresh token is not an ID token, and an ID token is not a refresh token.
	if _, err := e.svc.Issuer.Verify(ok.RefreshToken); err == nil {
		t.Fatal("refresh token accepted as an ID token")
	}
	e.call("/v1/token", 401, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {ok.AccessToken}}, "", "")
}

func TestRejectsUntrustedUpstreams(t *testing.T) {
	e := setup(t)
	stranger := newFakeIssuer(t)
	e.signIn(401, stranger.token(t, "x", "flyerbase-app", nil))
	e.signIn(401, e.idp.token(t, "x", "some-other-client", nil))
	// A cluster token is not a user credential, and an IdP token cannot act as an agent.
	e.signIn(401, e.cluster.token(t, sa1, "flyerbase-auth", nil))
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	e.call("/v1/token", 401, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {user.AccessToken}, "subject_token_type": {auth.TokenTypeJWT},
		"actor_token": {e.idp.token(t, sa1, "flyerbase-auth", nil)},
	}, "", "")
}

// One issuer's clients share its users: the same person signs in as the
// same Flyerbase user through either.
func TestTwoClientsOfOneIssuer(t *testing.T) {
	e := setup(t)
	app := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	console := e.signIn(200, e.idp.token(t, "u1", "flyerbase-console", nil))
	if a, c := principal(t, app.AccessToken), principal(t, console.AccessToken); a.ID == "" || a.ID != c.ID {
		t.Fatalf("app user %q, console user %q", a.ID, c.ID)
	}
}

func TestWorkloadAndAgentOwnTokens(t *testing.T) {
	e := setup(t)
	exchange := func(want int, sa string) *auth.Token {
		return e.call("/v1/token", want, url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
			"subject_token": {e.cluster.token(t, sa, "flyerbase-auth", nil)},
		}, "", "")
	}
	pub := exchange(200, sa3)
	if p := principal(t, pub.AccessToken); p.AuthType != event.AuthWorkload || p.ID != "publisher" || p.Roles[0] != "publisher" {
		t.Fatalf("workload principal: %+v", p)
	}
	ext := exchange(200, sa1)
	if p := principal(t, ext.AccessToken); p.AuthType != event.AuthAgent || p.ID != "extractor" || p.OnBehalfOf != "" || p.AgentRev != "extractor-r3" {
		t.Fatalf("agent principal: %+v", p)
	}
	exchange(403, "system:serviceaccount:flyers:unknown")

	// An agent's own token acts for no one, so it cannot be delegated from.
	e.delegate(403, ext.AccessToken, sa2, "")
}

func TestDelegationOnlyNarrows(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))

	// User -> extractor: the extractor's whole grant by default.
	a := e.delegate(200, user.AccessToken, sa1, "")
	ac, _ := payload(t, a.AccessToken)
	if ac.Scope != "flyers:read events:write calendar:read" || ac.OnBehalfOf != user.UID || ac.Hops != 1 || ac.Actor != nil {
		t.Fatalf("first hop: %+v", ac)
	}
	if p := principal(t, a.AccessToken); p.AuthType != event.AuthAgent || p.ID != "extractor" || p.OnBehalfOf != user.UID || p.AgentRev != "extractor-r3" {
		t.Fatalf("first hop principal: %+v", p)
	}

	// Asking for more than the agent's grant fails rather than being trimmed.
	e.delegate(403, user.AccessToken, sa1, "flyers:read mail:send")

	// Extractor -> checker: checker's grant includes mail:send, but the chain
	// never had it, so the result is the intersection.
	b := e.delegate(200, a.AccessToken, sa2, "")
	bc, _ := payload(t, b.AccessToken)
	if bc.Scope != "events:write calendar:read" || bc.OnBehalfOf != user.UID || bc.Hops != 2 ||
		bc.Actor == nil || bc.Actor.Sub != "extractor" || bc.AgentRevision != "checker-r1" {
		t.Fatalf("second hop: %+v", bc)
	}
	e.delegate(403, a.AccessToken, sa2, "mail:send")
	if !bc.Expiry.Time().After(time.Now()) || bc.Expiry.Time().After(ac.Expiry.Time()) {
		t.Fatal("a delegated token outlives its parent")
	}

	// Narrowing explicitly, then trying to widen back.
	narrow := e.delegate(200, a.AccessToken, sa2, "calendar:read")
	e.delegate(403, narrow.AccessToken, sa1, "events:write")

	// The hop limit (2 in this config) holds.
	e.delegate(403, b.AccessToken, sa1, "")
}

func TestDelegatedTokenNeverOutlivesParent(t *testing.T) {
	e := setup(t)
	// Mint a chain that expires in 1 minute by moving the issuer's clock.
	e.svc.Issuer.Now = func() time.Time { return time.Now().Add(-14 * time.Minute) }
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	old := e.delegate(200, user.AccessToken, sa1, "")
	e.svc.Issuer.Now = nil
	child := e.delegate(200, old.AccessToken, sa2, "")
	oc, _ := payload(t, old.AccessToken)
	cc, _ := payload(t, child.AccessToken)
	if cc.Expiry.Time().After(oc.Expiry.Time()) {
		t.Fatalf("child exp %v after parent exp %v", cc.Expiry.Time(), oc.Expiry.Time())
	}
}

// The Data API's verifier (internal/authn) accepts Auth API tokens against
// the JWKS the Auth API serves, and rejects refresh tokens.
func TestDataAPIVerifierAcceptsTokens(t *testing.T) {
	e := setup(t)
	v := &authn.Verifier{Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.api.URL + "/.well-known/jwks.json"}
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	agent := e.delegate(200, user.AccessToken, sa1, "events:write")
	for _, tok := range []string{user.AccessToken, agent.AccessToken} {
		if _, err := v.Verify(context.Background(), tok); err != nil {
			t.Fatalf("authn rejects an Auth API token: %v", err)
		}
	}
	if _, err := v.Verify(context.Background(), user.RefreshToken); err == nil {
		t.Fatal("authn accepted a refresh token")
	}
}

// DELETE /v1/users/me records the caller's own erasure request; workloads,
// agents acting for the user and callers without a token are refused.
func TestDeleteMe(t *testing.T) {
	e := setup(t)
	del := func(want int, bearer string) map[string]string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodDelete, e.api.URL+"/v1/users/me", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode != want {
			t.Fatalf("DELETE /v1/users/me: status %d, want %d: %v", resp.StatusCode, want, out)
		}
		return out
	}
	user := e.signIn(200, e.idp.token(t, "u-del", "flyerbase-app", nil))
	del(404, user.AccessToken) // off until EraseSelf is set

	l := erasure.Ledger{JS: e.js, Project: "acme", Env: "dev"}
	if err := l.Create(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.svc.EraseSelf = l.RequestSelf
	del(401, "")
	del(403, e.delegate(200, user.AccessToken, sa1, "").AccessToken)
	pub := e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
		"subject_token": {e.cluster.token(t, sa3, "flyerbase-auth", nil)},
	}, "", "")
	del(403, pub.AccessToken)

	// A sign-in more than RecentSignIn ago is refused, even through a new
	// ID token from the refresh token: sign in again.
	var skew atomic.Int64
	e.svc.Issuer.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	user = e.signIn(200, e.idp.token(t, "u-del", "flyerbase-app", nil))
	skew.Store(int64(10 * time.Minute))
	if out := del(401, user.AccessToken); out["error"] != "login_required" {
		t.Fatalf("stale sign-in: %v", out)
	}
	refreshed := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {user.RefreshToken}}, "", "")
	del(401, refreshed.AccessToken)
	user = e.signIn(200, e.idp.token(t, "u-del", "flyerbase-app", nil))
	refreshed = e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {user.RefreshToken}}, "", "")

	// A disabled user can't, even with a fresh token.
	other := e.signIn(200, e.idp.token(t, "u-del-2", "flyerbase-app", nil))
	if _, err := e.svc.Dir.SetDisabled(context.Background(), other.UID, true, event.Origin{AuthType: event.AuthOperator, AuthID: "test"}); err != nil {
		t.Fatal(err)
	}
	del(403, other.AccessToken)

	id := del(202, refreshed.AccessToken)["request"]
	st, err := l.State(context.Background(), id)
	if err != nil || st.Type != event.ErasureRequested {
		t.Fatalf("request %q: %+v %v", id, st, err)
	}
	var req erasure.Requested
	if err := json.Unmarshal(st.Data, &req); err != nil || req.Scope.User != user.UID || req.RequestedBy != "user:"+user.UID {
		t.Fatalf("requested %+v %v", req, err)
	}
}

func TestNoAnonymous(t *testing.T) {
	e := setup(t)
	e.svc.Config.NoAnonymous = true
	if tok := e.call("/v1/accounts:signInAnonymously", http.StatusNotFound, nil, "", ""); tok.AccessToken != "" || tok.RefreshToken != "" {
		t.Errorf("got %+v", tok)
	}
}
