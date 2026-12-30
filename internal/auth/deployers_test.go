package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
)

const (
	prodJob = "repo:acme/app:environment:production"
	prJob   = "repo:acme/app:pull_request"
)

func (e *env) deployToken(want int, jobToken string) *auth.Token {
	return e.call("/v1/token", want, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {jobToken}, "subject_token_type": {auth.TokenTypeJWT},
		"requested_token_type": {auth.TokenTypeDeploy},
	}, "", "")
}

func setupDeployers(t *testing.T) (*env, *fakeIssuer) {
	e, ci := setup(t), newFakeIssuer(t)
	e.svc.Config.Upstreams = append(e.svc.Config.Upstreams, auth.Upstream{Issuer: ci.srv.URL, Audience: "fb-acme-dev", Kind: auth.KindDeployer})
	e.svc.Upstream.Upstreams = e.svc.Config.Upstreams
	e.svc.Config.Deployers = []auth.Deployer{
		{Name: "site-prod", Issuer: ci.srv.URL, Subject: prodJob, Allow: []string{"hosting:www"},
			Claims: map[string]string{"workflow_ref": "acme/app/.github/workflows/deploy.yml@refs/heads/main"}},
		{Name: "previews", Issuer: ci.srv.URL, Subject: prJob, Allow: []string{"hosting:www/pr-*"}},
	}
	return e, ci
}

func TestAJobGetsATokenThatOnlyDeploys(t *testing.T) {
	e, ci := setupDeployers(t)
	workflow := map[string]any{"workflow_ref": "acme/app/.github/workflows/deploy.yml@refs/heads/main"}
	tok := e.deployToken(http.StatusOK, ci.token(t, prodJob, "fb-acme-dev", workflow))
	if tok.IssuedTokenType != auth.TokenTypeDeploy || tok.RefreshToken != "" || tok.ExpiresIn > 600 || tok.ExpiresIn < 590 {
		t.Errorf("token %+v", tok)
	}

	keys := &authn.Verifier{Issuer: e.svc.Issuer.URL, Audience: deploytoken.Audience("fb-acme-dev"), JWKSURL: e.api.URL + "/.well-known/jwks.json"}
	raw, err := keys.Verify(context.Background(), tok.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	c, err := deploytoken.Parse(raw)
	if err != nil || c.Name != "site-prod" || c.By != prodJob || !c.Channel("www", "live") || c.Site("docs") {
		t.Fatalf("claims %+v, %v", c, err)
	}

	// Every other API checks for one of these audiences.
	for _, aud := range []string{"fb-acme-dev", "fb-acme-prod", deploytoken.Audience("fb-acme-prod")} {
		other := &authn.Verifier{Issuer: e.svc.Issuer.URL, Audience: aud, JWKSURL: e.api.URL + "/.well-known/jwks.json"}
		if _, err := other.Verify(context.Background(), tok.AccessToken); err == nil {
			t.Errorf("the audience %s takes a deploy token", aud)
		}
	}
	// And the Auth API itself takes it for nothing.
	e.call("/v1/accounts:lookup", http.StatusUnauthorized, nil, tok.AccessToken, `{"uid":"u1"}`)
	e.call("/v1/accounts:setDisabled", http.StatusUnauthorized, nil, tok.AccessToken, `{"uid":"u1","disabled":true}`)
	e.call("/v1/accounts:signOut", http.StatusUnauthorized, nil, tok.AccessToken, `{"uid":"u1"}`)
	e.delegate(http.StatusUnauthorized, tok.AccessToken, sa1, "")
	e.call("/v1/token", http.StatusUnauthorized, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.AccessToken}}, "", "")
}

func TestOnlyTheRegisteredJobGetsADeployToken(t *testing.T) {
	e, ci := setupDeployers(t)
	workflow := map[string]any{"workflow_ref": "acme/app/.github/workflows/deploy.yml@refs/heads/main"}
	e.deployToken(http.StatusOK, ci.token(t, prJob, "fb-acme-dev", nil))
	// Another workflow, repository or environment, another audience, and an expired token.
	e.deployToken(http.StatusForbidden, ci.token(t, prodJob, "fb-acme-dev", map[string]any{"workflow_ref": "acme/app/.github/workflows/other.yml@refs/heads/main"}))
	e.deployToken(http.StatusForbidden, ci.token(t, prodJob, "fb-acme-dev", nil))
	e.deployToken(http.StatusForbidden, ci.token(t, "repo:acme/other:environment:production", "fb-acme-dev", workflow))
	e.deployToken(http.StatusForbidden, ci.token(t, prodJob+"-eu", "fb-acme-dev", workflow))
	e.deployToken(http.StatusUnauthorized, ci.token(t, prodJob, "fb-acme-prod", workflow))
	e.deployToken(http.StatusUnauthorized, ci.token(t, prodJob, "fb-acme-dev", map[string]any{
		"workflow_ref": workflow["workflow_ref"], "exp": time.Now().Add(-time.Hour).Unix()}))
	// The same subject from another issuer, and one that signs users in.
	e.deployToken(http.StatusUnauthorized, e.cluster.token(t, prodJob, "flyerbase-auth", workflow))
	e.deployToken(http.StatusUnauthorized, e.idp.token(t, prodJob, "flyerbase-app", workflow))

	// A job is no workload, even one that calls itself like one.
	for _, form := range []url.Values{
		{"subject_token_type": {auth.TokenTypeJWT}}, {"subject_token_type": {auth.TokenTypeIDToken}},
	} {
		form.Set("grant_type", auth.GrantTokenExchange)
		form.Set("subject_token", ci.token(t, sa4, "fb-acme-dev", nil))
		e.call("/v1/token", http.StatusUnauthorized, form, "", "")
	}

	// Out of the config, it gets no more.
	e.svc.Config.Deployers = e.svc.Config.Deployers[:1]
	e.deployToken(http.StatusForbidden, ci.token(t, prJob, "fb-acme-dev", nil))
}

func TestDeployersInTheConfig(t *testing.T) {
	const issuer = "https://ci.example"
	good := auth.Deployer{Name: "ci", Issuer: issuer, Subject: prodJob, Allow: []string{"hosting:www"}}
	with := func(change func(*auth.Deployer)) []auth.Deployer {
		d := good
		change(&d)
		return []auth.Deployer{d}
	}
	other := good
	other.Name = "ci2"
	for name, tc := range map[string]struct {
		deployers []auth.Deployer
		ok        bool
	}{
		"good":                {[]auth.Deployer{good}, true},
		"twice the name":      {[]auth.Deployer{good, good}, false},
		"twice the subject":   {[]auth.Deployer{good, other}, false},
		"no name":             {with(func(d *auth.Deployer) { d.Name = "" }), false},
		"an unknown issuer":   {with(func(d *auth.Deployer) { d.Issuer = "https://elsewhere.example" }), false},
		"a workloads' issuer": {with(func(d *auth.Deployer) { d.Issuer = "https://cluster.example" }), false},
		"no subject":          {with(func(d *auth.Deployer) { d.Subject = "" }), false},
		"a pattern":           {with(func(d *auth.Deployer) { d.Subject = "repo:acme/*" }), false},
		"nothing allowed":     {with(func(d *auth.Deployer) { d.Allow = nil }), false},
		"an unknown grant":    {with(func(d *auth.Deployer) { d.Allow = []string{"data:notes"} }), false},
	} {
		f := filepath.Join(t.TempDir(), "auth.json")
		raw, err := json.Marshal(auth.Config{Deployers: tc.deployers, Upstreams: []auth.Upstream{
			{Issuer: issuer, Audience: "fb-acme-dev", Kind: auth.KindDeployer},
			{Issuer: "https://cluster.example", Audience: "flyerbase-auth", Kind: auth.KindWorkload}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := auth.LoadConfig(f)
		if (err == nil) != tc.ok || tc.ok && !slices.Equal(c.Deployers[0].Allow, good.Allow) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
