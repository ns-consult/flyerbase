package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const mintPath = "/v1/accounts:mintToken"

// workload is the token of the workload with this service account.
func (e *env) workload(sa string) string {
	return e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
		"subject_token": {e.cluster.token(e.t, sa, "flyerbase-auth", nil)},
	}, "", "").AccessToken
}

func setupMint(t *testing.T) (e *env, minter string) {
	e = setup(t)
	const sa = "system:serviceaccount:flyers:exporter"
	e.svc.Config.Workloads = append(e.svc.Config.Workloads, auth.Workload{Name: "exporter", Workload: sa, Roles: []string{auth.MinterRole}})
	return e, e.workload(sa)
}

func TestMintToken(t *testing.T) {
	e, minter := setupMint(t)
	admin := e.workload(sa4)
	user := e.signIn(200, e.idp.token(t, "google-1", "flyerbase-app", nil))
	e.call("/v1/accounts:setClaims", 200, nil, admin, `{"uid":"`+user.UID+`","roles":["approver"],"claims":{"team":"events","reason":"own"}}`)

	ask := `{"uid":"` + user.UID + `","claims":{"reason":"export","runId":"r1"},"expiresIn":60}`
	agent := e.delegate(200, user.AccessToken, sa1, "flyers:read").AccessToken
	for who, tok := range map[string]string{"a user": user.AccessToken, "an agent": agent, "a workload without the role": e.workload(sa3)} {
		t.Log(who)
		e.call(mintPath, 403, nil, tok, ask)
	}
	e.call(mintPath, 401, nil, "", ask)
	e.call(mintPath, 200, nil, admin, ask)

	m := e.call(mintPath, 200, nil, minter, ask)
	if m.UID != user.UID || m.RefreshToken != "" || m.ExpiresIn < 58 || m.ExpiresIn > 61 {
		t.Fatalf("minted %+v", m)
	}
	c, _ := payload(t, m.AccessToken)
	want := map[string]any{"team": "events", "reason": "export", "runId": "r1", "firebase": map[string]any{"sign_in_provider": "custom"}}
	if c.Subject != user.UID || c.Kind != auth.KindUser || c.MintedBy != "exporter" || !reflect.DeepEqual(c.Roles, []string{"approver"}) || !reflect.DeepEqual(c.Custom, want) {
		t.Fatalf("claims %+v, want custom %v", c, want)
	}
	if d := e.call(mintPath, 200, nil, minter, `{"uid":"`+user.UID+`"}`); d.ExpiresIn < 895 || d.ExpiresIn > 900 {
		t.Fatalf("lives %d s by default, want 15 minutes", d.ExpiresIn)
	}

	// The user's own next token has nothing of it.
	ref := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {user.RefreshToken}}, "", "")
	if c, _ := payload(t, ref.AccessToken); c.MintedBy != "" || !reflect.DeepEqual(c.Custom, map[string]any{"team": "events", "reason": "own"}) {
		t.Fatalf("the user's own token has %+v", c)
	}
}

func TestMintRefuses(t *testing.T) {
	e, minter := setupMint(t)
	uid := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "").UID
	for body, want := range map[string]int{
		`{"uid":""}`:                  400,
		`{}`:                          400,
		`{"uid":"nobody"}`:            404,
		`{"uid":"a/b","create":true}`: 400,
		`{"uid":"` + strings.Repeat("u", 129) + `","create":true}`:                 400,
		`{"uid":"` + uid + `","claims":{"firebase":{}}}`:                           400,
		`{"uid":"` + uid + `","claims":{"ok":1,"sub":"root"}}`:                     400,
		`{"uid":"` + uid + `","claims":{"x":"` + strings.Repeat("x", 1000) + `"}}`: 400,
		`{"uid":"` + uid + `","claims":["x"]}`:                                     400,
		`{"uid":"` + uid + `","expiresIn":-1}`:                                     400,
		`{"uid":"` + uid + `","expiresIn":901}`:                                    400,
		`{"uid":"` + uid + `","expiresIn":900}`:                                    200,
		`{"uid":"` + uid + `","expiresin":"60"}`:                                   400,
		`{"uid":"` + uid + `","ttl":60}`:                                           400,
	} {
		t.Log(body)
		e.call(mintPath, want, nil, minter, body)
	}
}

func TestMintForANewUser(t *testing.T) {
	e, minter := setupMint(t)
	const ask = `{"uid":"legacy-7","create":true}`
	for range 2 {
		if m := e.call(mintPath, 200, nil, minter, ask); m.UID != "legacy-7" {
			t.Fatalf("minted for %q", m.UID)
		}
	}
	if u, err := e.svc.Dir.Get(t.Context(), "legacy-7"); err != nil || u.Anonymous {
		t.Fatalf("%+v, %v", u, err)
	}
	admin := e.workload(sa4)
	e.call("/v1/accounts:setDisabled", 200, nil, admin, `{"uid":"legacy-7","disabled":true}`)
	e.call(mintPath, 403, nil, minter, ask)
	if _, err := e.svc.Dir.EraseUser(t.Context(), "legacy-7", event.Origin{AuthType: event.AuthSystem, AuthID: "erasure", Sensitivity: event.Confidential}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	e.call(mintPath, 404, nil, minter, ask) // their uid isn't given out again
}

// A short-lived token with its own claims must not lead to another one.
func TestMintedTokenIsNotTraded(t *testing.T) {
	e, minter := setupMint(t)
	e.svc.EraseSelf = func(_ context.Context, _ string) (string, error) { return "erased", nil }
	google := e.idp.token(t, "google-1", "flyerbase-app", nil)
	user := e.signIn(200, google)
	tok := e.call(mintPath, 200, nil, minter, `{"uid":"`+user.UID+`"}`).AccessToken

	client := func(want int, subject string) {
		e.call("/v1/token", want, url.Values{"grant_type": {auth.GrantTokenExchange}, "requested_token_type": {auth.TokenTypeClientAgent},
			"subject_token": {subject}, "subject_token_type": {auth.TokenTypeJWT}, "client_id": {"claude-code"}, "model": {"claude-opus-5-6"}}, "", "")
	}
	send := func(want int, method, path, bearer string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.api.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s %s: %d, want %d", method, path, resp.StatusCode, want)
		}
	}
	e.delegate(403, tok, sa1, "flyers:read")
	client(403, tok)
	e.call("/v1/accounts:link", 403, nil, tok, `{"idToken":"`+google+`"}`)
	e.call("/v1/accounts:signOut", 403, nil, tok, `{}`)
	send(403, "GET", "/v1/users/me/agents", tok)
	send(403, "DELETE", "/v1/users/me/agents/x", tok)
	send(403, "DELETE", "/v1/users/me", tok)

	// The person themselves may do all of it.
	e.delegate(200, user.AccessToken, sa1, "flyers:read")
	client(200, user.AccessToken)
	e.call("/v1/accounts:link", 200, nil, user.AccessToken, `{"idToken":"`+google+`"}`)
	send(200, "GET", "/v1/users/me/agents", user.AccessToken)
	send(202, "DELETE", "/v1/users/me", user.AccessToken)
	e.call("/v1/accounts:signOut", 200, nil, user.AccessToken, `{}`)
}

// Rules written for Firebase's custom tokens decide the same for a minted
// one, and a user who is disabled loses it at once.
func TestRulesKnowAMintedToken(t *testing.T) {
	e, minter := setupMint(t)
	res, err := firestore.Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /exports/{id} {
      allow get: if request.auth.uid == id && request.auth.token.firebase.sign_in_provider == 'custom' && request.auth.token.reason == 'export';
    }
  }
}`, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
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
	eng := rules.New(rs)
	live := liveauth.Start(t.Context(), e.js, "acme", "dev", 10*time.Second)
	in := caller.Authenticator{Live: live, Verifier: &authn.Verifier{
		Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.api.URL + "/.well-known/jwks.json"}}
	who := func(tok string) (caller.Principal, error) {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		return in.Principal(r)
	}
	user := e.signIn(200, e.idp.token(t, "google-1", "flyerbase-app", nil))
	mint := func(claims string) string {
		return e.call(mintPath, 200, nil, minter, `{"uid":"`+user.UID+`","claims":`+claims+`}`).AccessToken
	}
	export := mint(`{"reason":"export"}`)
	for _, c := range []struct {
		name, tok, doc string
		want           bool
	}{
		{"minted with the claim", export, user.UID, true},
		{"minted, somebody else's", export, "other", false},
		{"minted with another claim", mint(`{"reason":"import"}`), user.UID, false},
		{"minted without claims", mint(`{}`), user.UID, false},
		{"the user's own", user.AccessToken, user.UID, false},
	} {
		p, err := who(c.tok)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		resource, ctx, err := m.Request(firestore.Op{Path: "exports/" + c.doc, UID: p.ID, Token: p.Token, Old: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: p.Ref(), Action: "get", Resource: resource, Context: ctx})
		if err != nil || d.Allow != c.want {
			b, _ := json.Marshal(d)
			t.Errorf("%s: %s, %v; want %v", c.name, b, err, c.want)
		}
	}

	e.call("/v1/accounts:setDisabled", 200, nil, e.workload(sa4), `{"uid":"`+user.UID+`","disabled":true}`)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := who(export); err != nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("a disabled user's minted token is still taken")
		}
	}
}

// A server that people trust with their agents' keys gets a token of a person's
// own agent, which does less than the person's.
func TestMintForAClient(t *testing.T) {
	e, minter := setupMint(t)
	user := e.signIn(200, e.idp.token(t, "google-1", "flyerbase-app", nil))
	m := e.call(mintPath, 200, nil, minter, `{"uid":"`+user.UID+`","client":"claude-code","model":"claude-opus-5-6","expiresIn":60}`)
	c, _ := payload(t, m.AccessToken)
	if c.Subject != "client:claude-code:"+user.UID || c.Kind != auth.KindAgent || c.OnBehalfOf != user.UID || c.Scope != "desk" || c.Hops != 1 ||
		c.AgentRevision != "claude-opus-5-6" || c.MintedBy != "exporter" || m.RefreshToken != "" || m.ExpiresIn > 61 {
		t.Fatalf("minted %+v, %+v", m, c)
	}
	second := e.call(mintPath, 200, nil, minter, `{"uid":"`+user.UID+`","client":"claude-code-2"}`)
	if c, _ := payload(t, second.AccessToken); c.Subject != "client:claude-code-2:"+user.UID || c.Scope != "desk" || c.AgentRevision != auth.UndeclaredModel {
		t.Fatalf("the second of a kind: %+v", c)
	}
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "").UID
	for body, want := range map[string]int{
		`{"uid":"` + user.UID + `","client":"nobodys-2"}`:                    403,
		`{"uid":"` + user.UID + `","client":"nobodys"}`:                      403,
		`{"uid":"` + user.UID + `","client":"Claude Code"}`:                  400,
		`{"uid":"` + user.UID + `","model":"x"}`:                             400,
		`{"uid":"` + user.UID + `","client":"claude-code","claims":{"a":1}}`: 400,
		`{"uid":"` + anon + `","client":"claude-code"}`:                      403,
	} {
		e.call(mintPath, want, nil, minter, body)
	}
	e.call(mintPath, 403, nil, user.AccessToken, `{"uid":"`+user.UID+`","client":"claude-code"}`)
	// It can't be traded, nor mint.
	e.delegate(403, m.AccessToken, sa1, "flyers:read")
	e.call(mintPath, 403, nil, m.AccessToken, `{"uid":"`+user.UID+`"}`)
}
