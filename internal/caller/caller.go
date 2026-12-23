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
	"time"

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
	// Live, if set, overrides the token's roles with the user's current
	// ones and refuses disabled users (see ApplyLive).
	Live LiveDirectory
	// AppCheck, if set, verifies a Firebase App Check token in the
	// X-Firebase-AppCheck header and puts its app id in Principal.App. A
	// bad App Check token is refused like a bad bearer token. A missing
	// one is refused only with RequireAppCheck (Firebase's "enforce").
	AppCheck        AppCheckVerifier
	RequireAppCheck bool
}

// AppCheckVerifier checks a Firebase App Check token and returns its app id.
type AppCheckVerifier interface {
	VerifyApp(ctx context.Context, token string) (appID string, err error)
}

// ErrAppCheckRequired means App Check is enforced and the request had no
// App Check token.
var ErrAppCheckRequired = fmt.Errorf("%w: App Check token required", ErrUnauthenticated)

// Principal is the caller, as the gateway verified it.
type Principal struct {
	AuthType event.AuthType
	ID       string
	// UID is the user id as the app knows it: the Firebase uid for a
	// Firebase ID token (which differs from ID only for users the Auth API
	// linked without preserveSubject), otherwise ID.
	UID string
	// Token is the verified token's claims as Firestore Security Rules see
	// them (request.auth.token): the whole payload of a Firebase ID token,
	// or the custom claims of a Flyerbase token. Nil when there are none.
	Token map[string]any
	// App is the Firebase app id an App Check token proved, or "".
	App        string
	Roles      []string
	OnBehalfOf string
	AgentRev   string
	// FunctionRev is the revision of a workload that is a function, as
	// the Auth API resolved it from the pod its service account token
	// names. It is stamped on every event the workload writes.
	FunctionRev string
	// Delegation, set only for agents. OnBehalfRoles are the roles of the
	// user in OnBehalfOf as the Auth API saw them when it issued the token;
	// Scopes is the delegated scope; Hops is how many agents deep the chain is.
	OnBehalfRoles []string
	Scopes        []string
	Hops          int
}

// Delegated reports whether the principal is an agent acting for a user.
func (p Principal) Delegated() bool {
	return p.AuthType == event.AuthAgent && p.OnBehalfOf != ""
}

// Person is who is ultimately answerable for the call: a signed-in user,
// or the user an agent acts for. Empty for anonymous users, workloads,
// the system and agents acting for no one. Independence checks (nobody
// verifies or locks their own work, or their own agent's) compare it.
func (p Principal) Person() string {
	switch {
	case p.AuthType == event.AuthUser:
		return p.ID
	case p.Delegated():
		return p.OnBehalfOf
	}
	return ""
}

// SamePerson reports whether a and b answer to one person. Two principals
// with no person are not the same person: compare agents for those.
func SamePerson(a, b Principal) bool {
	return a.Person() != "" && a.Person() == b.Person()
}

// User is the principal the agent acts for, as a rules engine entity. It is
// only meaningful when Delegated is true.
func (p Principal) User() rules.Ref {
	return userRef(p.OnBehalfOf, p.OnBehalfRoles, true)
}

func userRef(id string, roles []string, verified bool) rules.Ref {
	return rules.Ref{Type: "User", ID: id, Properties: map[string]any{
		"roles": toAny(roles), "emailVerified": verified,
	}}
}

// withAuth adds the properties translated Firestore rules read:
// uid (request.auth.uid) and token (request.auth.token). Rulesets that do
// not declare them never see them.
func (p Principal) withAuth(r rules.Ref) rules.Ref {
	uid := p.UID
	if uid == "" {
		uid = p.ID
	}
	r.Properties["uid"] = uid
	tok := p.Token
	if tok == nil {
		tok = map[string]any{}
	}
	r.Properties["token"] = tok
	r.Properties["app"] = p.App
	return r
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// Ref is the principal as a rules engine entity.
func (p Principal) Ref() rules.Ref {
	switch p.AuthType {
	case event.AuthUser, event.AuthAnonymous:
		return p.withAuth(userRef(p.ID, p.Roles, p.AuthType == event.AuthUser))
	case event.AuthAgent:
		// Rulesets that know agents declare the attributes they use; the
		// engine drops the rest. See docs/rules.md, "Agents".
		props := map[string]any{
			"roles": toAny(p.Roles), "scopes": toAny(p.Scopes),
			"hops": p.Hops, "revision": p.AgentRev,
		}
		if p.OnBehalfOf != "" {
			props["onBehalfOf"] = p.OnBehalfOf
		}
		return rules.Ref{Type: "Agent", ID: p.ID, Properties: props}
	case event.AuthWorkload:
		return rules.Ref{Type: "Workload", ID: p.ID, Properties: map[string]any{"roles": toAny(p.Roles)}}
	}
	return rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{"app": p.App}}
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
	OboRoles    []string `json:"obo_roles,omitempty"`
	Scope       string   `json:"scope,omitempty"` // space separated
	Hops        int      `json:"hops,omitempty"`
	Kind        string   `json:"kind,omitempty"` // "user" (default), "agent" or "workload"
	FunctionRev string   `json:"function_revision,omitempty"`
	// Custom claims of a Flyerbase token; Token and FirebaseUID are set
	// by authn.FirebaseVerifier.
	Custom      map[string]any `json:"claims,omitempty"`
	Token       map[string]any `json:"token,omitempty"`
	FirebaseUID string         `json:"firebase_uid,omitempty"`
}

var unauthenticated = Principal{AuthType: event.AuthUnauthenticated}

// Principal reads the caller from the request. A request with no
// credentials is an unauthenticated caller; a bad token is an error.
func (a Authenticator) Principal(r *http.Request) (Principal, error) {
	p, err := a.principal(r)
	if err != nil || a.AppCheck == nil {
		return p, err
	}
	tok := strings.TrimSpace(r.Header.Get(authn.AppCheckHeader))
	if tok == "" {
		if a.RequireAppCheck {
			return Principal{}, ErrAppCheckRequired
		}
		return p, nil
	}
	app, err := a.AppCheck.VerifyApp(r.Context(), tok)
	if err != nil {
		return Principal{}, fmt.Errorf("%w: app check: %w", ErrUnauthenticated, err)
	}
	p.App = app
	return p, nil
}

func (a Authenticator) principal(r *http.Request) (Principal, error) {
	if a.Verifier != nil {
		tok, ok := authn.BearerToken(r)
		if !ok {
			return unauthenticated, nil
		}
		raw, err := a.Verifier.Verify(r.Context(), tok)
		if err != nil {
			return Principal{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		}
		return a.live(principalFromClaims(raw))
	}
	if a.TrustPayloadHeader {
		return a.live(PrincipalFrom(r))
	}
	return unauthenticated, nil
}

func (a Authenticator) live(p Principal, err error) (Principal, error) {
	if err != nil {
		return p, err
	}
	return ApplyLive(a.Live, p)
}

// ErrNoVerifier is returned for an in-band token when there is no way to
// verify it.
var ErrNoVerifier = errors.New("no token verifier configured")

// PrincipalFromToken reads the caller from a bearer token that arrived
// in-band, such as in a WebSocket message, where the edge never saw it. It
// also returns the token's expiry (zero if it has none). The token must be
// verified; only with TrustPayloadHeader and no Verifier, a test and local
// development mode, is it taken as an unverified base64url claims payload.
func (a Authenticator) PrincipalFromToken(ctx context.Context, token string) (Principal, time.Time, error) {
	var raw []byte
	switch {
	case a.Verifier != nil:
		r, err := a.Verifier.Verify(ctx, token)
		if err != nil {
			return Principal{}, time.Time{}, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
		}
		raw = r
	case a.TrustPayloadHeader:
		r, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(token, "="))
		if err != nil {
			return Principal{}, time.Time{}, ErrBadClaims
		}
		raw = r
	default:
		return Principal{}, time.Time{}, fmt.Errorf("%w: %w", ErrUnauthenticated, ErrNoVerifier)
	}
	p, err := a.live(principalFromClaims(raw))
	if err != nil {
		return p, time.Time{}, err
	}
	var exp struct {
		Exp float64 `json:"exp"`
	}
	_ = json.Unmarshal(raw, &exp)
	var at time.Time
	if exp.Exp > 0 {
		at = time.Unix(int64(exp.Exp), 0)
	}
	return p, at, nil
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
	case c.Kind == "agent" || c.Kind == "workload":
	case c.Token != nil:
		p.UID, p.Token = c.FirebaseUID, c.Token
	default:
		p.Token = c.Custom
	}
	switch {
	case c.Kind == "agent":
		p.AuthType, p.OnBehalfOf, p.AgentRev = event.AuthAgent, c.ActOnBehalf, c.AgentRev
		p.OnBehalfRoles, p.Scopes, p.Hops = c.OboRoles, strings.Fields(c.Scope), c.Hops
	case c.Kind == "workload":
		p.AuthType, p.FunctionRev = event.AuthWorkload, c.FunctionRev
	case c.Anonymous:
		p.AuthType = event.AuthAnonymous
	default:
		p.AuthType = event.AuthUser
	}
	return p, nil
}
