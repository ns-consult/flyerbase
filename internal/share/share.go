// Package share reads the shares a project environment grants to other
// project environments (ADR-0019, docs/adr/0019-cross-project-sharing.md).
// A share is a read-only grant on one top-level collection. The Data API,
// the realtime gateway and the rules engine read the same file, so they
// agree on who may read what.
package share

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Kinds of callers a share can admit. They are the event auth types of the
// grantee's own callers.
const (
	KindUser      = "user"
	KindAnonymous = "anonymous"
	KindWorkload  = "workload"
	KindAgent     = "agent"
)

var kinds = []string{KindUser, KindAnonymous, KindWorkload, KindAgent}

// Grantee is a project environment a share is granted to, and how to verify
// its callers' tokens.
type Grantee struct {
	Project string `json:"project"`
	Env     string `json:"env"`
	// Issuer and Audience are the iss and aud of the grantee's own tokens:
	// its Auth API's issuer and its audience, fb-{project}-{env} by default.
	Issuer   string `json:"issuer"`
	Audience string `json:"audience,omitempty"`
	// JWKS is where to fetch the issuer's keys. Empty means
	// {issuer}/.well-known/jwks.json.
	JWKS string `json:"jwks,omitempty"`
}

// Aud is the audience the grantee's tokens carry.
func (g Grantee) Aud() string {
	if g.Audience != "" {
		return g.Audience
	}
	return "fb-" + g.Project + "-" + g.Env
}

// Share grants read access on one collection.
type Share struct {
	Name       string    `json:"name"`
	Collection string    `json:"collection"`
	To         []Grantee `json:"to"`
	// Principals are the kinds of the grantee's callers it admits. Empty
	// means users only.
	Principals []string `json:"principals,omitempty"`
	// Type is the collection's rules entity type, such as Product. The env
	// chart fills it in from data.types. It is required with When, which
	// reads the document's attributes.
	Type string `json:"type,omitempty"`
	// When is an optional Cedar condition on the shared document, ANDed
	// into the permit the rules engine generates for the share.
	When string `json:"when,omitempty"`
	// Expires, if set, ends the share without a deploy.
	Expires *time.Time `json:"expires,omitempty"`
}

// Admits reports whether the share lets kind callers of project/env read
// collection at now.
func (s Share) Admits(project, env, kind, collection string, now time.Time) bool {
	if s.Collection != collection || (s.Expires != nil && !now.Before(*s.Expires)) {
		return false
	}
	if !slices.Contains(s.kinds(), kind) {
		return false
	}
	return slices.ContainsFunc(s.To, func(g Grantee) bool { return g.Project == project && g.Env == env })
}

func (s Share) kinds() []string {
	if len(s.Principals) == 0 {
		return []string{KindUser}
	}
	return s.Principals
}

// Set is every share of a project environment. The zero Set shares nothing.
type Set struct {
	Shares []Share `json:"shares"`
}

var (
	nameRE  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ErrInvalid wraps every validation error.
var ErrInvalid = errors.New("invalid shares")

// Parse reads a shares file: a JSON object {"shares": [...]}, or a bare
// JSON list of shares (what the env chart renders from its values).
func Parse(data []byte) (*Set, error) {
	var s Set
	trimmed := strings.TrimSpace(string(data))
	var err error
	if strings.HasPrefix(trimmed, "[") {
		err = json.Unmarshal(data, &s.Shares)
	} else {
		err = json.Unmarshal(data, &s)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// Load reads and checks a shares file. An empty path is the empty Set.
func Load(path string) (*Set, error) {
	if path == "" {
		return &Set{}, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

func (s *Set) validate() error {
	names := map[string]bool{}
	for i, sh := range s.Shares {
		bad := func(format string, a ...any) error {
			return fmt.Errorf("%w: share %d (%q): %s", ErrInvalid, i, sh.Name, fmt.Sprintf(format, a...))
		}
		if !nameRE.MatchString(sh.Name) {
			return bad("name must be lowercase letters, digits and dashes")
		}
		if names[sh.Name] {
			return bad("duplicate name")
		}
		names[sh.Name] = true
		if !identRE.MatchString(sh.Collection) {
			return bad("collection must be one top-level collection id, such as products")
		}
		if sh.Type != "" && !identRE.MatchString(sh.Type) {
			return bad("type must be an entity type name, such as Product")
		}
		if sh.When != "" && sh.Type == "" {
			return bad("when needs the collection's entity type in type")
		}
		if len(sh.To) == 0 {
			return bad("to names no project environment")
		}
		for _, g := range sh.To {
			if !nameRE.MatchString(g.Project) || !nameRE.MatchString(g.Env) {
				return bad("grantee project and env must be lowercase letters, digits and dashes")
			}
			if !strings.HasPrefix(g.Issuer, "https://") && !strings.HasPrefix(g.Issuer, "http://") {
				return bad("grantee %s/%s needs its issuer URL", g.Project, g.Env)
			}
		}
		for _, k := range sh.Principals {
			if !slices.Contains(kinds, k) {
				return bad("principal kind %q is not one of %v", k, kinds)
			}
		}
	}
	_, err := s.Grantees()
	return err
}

// Grantees lists each grantee once, by issuer and audience, in file order.
// Two grantees with the same issuer and audience must be the same project
// environment, or a token could not say which one it is from.
func (s *Set) Grantees() ([]Grantee, error) {
	type key struct{ iss, aud string }
	seen := map[key]Grantee{}
	var out []Grantee
	for _, sh := range s.Shares {
		for _, g := range sh.To {
			k := key{g.Issuer, g.Aud()}
			if prev, ok := seen[k]; ok {
				if prev.Project != g.Project || prev.Env != g.Env {
					return nil, fmt.Errorf("%w: %s/%s and %s/%s share issuer %s and audience %s",
						ErrInvalid, prev.Project, prev.Env, g.Project, g.Env, g.Issuer, g.Aud())
				}
				continue
			}
			seen[k] = g
			out = append(out, g)
		}
	}
	return out, nil
}

// Covering returns the share that lets kind callers of project/env read
// collection at now, if any.
func (s *Set) Covering(project, env, kind, collection string, now time.Time) (Share, bool) {
	if s == nil {
		return Share{}, false
	}
	for _, sh := range s.Shares {
		if sh.Admits(project, env, kind, collection, now) {
			return sh, true
		}
	}
	return Share{}, false
}

// Live holds the current Set of a running service, so a reloaded file
// takes effect on the next request (revoking a share, ADR-0019 section 4).
type Live struct {
	p atomic.Pointer[Set]
}

// NewLive starts with s.
func NewLive(s *Set) *Live {
	l := &Live{}
	l.Store(s)
	return l
}

// Load returns the current Set. A nil Live shares nothing.
func (l *Live) Load() *Set {
	if l == nil {
		return &Set{}
	}
	if s := l.p.Load(); s != nil {
		return s
	}
	return &Set{}
}

// Store replaces the current Set.
func (l *Live) Store(s *Set) { l.p.Store(s) }

// Watch reloads path every interval until ctx ends. A file that fails to
// parse is reported to logf and the current Set keeps serving, as the rules
// engine does with a bad ruleset; a missing file shares nothing.
func (l *Live) Watch(ctx context.Context, path string, every time.Duration, logf func(string, ...any)) {
	var last []byte
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			b, err = []byte(`[]`), nil
		}
		if err != nil {
			logf("shares: read %s: %v", path, err)
			continue
		}
		if string(b) == string(last) {
			continue
		}
		s, err := Parse(b)
		if err != nil {
			logf("shares: %s: %v; keeping the current shares", path, err)
			last = b
			continue
		}
		last = b
		l.Store(s)
		logf("shares: loaded %d from %s", len(s.Shares), path)
	}
}
