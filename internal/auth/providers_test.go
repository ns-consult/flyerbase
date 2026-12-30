package auth_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
)

const certPEM = `-----BEGIN CERTIFICATE-----
THE-DER
-----END CERTIFICATE-----`

// testCert makes a certificate, in base64.
func testCert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

func TestReadProviders(t *testing.T) {
	good := `{"providerId":"saml.a","idpEntityId":"a","ssoURL":"https://a.example/sso","x509Certificates":["` + testCert(t) + `"]`
	for in, want := range map[string]string{
		`[` + good + `}]`: "",
		`[` + good + `,"displayName":"A","enabled":false,"rpEntityId":"acme","callbackURL":"https://x.firebaseapp.com/__/auth/handler","enableRequestSigning":true}]`: "",
		`[{"providerId":"oidc.b","issuer":"https://b.example","clientId":"c","clientSecret":"s","responseType":{"code":true}}]`:                                       "",
		`[` + good + `},` + good + `}]`:                                            "twice",
		`[` + good + `,"clientId":"x"}]`:                                           "no issuer",
		`[` + good + `,"profile":{"phone":"tel"}}]`:                                "profile",
		`[` + good + `,"attributes":{"mail":"email"}}]`:                            "profile",
		`[` + good + `,"unknown":1}]`:                                              "unknown",
		`[{"providerId":"google.com"}]`:                                            "providerId",
		`[{"providerId":"saml.a/b"}]`:                                              "providerId",
		`[{"providerId":"saml.a","idpEntityId":"a","ssoURL":"https://a.example"}]`: "x509Certificates",
		`[{"providerId":"saml.a","idpEntityId":"a","ssoURL":"https://a.example","x509Certificates":["bm90IG9uZQ=="]}]`: "number 1",
		`[` + strings.Replace(good, "https:", "http:", 1) + `}]`:                                                       "ssoURL",
		`[{"providerId":"oidc.b","issuer":"https://b.example","clientId":"c"}]`:                                        "clientSecret",
		`[{"providerId":"oidc.b","issuer":"https://b.example","clientId":"c","clientSecret":"s","ssoURL":"x"}]`:        "SAML",
	} {
		_, err := auth.ReadProviders(strings.NewReader(in))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

// TestKeycloakProviders declares providers in a file, and signs in through them.
func TestKeycloakProviders(t *testing.T) {
	k := newKeycloak(t)
	company := newCompany(t, k, "saml.acme", "oidc.bee")
	const app = "http://127.0.0.1:1/app"
	k.call("POST", "/"+k.realm+"/clients", map[string]any{"clientId": "providers", "secret": "s", "serviceAccountsEnabled": true, "standardFlowEnabled": false,
		"fullScopeAllowed": true, "defaultClientScopes": []string{"basic", "roles", "kc-admin-api"}}, nil)
	var management []struct{ ID string }
	k.call("GET", "/"+k.realm+"/clients?clientId=realm-management", nil, &management)
	var role map[string]any
	k.call("GET", "/"+k.realm+"/clients/"+management[0].ID+"/roles/manage-identity-providers", nil, &role)
	k.call("POST", "/"+k.realm+"/users/"+k.user("service-account-providers")["id"].(string)+"/role-mappings/clients/"+management[0].ID, []any{role}, nil)
	note := func(name string) any {
		return protocolMapper("openid-connect", "oidc-usersessionmodel-note-mapper", name,
			map[string]string{"user.session.note": name, "claim.name": name, "jsonType.label": "String", "id.token.claim": "true"})
	}
	k.call("POST", "/"+k.realm+"/clients", map[string]any{"clientId": "app", "publicClient": true, "enabled": true, "redirectUris": []string{app},
		"protocolMappers": []any{note("identity_provider"), note("identity_provider_identity")}}, nil)

	admin := &auth.KeycloakAdmin{Issuer: k.issuer(), ClientID: "providers", ClientSecret: "s"}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apply := func(prune, dry bool, ps ...map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(ps)
		want, err := auth.ReadProviders(strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		changes, err := admin.SyncProviders(t.Context(), want, prune, dry)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range changes {
			out = append(out, strings.TrimSuffix(c.Did+" "+c.ID+": "+strings.Join(c.Fields, ","), ": "))
		}
		return strings.Join(out, "; ")
	}
	old := company.signingCert()
	saml := map[string]any{"providerId": "saml.acme", "displayName": "Acme", "idpEntityId": company.issuer(), "ssoURL": company.issuer() + "/protocol/saml",
		"rpEntityId": k.issuer(), "x509Certificates": []string{strings.Replace(certPEM, "THE-DER", old, 1)},
		"profile": map[string]string{"email": "email", "firstName": "first", "lastName": "last"}, "attributes": map[string]string{"department": "acme_department"}}
	oidc := map[string]any{"providerId": "oidc.bee", "issuer": company.issuer(), "clientId": "broker", "clientSecretFile": secret}

	if got := apply(false, true, saml, oidc); got != "created saml.acme; created oidc.bee" {
		t.Errorf("a dry run: %s", got)
	}
	if ps, err := admin.Providers(t.Context()); err != nil || len(ps) != 0 {
		t.Fatalf("a dry run made %+v, %v", ps, err)
	}
	for _, want := range []string{"created saml.acme; created oidc.bee", "unchanged saml.acme; unchanged oidc.bee"} {
		if got := apply(false, false, saml, oidc); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}

	e := setup(t)
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams, auth.Upstream{Issuer: k.issuer(), Audience: "app", Kind: auth.KindUser,
		Federation: &auth.Federation{ProviderClaim: "identity_provider", SubjectClaim: "identity_provider_identity"}})
	start := func(provider string) string {
		return k.issuer() + "/protocol/openid-connect/auth?" + url.Values{"client_id": {"app"}, "redirect_uri": {app}, "response_type": {"code"},
			"scope": {"openid email profile"}, "kc_idp_hint": {provider}}.Encode()
	}
	forget := func() { // the realm knows ann's address after the first sign-in
		var us []struct{ ID string }
		k.call("GET", "/"+k.realm+"/users?exact=true&email=ann@acme.example", nil, &us)
		for _, u := range us {
			k.call("DELETE", "/"+k.realm+"/users/"+u.ID, nil, nil)
		}
	}
	signIn := func(provider, subject string) {
		t.Helper()
		code := browse(t, start(provider), app, "ann", "for-the-company")
		res, err := http.PostForm(k.issuer()+"/protocol/openid-connect/token", url.Values{"client_id": {"app"}, "redirect_uri": {app}, "grant_type": {"authorization_code"}, "code": {code}})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out struct {
			IDToken string `json:"id_token"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		c, _ := payload(t, e.signIn(200, out.IDToken).AccessToken)
		if c.SignInProvider != provider || c.SignInSubject != subject || c.Email != "ann@acme.example" || c.EmailVerified != nil && *c.EmailVerified {
			t.Errorf("%s: the token has %s, %s, %s (verified %v)", provider, c.SignInProvider, c.SignInSubject, c.Email, c.EmailVerified != nil && *c.EmailVerified)
		}
	}
	signIn("saml.acme", "ann")
	if got := k.user("ann")["attributes"]; fmt.Sprint(got) != "map[acme_department:[Fireworks]]" {
		t.Errorf("attributes %v", got)
	}
	forget()
	signIn("oidc.bee", company.user("ann")["id"].(string))
	forget()

	// The realm's own page names no provider, also when somebody asks for a wrong one.
	res, err := http.Get(start("saml.other"))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || strings.Contains(string(page), "saml.acme") || strings.Contains(string(page), "Acme") || strings.Contains(string(page), "oidc.bee") {
		t.Errorf("%s: the sign-in page names a customer's provider", res.Status)
	}

	// The customer changes its signing key: both certificates, then the new one alone.
	company.call("POST", "/"+company.realm+"/components", map[string]any{"name": "next", "providerId": "rsa-generated", "providerType": "org.keycloak.keys.KeyProvider",
		"config": map[string]any{"priority": []string{"1000"}, "algorithm": []string{"RS256"}}}, nil)
	next := company.signingCert()
	if next == old {
		t.Fatal("the company still signs with the old key")
	}
	saml["x509Certificates"] = []string{old, next}
	if got := apply(false, false, saml, oidc); got != "updated saml.acme: signingCertificate; unchanged oidc.bee" {
		t.Error(got)
	}
	signIn("saml.acme", "ann")
	saml["x509Certificates"] = []string{next}
	apply(false, false, saml)
	signIn("saml.acme", "ann")
	saml["x509Certificates"] = []string{old}
	apply(false, false, saml)
	if code, end := tryBrowse(t, start("saml.acme"), app, "ann", "for-the-company"); code != "" || !strings.Contains(end, "/broker/saml.acme/endpoint") {
		t.Errorf("an answer signed with a key that isn't declared: code %q, %s", code, end)
	}

	// Mappers go with the file, and what somebody set by hand stays.
	path := "/" + k.realm + "/identity-provider/instances/saml.acme"
	var rep map[string]any
	k.call("GET", path, nil, &rep)
	rep["config"].(map[string]any)["allowedClockSkew"] = "7"
	k.call("PUT", path, rep, nil)
	delete(saml, "attributes")
	saml["enabled"] = false
	saml["displayName"] = "Acme Inc."
	if got := apply(false, false, saml); got != "updated saml.acme: displayName,enabled,attribute acme_department" {
		t.Error(got)
	}
	k.call("GET", path, nil, &rep)
	if rep["config"].(map[string]any)["allowedClockSkew"] != "7" {
		t.Error("a setting made by hand is gone")
	}
	ps, err := admin.Providers(t.Context())
	if err != nil || len(ps) != 2 || ps[1].ID != "saml.acme" || ps[1].Enabled || ps[1].CallbackURL != k.issuer()+"/broker/saml.acme/endpoint" ||
		ps[1].RPEntityID != k.issuer() || len(ps[1].CertificatesUntil) != 1 || !ps[0].Enabled {
		t.Errorf("%+v, %v", ps, err)
	}

	// Sixty customers, and then none but one.
	var many []map[string]any
	for i := range 60 {
		p := map[string]any{"providerId": fmt.Sprintf("saml.c%02d", i), "idpEntityId": fmt.Sprintf("c%d", i), "ssoURL": "https://c.example/sso", "x509Certificates": []string{old}}
		many = append(many, p)
	}
	apply(false, false, many...)
	if ps, err = admin.Providers(t.Context()); err != nil || len(ps) != 62 {
		t.Errorf("%d providers, %v", len(ps), err)
	}
	if got := apply(false, false, many...); strings.Count(got, "unchanged") != 60 {
		t.Error(got)
	}
	forget()
	signIn("oidc.bee", company.user("ann")["id"].(string))
	if got := apply(true, false, oidc); strings.Count(got, "deleted") != 61 {
		t.Error(got)
	}
	if err := admin.DeleteProvider(t.Context(), "oidc.bee"); err != nil {
		t.Error(err)
	}
	if ps, err = admin.Providers(t.Context()); err != nil || len(ps) != 0 {
		t.Errorf("%+v, %v", ps, err)
	}

	// The client may do no more than that.
	if err := admin.DeleteUser(t.Context(), k.user("service-account-providers")["id"].(string)); err == nil {
		t.Error("the client deletes users")
	}
}
