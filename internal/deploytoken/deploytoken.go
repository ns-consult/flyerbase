// Package deploytoken is what a CI job may do with a token that the Auth API gave
// it for deploying (docs/auth-api.md, "A credential that can only deploy").
//
// Such a token has an audience of its own, so no API that takes an environment's
// other tokens takes it. Only a service that verifies it for that audience does, and
// asks Allows what its holder may do.
package deploytoken

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Kind is the kind claim of such a token. No API knows it as a principal's.
const Kind = "deployer"

// Audience is the audience of the deploy tokens of an environment whose other
// tokens have aud.
func Audience(aud string) string { return aud + "#deploy" }

// Claims is what a verified token says of its holder.
type Claims struct {
	// Name is the credential's, from the Auth API's config.
	Name string `json:"sub"`
	Kind string `json:"kind"`
	// By is who used the credential, as its own issuer says: a CI job's run, or the
	// subject of its identity token.
	By string `json:"by"`
	// Allow lists what it may deploy; see CheckGrant.
	Allow []string `json:"allow"`
}

// Parse reads the claims of a token that is verified already, for Audience.
func Parse(payload json.RawMessage) (*Claims, error) {
	var c Claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, err
	}
	if c.Kind != Kind || c.Name == "" {
		return nil, fmt.Errorf("not a deploy token")
	}
	return &c, nil
}

// Hosting is the kind of a grant for sites: "hosting:www" is the site www with all
// its channels, "hosting:www/staging" only that channel, and "hosting:www/preview-*"
// those whose names start so.
const Hosting = "hosting"

var grantPattern = regexp.MustCompile(`^hosting:[a-z0-9]([a-z0-9-]*[a-z0-9])?(/([a-z0-9][a-z0-9-]*)?\*|/[a-z0-9]([a-z0-9-]*[a-z0-9])?)?$`)

// CheckGrant says what is wrong with an entry of Allow.
func CheckGrant(g string) error {
	if !grantPattern.MatchString(g) {
		return fmt.Errorf("%q is not hosting:{site} or hosting:{site}/{channel}, where a channel may end in *", g)
	}
	return nil
}

// Channel reports whether the holder may change what a site's channel serves.
func (c *Claims) Channel(site, channel string) bool {
	return c.any(site, func(only string) bool {
		if start, ok := strings.CutSuffix(only, "*"); ok {
			return strings.HasPrefix(channel, start)
		}
		return only == "" || only == channel
	})
}

// Site reports whether the holder may deploy to any channel of a site, and so may
// upload files for it and see what it has.
func (c *Claims) Site(site string) bool {
	return c.any(site, func(string) bool { return true })
}

func (c *Claims) any(site string, ok func(channel string) bool) bool {
	for _, g := range c.Allow {
		if CheckGrant(g) != nil {
			continue
		}
		name, channel, _ := strings.Cut(strings.TrimPrefix(g, Hosting+":"), "/")
		if name == site && ok(channel) {
			return true
		}
	}
	return false
}
