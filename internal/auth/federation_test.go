package auth_test

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// signIns are the sign-ins of a user that the identity stream has, as JSON.
func (e *env) signIns(uid string) []auth.SignedIn {
	e.t.Helper()
	st, err := e.js.Stream(e.t.Context(), e.svc.Dir.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	info, err := st.Info(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	var out []auth.SignedIn
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(e.t.Context(), seq)
		if err != nil {
			continue
		}
		var ev event.Event
		var in auth.SignedIn
		if json.Unmarshal(m.Data, &ev) == nil && ev.Type == event.UserSignedIn && ev.Subject == "users/"+uid {
			if err := json.Unmarshal(ev.Data, &in); err != nil {
				e.t.Fatal(err)
			}
			out = append(out, in)
		}
	}
	return out
}

// inStream reports whether the identity stream has s anywhere.
func (e *env) inStream(s string) bool {
	e.t.Helper()
	st, err := e.js.Stream(e.t.Context(), e.svc.Dir.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := st.OrderedConsumer(e.t.Context(), jetstream.OrderedConsumerConfig{})
	if err != nil {
		e.t.Fatal(err)
	}
	b, err := c.FetchNoWait(1000)
	if err != nil {
		e.t.Fatal(err)
	}
	found, n := false, 0
	for m := range b.Messages() {
		n++
		found = found || strings.Contains(string(m.Data()), s)
	}
	if n == 0 {
		e.t.Fatal("read nothing")
	}
	return found
}

func attributes(m map[string]json.RawMessage) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// federated has a realm that brokers two companies' providers.
func federated(t *testing.T) *env {
	e := setup(t)
	e.svc.Upstream.Upstreams[0].Federation = &auth.Federation{
		ProviderClaim: "identity_provider", SubjectClaim: "identity_provider_identity",
		Providers: map[string]auth.FederatedProvider{
			"acme":     {Name: "saml.acme", Attributes: map[string]string{"department": "acme_department", "groups": "acme_groups", "level": "acme_level"}},
			"oidc.bee": {},
		},
	}
	return e
}

// Hooks, tokens and the log name the provider behind a realm. Only what the config
// chose of its attributes goes on, and nothing of that into the log.
func TestSignInThroughABrokeredProvider(t *testing.T) {
	e := federated(t)
	var hooks []auth.HookRequest
	e.hook = func(_ http.ResponseWriter, r auth.HookRequest) { hooks = append(hooks, r) }
	claims := map[string]any{
		"identity_provider": "acme", "identity_provider_identity": "ann@acme.example", "email": "ann@acme.example",
		"acme_department": "Fire works", "acme_groups": []string{"a", "b"}, "acme_level": int64(9007199254740993), "acme_salary": "sal-4711",
	}
	tok := e.signIn(200, e.idp.token(t, "kc-ann", "flyerbase-app", claims))
	const attrs = `{"department":"Fire works","groups":["a","b"],"level":9007199254740993}`
	if len(hooks) != 2 || hooks[0].Hook != auth.BeforeUserCreated || hooks[1].Hook != auth.BeforeUserSignedIn {
		t.Fatalf("hooks %+v", hooks)
	}
	for _, h := range hooks {
		if h.SignIn == nil || h.SignIn.Provider != "saml.acme" || h.SignIn.Subject != "ann@acme.example" || attributes(h.SignIn.Attributes) != attrs {
			t.Errorf("%s got %+v", h.Hook, h.SignIn)
		}
		if h.Provider.Subject != "kc-ann" {
			t.Errorf("%s: the realm's account is now %+v", h.Hook, h.Provider)
		}
	}
	check := func(tok *auth.Token) {
		t.Helper()
		c, _ := payload(t, tok.AccessToken)
		if c.SignInProvider != "saml.acme" || c.SignInSubject != "ann@acme.example" || attributes(c.SignInAttributes) != attrs || c.SignInAttributesLeftOut {
			t.Errorf("the token has %s, %s, %s", c.SignInProvider, c.SignInSubject, attributes(c.SignInAttributes))
		}
	}
	check(tok)
	check(e.refresh(200, tok.RefreshToken, ""))
	if got := e.signIns(tok.UID); len(got) != 1 || got[0].Provider != "saml.acme" || got[0].Subject != "ann@acme.example" || time.Since(got[0].At) > time.Minute {
		t.Errorf("the log has %+v", got)
	}
	for _, s := range []string{"Fire works", "sal-4711"} {
		if e.inStream(s) {
			t.Errorf("%q is in the log", s)
		}
	}
	if _, raw := payload(t, tok.AccessToken); strings.Contains(raw, "4711") {
		t.Error("an attribute that wasn't chosen is in the token")
	}

	// The next sign-in counts, also for what is gone.
	delete(claims, "acme_department")
	claims["acme_groups"] = nil
	c, _ := payload(t, e.signIn(200, e.idp.token(t, "kc-ann", "flyerbase-app", claims)).AccessToken)
	if got := attributes(c.SignInAttributes); got != `{"level":9007199254740993}` {
		t.Errorf("afterwards the token has %s", got)
	}

	// A provider without attributes in the config, and one that isn't there.
	for _, p := range []string{"oidc.bee", "stranger"} {
		claims["identity_provider"] = p
		c, _ := payload(t, e.signIn(200, e.idp.token(t, "kc-"+p, "flyerbase-app", claims)).AccessToken)
		if c.SignInProvider != p || c.SignInAttributes != nil {
			t.Errorf("%s: the token has %s, %s", p, c.SignInProvider, attributes(c.SignInAttributes))
		}
	}
	// Somebody of the realm itself.
	delete(claims, "identity_provider")
	c, _ = payload(t, e.signIn(200, e.idp.token(t, "kc-own", "flyerbase-app", claims)).AccessToken)
	if c.SignInProvider != e.idp.srv.URL || c.SignInSubject != "kc-own" || c.SignInAttributes != nil {
		t.Errorf("without a provider the token has %s, %s, %s", c.SignInProvider, c.SignInSubject, attributes(c.SignInAttributes))
	}
}

// An app that knows which company somebody belongs to can turn away who comes
// through another one's provider.
func TestHookRefusesAnotherProvider(t *testing.T) {
	e := federated(t)
	e.hook = func(w http.ResponseWriter, r auth.HookRequest) {
		if strings.HasSuffix(r.User.Email, "@acme.example") && r.SignIn.Provider != "saml.acme" {
			_, _ = w.Write([]byte(`{"deny":"use your company's sign-in"}`))
		}
	}
	in := func(want int, sub string, claims map[string]any) {
		t.Helper()
		claims["email"], claims["email_verified"] = "ann@acme.example", true
		e.signIn(want, e.idp.token(t, sub, "flyerbase-app", claims))
	}
	in(200, "kc-1", map[string]any{"identity_provider": "acme"})
	in(403, "kc-2", map[string]any{"identity_provider": "oidc.bee"})
	in(403, "kc-3", map[string]any{})
	// The same person at the realm, through the other provider this time.
	in(403, "kc-1", map[string]any{"identity_provider": "oidc.bee"})
	in(200, "kc-1", map[string]any{"identity_provider": "acme"})
}

// More than fits into a token goes to the hooks only, and the token says so.
func TestLongAttributesStayOutOfTheToken(t *testing.T) {
	e := federated(t)
	var got string
	e.hook = func(_ http.ResponseWriter, r auth.HookRequest) { got = attributes(r.SignIn.Attributes) }
	groups := strings.Repeat("g", 2048)
	tok := e.signIn(200, e.idp.token(t, "kc-ann", "flyerbase-app", map[string]any{"identity_provider": "acme", "acme_groups": groups}))
	if !strings.Contains(got, groups) {
		t.Errorf("the hook got %d bytes", len(got))
	}
	for _, tok := range []*auth.Token{tok, e.refresh(200, tok.RefreshToken, "")} {
		if c, _ := payload(t, tok.AccessToken); c.SignInAttributes != nil || !c.SignInAttributesLeftOut {
			t.Errorf("the token has %d attributes, left out: %v", len(c.SignInAttributes), c.SignInAttributesLeftOut)
		}
	}
}

// A Firebase token that is exchanged brings what Firebase said of the sign-in, and an
// imported rule reads it in the same place as before.
func TestSignInAttributesOfAFirebaseToken(t *testing.T) {
	e := setup(t)
	e.svc.Upstream.Upstreams[2].Federation = &auth.Federation{Providers: map[string]auth.FederatedProvider{
		"saml.acme": {Attributes: map[string]string{"department": "department"}}}}
	tok := e.signIn(200, e.fb.token(t, "fb-ann", "acme-firebase", map[string]any{"email": "ann@acme.example", "firebase": map[string]any{
		"sign_in_provider": "saml.acme", "identities": map[string]any{"saml.acme": []string{"ann-7"}, "email": []string{"ann@acme.example"}},
		"sign_in_attributes": map[string]any{"department": "Fireworks", "salary": "9"},
	}}))
	c, _ := payload(t, tok.AccessToken)
	if c.SignInProvider != "saml.acme" || c.SignInSubject != "ann-7" || attributes(c.SignInAttributes) != `{"department":"Fireworks"}` {
		t.Errorf("the token has %s, %s, %s", c.SignInProvider, c.SignInSubject, attributes(c.SignInAttributes))
	}
	eng, m := importedRules(t, `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /plans/{id} { allow get: if request.auth.token.firebase.sign_in_attributes.department == id; }
  }
}`)
	p := e.flyerbaseCaller(tok.AccessToken)
	for id, want := range map[string]bool{"Fireworks": true, "Other": false} {
		resource, ctx, err := m.Request(firestore.Op{Path: "plans/" + id, UID: tok.UID, Token: p.Token, Old: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: p.Ref(), Action: "get", Resource: resource, Context: ctx})
		if err != nil || d.Allow != want {
			t.Errorf("%s: %v %v", id, d.Allow, err)
		}
	}
	// A password isn't another provider's.
	tok = e.signIn(200, e.fb.token(t, "fb-bo", "acme-firebase", map[string]any{"firebase": map[string]any{
		"sign_in_provider": "password", "identities": map[string]any{"email": []string{"bo@example.com"}}}}))
	if c, _ := payload(t, tok.AccessToken); c.SignInProvider != "password" || c.SignInSubject != "" {
		t.Errorf("the token has %s, %q", c.SignInProvider, c.SignInSubject)
	}
}

// The log keeps a user's newest sign-ins, and erasure takes them.
func TestSignInsAreKeptAndErased(t *testing.T) {
	e := federated(t)
	claims := map[string]any{"identity_provider": "acme", "identity_provider_identity": "ann@acme.example"}
	var uid string
	for range 23 {
		uid = e.signIn(200, e.idp.token(t, "kc-ann", "flyerbase-app", claims)).UID
	}
	other := e.signIn(200, e.idp.token(t, "kc-bo", "flyerbase-app", claims)).UID
	if n := len(e.signIns(uid)); n != 20 {
		t.Errorf("%d sign-ins are kept", n)
	}
	if _, err := e.svc.Dir.EraseUser(t.Context(), uid, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if n, m := len(e.signIns(uid)), len(e.signIns(other)); n != 0 || m != 1 {
		t.Errorf("after the erasure %d of theirs and %d of somebody else", n, m)
	}
}

func TestFederationConfig(t *testing.T) {
	for cfg, ok := range map[string]bool{
		`{"issuer":"https://kc/realms/a","kind":"user","federation":{"providerClaim":"idp","providers":{"a":{"attributes":{"x":"y"}}}}}`:         true,
		`{"issuer":"https://securetoken.google.com/acme","kind":"user","federation":{"providers":{"saml.a":{"attributes":{"x":"y"}}}}}`:          true,
		`{"issuer":"https://securetoken.google.com/acme","kind":"user","federation":{"providerClaim":"idp"}}`:                                    false,
		`{"issuer":"https://securetoken.google.com/acme","kind":"user","federation":{"subjectClaim":"idp"}}`:                                     false,
		`{"issuer":"https://kc/realms/a","kind":"user","federation":{"providers":{"a":{}}}}`:                                                     false,
		`{"issuer":"https://kc/realms/a","kind":"workload","federation":{"providerClaim":"idp"}}`:                                                false,
		`{"issuer":"https://kc/realms/a","kind":"user","federation":{"providerClaim":"idp","providers":{"a":{"name":"password"}}}}`:              false,
		`{"issuer":"https://kc/realms/a","kind":"user","federation":{"providerClaim":"idp","providers":{"a":{"name":"x"},"x":{}}}}`:              false,
		`{"issuer":"https://kc/realms/a","kind":"user","federation":{"providerClaim":"idp","providers":{"a":{"attributes":{"department":""}}}}}`: false,
	} {
		f := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(f, []byte(`{"upstreams":[`+cfg+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.LoadConfig(f); (err == nil) != ok {
			t.Errorf("%s: %v", cfg, err)
		}
	}
}

var (
	formTag  = regexp.MustCompile(`(?s)<form[^>]*action="([^"]*)"`)
	inputTag = regexp.MustCompile(`(?s)<input[^>]*>`)
	nameAttr = regexp.MustCompile(`name="([^"]*)"`)
	valAttr  = regexp.MustCompile(`value="([^"]*)"`)
)

// browse goes through a sign-in as a browser does: it follows redirects, sends the
// forms that send themselves, and fills in the name and password. It returns the
// code that the app gets at redirect.
func browse(t *testing.T, start, redirect, name, password string) string {
	t.Helper()
	code, end := tryBrowse(t, start, redirect, name, password)
	if code == "" {
		t.Fatal(end)
	}
	return code
}

// tryBrowse is browse for a sign-in that may fail. It returns no code then, and where
// it ended.
func tryBrowse(t *testing.T, start, redirect, name, password string) (string, string) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	code := ""
	client := &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(r.URL.String(), redirect) {
			code = r.URL.Query().Get("code")
			return http.ErrUseLastResponse
		}
		return nil
	}}
	res, err := client.Get(start)
	for range 8 {
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if code != "" {
			return code, ""
		}
		page := string(b)
		form := formTag.FindStringSubmatch(page)
		if form == nil {
			return "", fmt.Sprintf("%s %s: no form in %s", res.Status, res.Request.URL, page)
		}
		fields := url.Values{}
		for _, in := range inputTag.FindAllString(page, -1) {
			if n := nameAttr.FindStringSubmatch(in); n != nil {
				v := ""
				if m := valAttr.FindStringSubmatch(in); m != nil {
					v = html.UnescapeString(m[1])
				}
				fields.Set(n[1], v)
			}
		}
		if fields.Has("password") {
			fields.Set("username", name)
			fields.Set("password", password)
		}
		res, err = client.PostForm(html.UnescapeString(form[1]), fields)
	}
	return "", "the sign-in doesn't end"
}

// protocolMapper is a mapper of a client, for its representation.
func protocolMapper(protocol, kind, name string, config map[string]string) map[string]any {
	return map[string]any{"name": name, "protocol": protocol, "protocolMapper": kind, "config": config}
}

// newCompany is a realm of the same Keycloak that plays the customer's provider for k: a
// SAML and an OIDC one, with ann in it.
func newCompany(t *testing.T, k *keycloak, saml, oidc string) *keycloak {
	t.Helper()
	company := &keycloak{t: t, base: k.base, realm: "co-" + strings.ToLower(event.NewID())}
	broker := func(alias string) string { return k.issuer() + "/broker/" + alias + "/endpoint" }
	company.call("POST", "", map[string]any{
		"realm": company.realm, "enabled": true,
		"components": map[string]any{"org.keycloak.userprofile.UserProfileProvider": []any{map[string]any{"providerId": "declarative-user-profile",
			"config": map[string]any{"kc.user.profile.config": []string{`{"attributes":[{"name":"username"},{"name":"email"},{"name":"firstName"},{"name":"lastName"}],"unmanagedAttributePolicy":"ENABLED"}`}}}}},
		"users": []any{map[string]any{"username": "ann", "email": "ann@acme.example", "emailVerified": true, "firstName": "Ann", "lastName": "Lee", "enabled": true,
			"attributes":  map[string]any{"department": []string{"Fireworks"}, "salary": []string{"sal-4711"}},
			"credentials": []any{map[string]any{"type": "password", "value": "for-the-company"}}}},
		"clients": []any{
			map[string]any{"clientId": k.issuer(), "protocol": "saml", "enabled": true, "redirectUris": []string{broker(saml)},
				"attributes": map[string]string{"saml.client.signature": "false", "saml.server.signature": "true", "saml.assertion.signature": "true",
					"saml.authnstatement": "true", "saml_name_id_format": "username", "saml_force_name_id_format": "true"},
				"protocolMappers": []any{
					protocolMapper("saml", "saml-user-property-mapper", "email", map[string]string{"user.attribute": "email", "attribute.name": "email", "attribute.nameformat": "Basic"}),
					protocolMapper("saml", "saml-user-property-mapper", "first", map[string]string{"user.attribute": "firstName", "attribute.name": "first", "attribute.nameformat": "Basic"}),
					protocolMapper("saml", "saml-user-property-mapper", "last", map[string]string{"user.attribute": "lastName", "attribute.name": "last", "attribute.nameformat": "Basic"}),
					protocolMapper("saml", "saml-user-attribute-mapper", "department", map[string]string{"user.attribute": "department", "attribute.name": "department", "attribute.nameformat": "Basic"}),
					protocolMapper("saml", "saml-user-attribute-mapper", "salary", map[string]string{"user.attribute": "salary", "attribute.name": "salary", "attribute.nameformat": "Basic"}),
				}},
			map[string]any{"clientId": "broker", "secret": "s", "enabled": true, "redirectUris": []string{broker(oidc)},
				"protocolMappers": []any{protocolMapper("openid-connect", "oidc-usermodel-attribute-mapper", "department",
					map[string]string{"user.attribute": "department", "claim.name": "department", "jsonType.label": "String", "id.token.claim": "true"})}},
		},
	}, nil)
	t.Cleanup(func() { company.call("DELETE", "/"+company.realm, nil, nil) })
	return company
}

// signingCert is the certificate with which the realm signs now.
func (k *keycloak) signingCert() string {
	k.t.Helper()
	var keys struct {
		Active map[string]string
		Keys   []struct{ Kid, Certificate string }
	}
	k.call("GET", "/"+k.realm+"/keys", nil, &keys)
	for _, key := range keys.Keys {
		if key.Kid == keys.Active["RS256"] {
			return key.Certificate
		}
	}
	k.t.Fatal("no signing key")
	return ""
}

// TestKeycloakBrokeredProviders signs in through a real Keycloak realm at a SAML and
// at an OIDC provider, which are clients of another realm, set up as the docs say.
func TestKeycloakBrokeredProviders(t *testing.T) {
	k := newKeycloak(t)
	company := newCompany(t, k, "saml.acme", "oidc.bee")
	cert := company.signingCert()
	const app = "http://127.0.0.1:1/app"
	mapper := protocolMapper

	// The realm of the environment, as docs/auth-api.md says.
	k.call("PUT", "/"+k.realm+"/users/profile", map[string]any{
		"attributes":               []any{map[string]any{"name": "username"}, map[string]any{"name": "email"}, map[string]any{"name": "firstName"}, map[string]any{"name": "lastName"}},
		"unmanagedAttributePolicy": "ADMIN_EDIT"}, nil)
	idp := "/" + k.realm + "/identity-provider/instances"
	k.call("POST", idp, map[string]any{"alias": "saml.acme", "providerId": "saml", "enabled": true, "trustEmail": true, "config": map[string]string{
		"singleSignOnServiceUrl": company.issuer() + "/protocol/saml", "idpEntityId": company.issuer(), "postBindingAuthnRequest": "true", "postBindingResponse": "true",
		"nameIDPolicyFormat": "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified", "validateSignature": "true", "signingCertificate": cert, "syncMode": "FORCE"}}, nil)
	k.call("POST", idp, map[string]any{"alias": "oidc.bee", "providerId": "oidc", "enabled": true, "trustEmail": true, "config": map[string]string{
		"authorizationUrl": company.issuer() + "/protocol/openid-connect/auth", "tokenUrl": company.issuer() + "/protocol/openid-connect/token",
		"jwksUrl": company.issuer() + "/protocol/openid-connect/certs", "issuer": company.issuer(), "useJwksUrl": "true", "validateSignature": "true",
		"clientId": "broker", "clientSecret": "s", "defaultScope": "openid email profile", "syncMode": "FORCE"}}, nil)
	idpMapper := func(alias, kind, name string, config map[string]string) {
		config["syncMode"] = "INHERIT"
		k.call("POST", idp+"/"+alias+"/mappers", map[string]any{"name": name, "identityProviderAlias": alias, "identityProviderMapper": kind, "config": config}, nil)
	}
	for from, to := range map[string]string{"email": "email", "first": "firstName", "last": "lastName", "department": "acme_department", "salary": "acme_salary"} {
		idpMapper("saml.acme", "saml-user-attribute-idp-mapper", from, map[string]string{"attribute.name": from, "user.attribute": to})
	}
	idpMapper("oidc.bee", "oidc-username-idp-mapper", "subject", map[string]string{"template": "${CLAIM.sub}", "target": "BROKER_USERNAME"})
	idpMapper("oidc.bee", "oidc-user-attribute-idp-mapper", "department", map[string]string{"claim": "department", "user.attribute": "bee_department"})
	note := func(name string) any {
		return mapper("openid-connect", "oidc-usersessionmodel-note-mapper", name,
			map[string]string{"user.session.note": name, "claim.name": name, "jsonType.label": "String", "id.token.claim": "true"})
	}
	attr := func(name string) any {
		return mapper("openid-connect", "oidc-usermodel-attribute-mapper", name,
			map[string]string{"user.attribute": name, "claim.name": name, "jsonType.label": "String", "id.token.claim": "true"})
	}
	k.call("POST", "/"+k.realm+"/clients", map[string]any{"clientId": "app", "publicClient": true, "enabled": true, "redirectUris": []string{app},
		"protocolMappers": []any{note("identity_provider"), note("identity_provider_identity"), attr("acme_department"), attr("acme_salary"), attr("bee_department")}}, nil)

	e := setup(t)
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams, auth.Upstream{Issuer: k.issuer(), Audience: "app", Kind: auth.KindUser, Federation: &auth.Federation{
		ProviderClaim: "identity_provider", SubjectClaim: "identity_provider_identity", Providers: map[string]auth.FederatedProvider{
			"saml.acme": {Attributes: map[string]string{"department": "acme_department"}},
			"oidc.bee":  {Attributes: map[string]string{"department": "bee_department"}},
		}}})
	var hooks []auth.HookRequest
	e.hook = func(_ http.ResponseWriter, r auth.HookRequest) { hooks = append(hooks, r) }
	signIn := func(alias, name, password string) (auth.Claims, string) {
		t.Helper()
		q := url.Values{"client_id": {"app"}, "redirect_uri": {app}, "response_type": {"code"}, "scope": {"openid email profile"}, "kc_idp_hint": {alias}}
		code := browse(t, k.issuer()+"/protocol/openid-connect/auth?"+q.Encode(), app, name, password)
		res, err := http.PostForm(k.issuer()+"/protocol/openid-connect/token", url.Values{"client_id": {"app"}, "redirect_uri": {app}, "grant_type": {"authorization_code"}, "code": {code}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out struct {
			IDToken string `json:"id_token"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.IDToken == "" {
			t.Fatalf("%s: %v", res.Status, err)
		}
		tok := e.signIn(200, out.IDToken)
		c, _ := payload(t, tok.AccessToken)
		return c, tok.UID
	}
	for alias, subj := range map[string]string{"saml.acme": "ann", "oidc.bee": company.user("ann")["id"].(string)} {
		hooks = nil
		c, uid := signIn(alias, "ann", "for-the-company")
		if c.SignInProvider != alias || c.SignInSubject != subj || attributes(c.SignInAttributes) != `{"department":"Fireworks"}` {
			t.Errorf("%s: the token has %s, %s, %s", alias, c.SignInProvider, c.SignInSubject, attributes(c.SignInAttributes))
		}
		if len(hooks) == 0 {
			t.Errorf("%s: no hook ran", alias)
		}
		for _, h := range hooks {
			if h.SignIn.Provider != alias || h.SignIn.Subject != subj || attributes(h.SignIn.Attributes) != `{"department":"Fireworks"}` {
				t.Errorf("%s: %s got %+v", alias, h.Hook, h.SignIn)
			}
		}
		if in := e.signIns(uid); len(in) == 0 || in[len(in)-1].Provider != alias {
			t.Errorf("%s: the log has %+v", alias, in)
		}
		// The next one needs a realm that doesn't know the address yet.
		var us []struct{ ID string }
		k.call("GET", "/"+k.realm+"/users?exact=true&email=ann@acme.example", nil, &us)
		for _, u := range us {
			k.call("DELETE", "/"+k.realm+"/users/"+u.ID, nil, nil)
		}
	}
	if e.inStream("sal-4711") || e.inStream("Fireworks") {
		t.Error("an attribute is in the log")
	}
}
