package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
)

// KindDeployer is the kind of an upstream whose tokens are of CI jobs. It is apart
// from KindWorkload so that no CI job is ever taken for a workload, whatever its
// issuer lets it call itself.
const KindDeployer = "deployer"

// TokenTypeDeploy is the requested token type for a deploy token.
const TokenTypeDeploy = "urn:flyerbase:params:oauth:token-type:deploy"

// deployTTL is the longest that a deploy token lives. Who is taken out of the
// config can deploy no longer than that.
const deployTTL = 10 * time.Minute

// maxDeployedBy is how much of the name of a job is kept.
const maxDeployedBy = 200

const githubActions = "https://token.actions.githubusercontent.com"

// Deployer is a credential that can deploy what Allow says and do nothing else. It
// is held by whoever has an identity token of Issuer with exactly this Subject, such
// as the jobs of one GitHub environment, so there is no key to keep.
type Deployer struct {
	// Name is what events call it.
	Name string `json:"name"`
	// Issuer is that of an upstream of kind "deployer".
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
	// Claims are further claims that the token must have, with exactly these values,
	// such as GitHub's "workflow_ref".
	Claims map[string]string `json:"claims,omitempty"`
	// Allow is what it may deploy (deploytoken.CheckGrant).
	Allow []string `json:"allow"`
}

func checkDeployers(c *Config) error {
	names, subjects := map[string]bool{}, map[[2]string]bool{}
	for _, d := range c.Deployers {
		if !clientName.MatchString(d.Name) || names[d.Name] {
			return fmt.Errorf("deployer %q needs a unique name of lowercase letters, digits and -", d.Name)
		}
		names[d.Name] = true
		if !slices.ContainsFunc(c.Upstreams, func(u Upstream) bool { return u.Kind == KindDeployer && u.Issuer == d.Issuer }) {
			return fmt.Errorf("deployer %s: no upstream of kind %q has the issuer %q", d.Name, KindDeployer, d.Issuer)
		}
		id := [2]string{d.Issuer, d.Subject}
		if d.Subject == "" || strings.Contains(d.Subject, "*") || subjects[id] {
			return fmt.Errorf("deployer %s: subject %q must be one whole subject that no other deployer of the issuer has", d.Name, d.Subject)
		}
		subjects[id] = true
		if len(d.Allow) == 0 {
			return fmt.Errorf("deployer %s: allow is empty", d.Name)
		}
		for _, g := range d.Allow {
			if err := deploytoken.CheckGrant(g); err != nil {
				return fmt.Errorf("deployer %s: allow: %w", d.Name, err)
			}
		}
	}
	return nil
}

// deployClaims is the payload of a deploy token.
type deployClaims struct {
	jwt.Claims
	Kind  string   `json:"kind"`
	By    string   `json:"by"`
	Allow []string `json:"allow"`
}

// DeployToken exchanges a CI job's identity token for a deploy token.
func (s *Service) DeployToken(ctx context.Context, idToken string) (*Token, error) {
	up, c, err := s.Upstream.Verify(ctx, idToken, KindDeployer)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(s.Config.Deployers, func(d Deployer) bool { return d.Issuer == up.Issuer && d.Subject == c.Subject })
	if i < 0 {
		return nil, fmt.Errorf("%w: %s is not a registered deployer", ErrForbidden, c.Subject)
	}
	d := s.Config.Deployers[i]
	for name, want := range d.Claims {
		if got, ok := c.text(name); !ok || got != want {
			return nil, fmt.Errorf("%w: %s is a deployer only with the claim %s %q", ErrForbidden, c.Subject, name, want)
		}
	}
	is := s.Issuer
	now := is.now().Truncate(time.Second)
	exp := now.Add(min(is.TTL, deployTTL))
	signer, err := is.Keys.Signer()
	if err != nil {
		return nil, err
	}
	tok, err := jwt.Signed(signer).Claims(deployClaims{
		Claims: jwt.Claims{
			Issuer: is.URL, Audience: jwt.Audience{deploytoken.Audience(is.Audience)}, Subject: d.Name, ID: event.NewID(),
			IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(exp),
		},
		Kind: deploytoken.Kind, By: c.deployedBy(), Allow: d.Allow,
	}).Serialize()
	if err != nil {
		return nil, err
	}
	t := s.response(tok, exp, "", "", "")
	t.IssuedTokenType = TokenTypeDeploy
	return t, nil
}

// text is a claim that is a string.
func (c *UpstreamClaims) text(name string) (string, bool) {
	var s string
	raw, ok := c.all[name]
	return s, ok && len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil && s != ""
}

// deployedBy says who holds the token: in GitHub Actions who started which run, and
// elsewhere the subject.
func (c *UpstreamClaims) deployedBy() string {
	by := c.Subject
	if c.Issuer == githubActions {
		actor, _ := c.text("actor")
		repository, _ := c.text("repository")
		if run, ok := c.text("run_id"); ok && actor != "" && repository != "" {
			by = "github:" + actor + "@" + repository + "/actions/runs/" + run
		}
	}
	if r := []rune(by); len(r) > maxDeployedBy {
		by = string(r[:maxDeployedBy])
	}
	return by
}
