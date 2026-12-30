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
	"maps"
	"net/http"
	"slices"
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
	// Shared verifies tokens of the project environments this one shares
	// collections with (ADR-0019). A token that Verifier refuses, but whose
	// issuer and audience one of these names, becomes a shared principal.
	Shared []SharedVerifier
}

// SharedVerifier verifies the tokens of one grantee project environment.
type SharedVerifier struct {
	Project, Env     string
	Issuer, Audience string
	Verifier         TokenVerifier
}

// Origin is the project environment a shared principal comes from.
type Origin struct {
	Project, Env string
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
	// or for a Flyerbase token the custom claims with the same facts by the same
	// names (firebaseToken). Nil when there are none.
	Token map[string]any
	// EmailVerified says whether the user, or the one that an agent acts for, was
	// shown to have their email address. Nil for a token that doesn't say, from
	// before tokens did, which counts as yes for a user who isn't anonymous.
	EmailVerified *bool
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
	// SignIn is, for a person's own agent, the id of its sign-in (auth.AgentSignIn).
	SignIn string
	// AuthTime is when the user signed in, or for an agent the user it acts for. An
	// agent's token that doesn't say so counts from when it was issued. Zero if unknown.
	AuthTime time.Time
	// Shared is set for a caller from another project environment that a
	// share admitted. Its ID is {project}/{env}/{kind}/{sub}, so it never
	// equals one of this project's ids, and it has no roles, token claims
	// or delegation here.
	Shared *Origin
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
	r := userRef(p.OnBehalfOf, p.OnBehalfRoles, p.verified())
	// request.auth.uid of translated Firestore rules is the user's. The
	// agent's claims are not the user's, so the user gets no token.
	r.Properties["uid"] = p.OnBehalfOf
	return r
}

func (p Principal) verified() bool { return p.EmailVerified == nil || *p.EmailVerified }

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

// SharedType is the rules engine entity type of a shared principal.
const SharedType = "SharedPrincipal"

// Ref is the principal as a rules engine entity.
func (p Principal) Ref() rules.Ref {
	if p.Shared != nil {
		return rules.Ref{Type: SharedType, ID: p.ID, Properties: map[string]any{
			"project": p.Shared.Project, "env": p.Shared.Env, "kind": string(p.AuthType),
		}}
	}
	switch p.AuthType {
	case event.AuthUser, event.AuthAnonymous:
		return p.withAuth(userRef(p.ID, p.Roles, p.AuthType == event.AuthUser && p.verified()))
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
	SignIn      string   `json:"sid,omitempty"`
	// When the user signed in: the second, and exactly.
	AuthTime    float64 `json:"auth_time,omitempty"`
	AuthTimeNS  int64   `json:"auth_time_ns,omitempty"`
	IssuedAt    float64 `json:"iat,omitempty"`
	Kind        string  `json:"kind,omitempty"` // "user" (default), "agent" or "workload"
	FunctionRev string  `json:"function_revision,omitempty"`
	// What a Flyerbase token says of its user, or of the one an agent acts for.
	Email          string `json:"email,omitempty"`
	EmailVerified  *bool  `json:"email_verified,omitempty"`
	Name           string `json:"name,omitempty"`
	PhoneNumber    string `json:"phone_number,omitempty"`
	SignInProvider string `json:"sign_in_provider,omitempty"`
	// The rest of the sign-in: who they are at the provider and what it said of them.
	SignInSub        string         `json:"sign_in_sub,omitempty"`
	SignInAttributes map[string]any `json:"sign_in_attributes,omitempty"`
	OboVerified      *bool          `json:"obo_email_verified,omitempty"`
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
	p, _, err := a.PrincipalExpires(r)
	return p, err
}

// PrincipalExpires is Principal that also returns when the caller's token
// expires: zero for a caller without a token, or a token without exp.
// Connections that outlive the request, such as realtime listeners, end
// then.
func (a Authenticator) PrincipalExpires(r *http.Request) (Principal, time.Time, error) {
	p, exp, err := a.principal(r)
	if err != nil || a.AppCheck == nil {
		return p, exp, err
	}
	tok := strings.TrimSpace(r.Header.Get(authn.AppCheckHeader))
	if tok == "" {
		if a.RequireAppCheck {
			return Principal{}, time.Time{}, ErrAppCheckRequired
		}
		return p, exp, nil
	}
	app, err := a.AppCheck.VerifyApp(r.Context(), tok)
	if err != nil {
		return Principal{}, time.Time{}, fmt.Errorf("%w: app check: %w", ErrUnauthenticated, err)
	}
	p.App = app
	return p, exp, nil
}

func (a Authenticator) principal(r *http.Request) (Principal, time.Time, error) {
	if a.Verifier != nil {
		tok, ok := authn.BearerToken(r)
		if !ok {
			return unauthenticated, time.Time{}, nil
		}
		p, raw, err := a.verify(r.Context(), tok)
		if err != nil {
			return p, time.Time{}, err
		}
		return p, expiry(raw), nil
	}
	if a.TrustPayloadHeader {
		h := r.Header.Get(PayloadHeader)
		p, err := a.live(PrincipalFrom(r))
		if err != nil || h == "" {
			return p, time.Time{}, err
		}
		raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimRight(h, "="))
		return p, expiry(raw), nil
	}
	return unauthenticated, time.Time{}, nil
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
		p, r, err := a.verify(ctx, token)
		if err != nil {
			return Principal{}, time.Time{}, err
		}
		return p, expiry(r), nil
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
	return p, expiry(raw), nil
}

func expiry(raw []byte) time.Time {
	var exp struct {
		Exp float64 `json:"exp"`
	}
	_ = json.Unmarshal(raw, &exp)
	if exp.Exp > 0 {
		return time.Unix(int64(exp.Exp), 0)
	}
	return time.Time{}
}

// verify checks a bearer token with Verifier, then with the shared verifier
// whose issuer and audience the token names, and returns the principal and
// the verified payload.
func (a Authenticator) verify(ctx context.Context, tok string) (Principal, []byte, error) {
	raw, err := a.Verifier.Verify(ctx, tok)
	if err == nil {
		p, err := a.live(principalFromClaims(raw))
		return p, raw, err
	}
	sv, ok := a.sharedFor(tok)
	if !ok {
		return Principal{}, nil, fmt.Errorf("%w: %w", ErrUnauthenticated, err)
	}
	raw, err = sv.Verifier.Verify(ctx, tok)
	if err != nil {
		return Principal{}, nil, fmt.Errorf("%w: %s/%s: %w", ErrUnauthenticated, sv.Project, sv.Env, err)
	}
	p, err := principalFromClaims(raw)
	if err != nil {
		return Principal{}, nil, err
	}
	return sharedPrincipal(p, Origin{Project: sv.Project, Env: sv.Env}), raw, nil
}

// sharedFor picks the shared verifier for a token by its unverified iss and
// aud. The pick only chooses which keys to check the signature with.
func (a Authenticator) sharedFor(tok string) (SharedVerifier, bool) {
	if len(a.Shared) == 0 {
		return SharedVerifier{}, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return SharedVerifier{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return SharedVerifier{}, false
	}
	var c struct {
		Iss string          `json:"iss"`
		Aud json.RawMessage `json:"aud"`
	}
	if json.Unmarshal(b, &c) != nil {
		return SharedVerifier{}, false
	}
	var auds []string
	var one string
	if json.Unmarshal(c.Aud, &one) == nil {
		auds = []string{one}
	} else if json.Unmarshal(c.Aud, &auds) != nil {
		return SharedVerifier{}, false
	}
	for _, sv := range a.Shared {
		if sv.Issuer == c.Iss && slices.Contains(auds, sv.Audience) {
			return sv, true
		}
	}
	return SharedVerifier{}, false
}

// sharedPrincipal turns a grantee's caller into a principal of this
// project: a prefixed id, and nothing that means something only in the
// grantee's project (roles, custom claims, delegation, function revision).
func sharedPrincipal(p Principal, o Origin) Principal {
	id := o.Project + "/" + o.Env + "/" + string(p.AuthType) + "/" + p.ID
	return Principal{AuthType: p.AuthType, ID: id, UID: id, Hops: p.Hops, Shared: &o}
}

// Kind is the share principal kind of the caller: its auth type.
func (p Principal) Kind() string { return string(p.AuthType) }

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

func (c *Claims) authTime() time.Time {
	switch {
	case c.AuthTimeNS > 0:
		return time.Unix(0, c.AuthTimeNS)
	case c.AuthTime > 0:
		return time.Unix(int64(c.AuthTime), 0)
	case c.Kind == "agent" && c.IssuedAt > 0:
		return time.Unix(int64(c.IssuedAt), 0)
	}
	return time.Time{}
}

// firebaseToken is what a Firebase ID token would hold for the user of this
// Flyerbase token: the custom claims at the top, and beside them what Firebase puts
// there. A custom claim doesn't hide what the user record says. A token from before
// the record was in it has only the custom claims.
func (c *Claims) firebaseToken() map[string]any {
	if c.EmailVerified == nil {
		return c.Custom
	}
	t := make(map[string]any, len(c.Custom)+8)
	maps.Copy(t, c.Custom)
	t["sub"], t["user_id"] = c.Sub, c.Sub
	if c.Email != "" {
		t["email"], t["email_verified"] = c.Email, *c.EmailVerified
	}
	if c.Name != "" {
		t["name"] = c.Name
	}
	if c.PhoneNumber != "" {
		t["phone_number"] = c.PhoneNumber
	}
	if c.AuthTime > 0 {
		t["auth_time"] = int64(c.AuthTime)
	}
	if c.SignInProvider != "" {
		fb := map[string]any{"sign_in_provider": c.SignInProvider}
		if c.SignInSub != "" {
			fb["identities"] = map[string]any{c.SignInProvider: []any{c.SignInSub}}
		}
		if len(c.SignInAttributes) > 0 {
			fb["sign_in_attributes"] = c.SignInAttributes
		}
		t["firebase"] = fb
	}
	return t
}

func principalFromClaims(raw []byte) (Principal, error) {
	var c Claims
	if err := event.Unmarshal(raw, &c); err != nil || c.Sub == "" {
		return Principal{}, ErrBadClaims
	}
	p := Principal{ID: c.Sub, Roles: c.Roles, AuthTime: c.authTime()}
	switch {
	case c.Kind == "agent":
		p.EmailVerified = c.OboVerified
	case c.Kind == "workload":
	case c.Token != nil:
		p.UID, p.Token = c.FirebaseUID, c.Token
		verified, _ := c.Token["email_verified"].(bool)
		p.EmailVerified = &verified
	default:
		p.Token, p.EmailVerified = c.firebaseToken(), c.EmailVerified
	}
	switch {
	case c.Kind == "agent":
		p.AuthType, p.OnBehalfOf, p.AgentRev = event.AuthAgent, c.ActOnBehalf, c.AgentRev
		p.OnBehalfRoles, p.Scopes, p.Hops = c.OboRoles, strings.Fields(c.Scope), c.Hops
		p.SignIn = c.SignIn
	case c.Kind == "workload":
		p.AuthType, p.FunctionRev = event.AuthWorkload, c.FunctionRev
	case c.Anonymous:
		p.AuthType = event.AuthAnonymous
	default:
		p.AuthType = event.AuthUser
	}
	return p, nil
}
