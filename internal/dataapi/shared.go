package dataapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/share"
)

// GovernanceHeader carries a shared collection's governance labels on
// reads by another project's callers, so code that copies shared data can
// see what it is copying (ADR-0019, section 3).
const GovernanceHeader = "Flyerbase-Governance"

func (a *API) authenticator() caller.Authenticator {
	au := caller.Authenticator{Verifier: a.Verifier, TrustPayloadHeader: a.TrustPayloadHeader, Live: a.Live,
		AppCheck: a.AppCheck, RequireAppCheck: a.RequireAppCheck}
	if a.Shares == nil || a.SharedVerifier == nil || a.Verifier == nil {
		return au
	}
	gs, err := a.Shares.Load().Grantees()
	if err != nil { // a loaded Set is valid; keep shared callers out if not
		return au
	}
	for _, g := range gs {
		au.Shared = append(au.Shared, caller.SharedVerifier{
			Project: g.Project, Env: g.Env, Issuer: g.Issuer, Audience: g.Aud(), Verifier: a.SharedVerifier(g),
		})
	}
	return au
}

func (a *API) now() time.Time { return time.Now() }

// sharedGate lets a shared principal only read documents directly in a
// collection a share grants its project environment. It runs before the
// rules, which still decide (ADR-0019, sections 1 and 2).
func (a *API) sharedGate(p Principal, action, docPath string) error {
	if p.Shared == nil {
		return nil
	}
	if action != "get" && action != "list" {
		return fmt.Errorf("%w: shared collections are read-only", ErrDenied)
	}
	coll, id, ok := strings.Cut(docPath, "/")
	if !ok || strings.Contains(id, "/") {
		return fmt.Errorf("%w: only documents directly in a shared collection can be read", ErrDenied)
	}
	return a.covered(p, coll)
}

// sharedQueryGate lets a shared principal query only a shared top-level
// collection, never a collection group or a subcollection.
func (a *API) sharedQueryGate(p Principal, collection, group string) error {
	if p.Shared == nil {
		return nil
	}
	if group != "" || strings.Contains(collection, "/") {
		return fmt.Errorf("%w: only a shared top-level collection can be queried", ErrDenied)
	}
	return a.covered(p, collection)
}

func (a *API) covered(p Principal, coll string) error {
	if _, ok := a.Shares.Load().Covering(p.Shared.Project, p.Shared.Env, p.Kind(), coll, a.now()); !ok {
		return fmt.Errorf("%w: collection %q is not shared with %s/%s", ErrDenied, coll, p.Shared.Project, p.Shared.Env)
	}
	return nil
}

// governanceHeader sets GovernanceHeader on a shared read of a collection
// that has governance labels. Personal-data mapping stays internal.
func (a *API) governanceHeader(w http.ResponseWriter, p Principal, docPath string) {
	if p.Shared == nil {
		return
	}
	g, ok := a.Governance[strings.SplitN(docPath, "/", 2)[0]]
	if !ok || (g.Sensitivity == "" && len(g.Purpose) == 0) {
		return
	}
	b, err := json.Marshal(Governance{Sensitivity: g.Sensitivity, Purpose: g.Purpose})
	if err == nil {
		w.Header().Set(GovernanceHeader, string(b))
	}
}

// NewSharedVerifiers returns a SharedVerifier func that builds one verifier
// per grantee issuer and audience with mk and reuses it, so key sets stay
// cached across requests and reloads.
func NewSharedVerifiers(mk func(share.Grantee) caller.TokenVerifier) func(share.Grantee) caller.TokenVerifier {
	cache := &verifierCache{mk: mk, m: map[string]caller.TokenVerifier{}}
	return cache.get
}

type verifierCache struct {
	mk func(share.Grantee) caller.TokenVerifier
	mu sync.Mutex
	m  map[string]caller.TokenVerifier
}

func (c *verifierCache) get(g share.Grantee) caller.TokenVerifier {
	k := g.Issuer + "\x00" + g.Aud() + "\x00" + g.JWKS
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[k]
	if !ok {
		v = c.mk(g)
		c.m[k] = v
	}
	return v
}
