// Package caller identifies who is calling a Flyerbase API: it verifies the
// bearer token (or, in tests, reads trusted claims) and turns the claims into
// a principal the rules engine understands. Every API shares it.
package caller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// ErrUnauthenticated means a token was presented and failed verification.
var ErrUnauthenticated = errors.New("unauthenticated")

// ErrBadClaims means verified claims could not be read as a principal.
var ErrBadClaims = errors.New("bad claims")

// TokenVerifier verifies a bearer token and returns its JSON payload.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) (json.RawMessage, error)
}

// Authenticator reads the caller from a request.
type Authenticator struct {
	// Verifier checks Authorization: Bearer tokens. The gateway verifies
	// them first; services verify again so nothing trusts a header a caller
	// could set. Requests without a token are unauthenticated.
	Verifier TokenVerifier
	// TrustPayloadHeader reads claims from X-Jwt-Payload without a
	// signature check. Only for tests and local development, and ignored
	// when Verifier is set.
	TrustPayloadHeader bool
}

// Principal is the caller, as the gateway verified it.
type Principal struct {
	AuthType   event.AuthType
	ID         string
	Roles      []string
	OnBehalfOf string
	AgentRev   string
}

// Ref is the principal as a rules engine entity.
func (p Principal) Ref() rules.Ref {
	switch p.AuthType {
	case event.AuthUser, event.AuthAnonymous:
		roles := make([]any, len(p.Roles))
		for i, r := range p.Roles {
			roles[i] = r
		}
		return rules.Ref{Type: "User", ID: p.ID, Properties: map[string]any{
			"roles": roles, "emailVerified": p.AuthType == event.AuthUser,
		}}
	case event.AuthAgent:
		return rules.Ref{Type: "Agent", ID: p.ID}
	case event.AuthWorkload:
		return rules.Ref{Type: "Workload", ID: p.ID}
	}
	return rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
}

// PayloadHeader carries token claims as base64url JSON. It is read only
// when API.TrustPayloadHeader is set (tests, local development); the
// gateway strips it from every inbound request.
const PayloadHeader = "X-Jwt-Payload"

// Claims are the token claims the Data API understands.
type Claims struct {
	Sub         string   `json:"sub"`
	Anonymous   bool     `json:"anonymous,omitempty"`
	Roles       []string `json:"roles,omitempty"`
	AgentRev    string   `json:"agent_revision,omitempty"`
	ActOnBehalf string   `json:"obo,omitempty"`
	Kind        string   `json:"kind,omitempty"` // "user" (default), "agent" or "workload"
}

var unauthenticated = Principal{AuthType: event.AuthUnauthenticated}

// Principal reads the caller from the request. A request with no
// credentials is an unauthenticated caller; a bad token is an error.
func (a Authenticator) Principal(r *http.Request) (Principal, error) {
	if a.Verifier != nil {
		tok, ok := authn.BearerToken(r)
		if !ok {
			return unauthenticated, nil
		}
		raw, err := a.Verifier.Verify(r.Context(), tok)
		if err != nil {
			return Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		}
		return principalFromClaims(raw)
	}
	if a.TrustPayloadHeader {
		return PrincipalFrom(r)
	}
	return unauthenticated, nil
}

// PrincipalFrom reads the caller from X-Jwt-Payload without verifying it.
// No header means an unauthenticated caller.
func PrincipalFrom(r *http.Request) (Principal, error) {
	h := r.Header.Get(PayloadHeader)
	if h == "" {
		return unauthenticated, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(h, "="))
	if err != nil {
		return Principal{}, ErrBadClaims
	}
	return principalFromClaims(raw)
}

func principalFromClaims(raw []byte) (Principal, error) {
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil || c.Sub == "" {
		return Principal{}, ErrBadClaims
	}
	p := Principal{ID: c.Sub, Roles: c.Roles}
	switch {
	case c.Kind == "agent":
		p.AuthType, p.OnBehalfOf, p.AgentRev = event.AuthAgent, c.ActOnBehalf, c.AgentRev
	case c.Kind == "workload":
		p.AuthType = event.AuthWorkload
	case c.Anonymous:
		p.AuthType = event.AuthAnonymous
	default:
		p.AuthType = event.AuthUser
	}
	return p, nil
}
