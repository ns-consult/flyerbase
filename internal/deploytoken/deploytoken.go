// Package deploytoken is what a CI job may do with a token that the Auth API gave
// it for deploying (docs/auth-api.md, "A credential that can only deploy").
//
// Such a token has an audience of its own, so no API that takes an environment's
// other tokens takes it. Only a service that verifies it for that audience does, and
// asks Allows what its holder may do.
package deploytoken

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/ns-consult/flyerbase/internal/authn"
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

// Caller is who sent r, by the deploy token in it, which v verifies for Audience. If
// there is none that is valid it has answered the request, and ok is false.
func Caller(w http.ResponseWriter, r *http.Request, v *authn.Verifier) (c *Claims, ok bool) {
	tok, ok := authn.BearerToken(r)
	if !ok {
		Answer(w, http.StatusUnauthorized, "unauthenticated", "a deploy token is needed")
		return nil, false
	}
	raw, err := v.Verify(r.Context(), tok)
	if err != nil && !errors.Is(err, authn.ErrInvalid) {
		slog.ErrorContext(r.Context(), "verify a deploy token", "err", err)
		Answer(w, http.StatusServiceUnavailable, "unavailable", "the token can't be checked now")
		return nil, false
	}
	if err == nil {
		c, err = Parse(raw)
	}
	if err != nil {
		Answer(w, http.StatusUnauthorized, "unauthenticated", "this is no valid deploy token of this environment")
		return nil, false
	}
	return c, true
}

// Answer writes an error as the APIs for deploying give it.
func Answer(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// Hosting is the kind of a grant for sites: "hosting:www" is the site www with all
// its channels, "hosting:www/staging" only that channel, and "hosting:www/preview-*"
// those whose names start so.
const Hosting = "hosting"

// Rollout is the kind of a grant for rollouts: "rollout:function/shop/checkout" is the
// one target shop/checkout of the kind function, and "rollout:function/shop/*" those
// whose names start so.
const Rollout = "rollout"

// Config is the kind of a grant for flag sets: "config:web" is the set web, and
// "config:web-*" those whose names start so.
const Config = "config"

var hostingGrant = regexp.MustCompile(`^hosting:[a-z0-9]([a-z0-9-]*[a-z0-9])?(/([a-z0-9][a-z0-9-]*)?\*|/[a-z0-9]([a-z0-9-]*[a-z0-9])?)?$`)

// A release has no grant of its own: who starts one needs those of its members.
var rolloutGrant = regexp.MustCompile(`^rollout:(function|ruleset|agent|site|config)/([A-Za-z0-9][A-Za-z0-9._/-]*\*?|\*)$`)

var configGrant = regexp.MustCompile(`^config:([a-z0-9]([a-z0-9_-]*[a-z0-9])?|([a-z0-9][a-z0-9_-]*)?\*)$`)

// CheckGrant says what is wrong with an entry of Allow.
func CheckGrant(g string) error {
	kind, _, _ := strings.Cut(g, ":")
	switch kind {
	case Hosting:
		if !hostingGrant.MatchString(g) {
			return fmt.Errorf("%q is not hosting:{site} or hosting:{site}/{channel}, where a channel may end in *", g)
		}
	case Rollout:
		if !rolloutGrant.MatchString(g) {
			return fmt.Errorf("%q is not rollout:{kind}/{target}, where the kind is function, ruleset, agent, site or config and a target may end in *", g)
		}
	case Config:
		if !configGrant.MatchString(g) {
			return fmt.Errorf("%q is not config:{set}, where a set may end in *", g)
		}
	default:
		return fmt.Errorf("%q is not for hosting, a rollout or config", g)
	}
	return nil
}

// target is what a rollout's target looks like. It becomes a part of an address in
// Kubernetes' API, so a name that starts as a grant does must not lead out of it.
var target = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$`)

// Moves reports whether the holder may move the traffic of a rollout's target.
func (c *Claims) Moves(kind, name string) bool {
	if !target.MatchString(name) {
		return false
	}
	for _, g := range c.grants(Rollout) {
		k, only, _ := strings.Cut(g, "/")
		start, open := strings.CutSuffix(only, "*")
		if k == kind && (only == name || open && strings.HasPrefix(name, start)) {
			return true
		}
	}
	return false
}

// Flags reports whether the holder may read and publish a flag set.
func (c *Claims) Flags(set string) bool {
	for _, only := range c.grants(Config) {
		start, open := strings.CutSuffix(only, "*")
		if only == set || open && strings.HasPrefix(set, start) {
			return true
		}
	}
	return false
}

// grants are the valid entries of one kind, without it.
func (c *Claims) grants(kind string) []string {
	var out []string
	for _, g := range c.Allow {
		if rest, ok := strings.CutPrefix(g, kind+":"); ok && CheckGrant(g) == nil {
			out = append(out, rest)
		}
	}
	return out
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
	for _, g := range c.grants(Hosting) {
		name, channel, _ := strings.Cut(g, "/")
		if name == site && ok(channel) {
			return true
		}
	}
	return false
}
