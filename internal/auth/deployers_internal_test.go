package auth

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4/jwt"
)

func TestWhoDeployed(t *testing.T) {
	const job = "repo:acme/app:environment:production"
	claims := func(issuer, subject, all string) *UpstreamClaims {
		c := &UpstreamClaims{Claims: jwt.Claims{Issuer: issuer, Subject: subject}}
		if err := json.Unmarshal([]byte(all), &c.all); err != nil {
			t.Fatal(err)
		}
		return c
	}
	run := `{"actor":"ben","repository":"acme/app","run_id":"42"}`
	for _, tc := range []struct {
		c    *UpstreamClaims
		want string
	}{
		{claims(githubActions, job, run), "github:ben@acme/app/actions/runs/42"},
		{claims(githubActions, job, `{"actor":"ben","repository":"acme/app","run_id":42}`), job},
		{claims(githubActions, job, `{}`), job},
		{claims("https://gitlab.example", job, run), job}, // another issuer's claims could say anything
		{claims("https://gitlab.example", strings.Repeat("é", 300), `{}`), strings.Repeat("é", maxDeployedBy)},
	} {
		if got := tc.c.deployedBy(); got != tc.want {
			t.Errorf("%q, want %q", got, tc.want)
		}
	}
}
