package auth

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Principal kinds, carried in the kind claim. The Data API maps them to
// event.AuthType.
const (
	KindUser     = "user"
	KindAgent    = "agent"
	KindWorkload = "workload"
)

// Claims is the payload of every Flyerbase ID token. The gateway forwards it
// to the APIs in X-Jwt-Payload; internal/dataapi.Claims reads a subset.
type Claims struct {
	jwt.Claims

	Kind      string   `json:"kind"`
	Anonymous bool     `json:"anonymous,omitempty"`
	Roles     []string `json:"roles,omitempty"`

	// What the user record says of a user, so that rules and servers have it as
	// they do in a Firebase ID token (profile). EmailVerified is always there in a
	// user's token, which tells it from one of before these were.
	Email         string `json:"email,omitempty"`
	EmailVerified *bool  `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	PhoneNumber   string `json:"phone_number,omitempty"`
	// SignInProvider is how the user signed in, in Firebase's words: anonymous,
	// password (an email link too), phone, custom (MintToken), google.com, or the
	// upstream's signInProvider. Refreshes keep it.
	SignInProvider string `json:"sign_in_provider,omitempty"`

	// SignInSubject and SignInAttributes are the rest of SignIn, which refreshes keep
	// too. SignInAttributesLeftOut says that they were too long for a token.
	SignInSubject           string                     `json:"sign_in_sub,omitempty"`
	SignInAttributes        map[string]json.RawMessage `json:"sign_in_attributes,omitempty"`
	SignInAttributesLeftOut bool                       `json:"sign_in_attributes_left_out,omitempty"`

	// AuthTime is when the user last signed in (OpenID Connect auth_time).
	// Refreshes keep it, so it says how fresh the sign-in is, not the
	// token. An agent's token has it of the user it acts for, so that services
	// refuse it once that user is signed out everywhere.
	AuthTime   *jwt.NumericDate `json:"auth_time,omitempty"`
	AuthTimeNS int64            `json:"auth_time_ns,omitempty"`

	// Delegation. Set only on agent tokens issued by token exchange.
	OnBehalfOf    string   `json:"obo,omitempty"`
	OnBehalfRoles []string `json:"obo_roles,omitempty"`
	// OnBehalfVerified is EmailVerified of the user that an agent acts for.
	OnBehalfVerified *bool  `json:"obo_email_verified,omitempty"`
	AgentRevision    string `json:"agent_revision,omitempty"`
	Scope            string `json:"scope,omitempty"` // space separated, RFC 8693
	Hops             int    `json:"hops,omitempty"`
	// SignIn is the sign-in of a person's own agent that the token is of (AgentSignIn).
	SignIn string `json:"sid,omitempty"`
	Actor  *Actor `json:"act,omitempty"`

	// FunctionRevision is set on workload tokens of a function: the
	// Knative revision of the pod the service account token was issued to.
	FunctionRevision string `json:"function_revision,omitempty"`

	// MintedBy is, on a user's token that a server asked for, the workload
	// that did (MintToken). Nobody signed in for it.
	MintedBy string `json:"minted_by,omitempty"`

	// Custom claims set by blocking hooks. Never trusted for authority by
	// the platform itself; rules may read them.
	Custom map[string]any `json:"claims,omitempty"`
}

// Actor is the RFC 8693 act claim: the previous holder in a delegation
// chain, nested back to the first agent.
type Actor struct {
	Sub string `json:"sub"`
	Act *Actor `json:"act,omitempty"`
}

// Scopes returns the scope claim as a set. nil means "not delegated": the
// token carries the full authority of its subject.
func (c *Claims) Scopes() []string {
	if c.Kind != KindAgent || c.OnBehalfOf == "" {
		return nil
	}
	return strings.Fields(c.Scope)
}

// AuthType maps the token to the envelope's authtype.
func (c *Claims) AuthType() event.AuthType {
	switch {
	case c.Kind == KindAgent:
		return event.AuthAgent
	case c.Kind == KindWorkload:
		return event.AuthWorkload
	case c.Anonymous:
		return event.AuthAnonymous
	default:
		return event.AuthUser
	}
}

// refreshClaims is the payload of a refresh token. It is signed with the
// same keys but has a different audience, so the gateway rejects it.
type refreshClaims struct {
	jwt.Claims
	Typ string `json:"typ"`
	// AuthTime is the sign-in the refresh token came from, passed on to
	// each ID token it mints. AuthTimeNS carries sub-second precision.
	AuthTime   *jwt.NumericDate `json:"auth_time,omitempty"`
	AuthTimeNS int64            `json:"auth_time_ns,omitempty"`
	// What Claims has of the sign-in is passed on like AuthTime. A refresh token from
	// before it was kept has none.
	SignInProvider          string                     `json:"sign_in_provider,omitempty"`
	SignInSubject           string                     `json:"sign_in_sub,omitempty"`
	SignInAttributes        map[string]json.RawMessage `json:"sign_in_attributes,omitempty"`
	SignInAttributesLeftOut bool                       `json:"sign_in_attributes_left_out,omitempty"`
	// SessionClaims are the claims of this sign-in only, which Claims has in Custom.
	SessionClaims map[string]any `json:"session_claims,omitempty"`
}

// The longest name and address that go into a token, in bytes. A longer one is in
// the user record only.
const (
	maxNameInToken    = 256
	maxAddressInToken = 320
)

// profile puts what the record says of u into c, for a sign-in by provider.
func (c *Claims) profile(u *User, provider string) {
	verified := u.EmailVerified && !u.Anonymous
	c.EmailVerified, c.SignInProvider = &verified, provider
	if len(u.Email) <= maxAddressInToken {
		c.Email = u.Email
	}
	if len(u.DisplayName) <= maxNameInToken {
		c.Name = u.DisplayName
	}
	for _, l := range u.Providers {
		if l.Issuer == phoneIssuer {
			c.PhoneNumber = l.Subject
			break
		}
	}
}

// Issuer signs tokens for one project environment.
type Issuer struct {
	URL        string // iss, e.g. https://auth.acme-dev.example
	Audience   string // aud, fb-{project}-{env}
	Keys       *KeySet
	TTL        time.Duration // ID token lifetime
	RefreshTTL time.Duration
	Now        func() time.Time
}

func (is *Issuer) now() time.Time {
	if is.Now != nil {
		return is.Now()
	}
	return time.Now()
}

func (is *Issuer) refreshAudience() string { return is.URL + "#refresh" }

// Mint signs c after filling iss, aud, iat, nbf, exp and jti. An exp already
// set on c is kept if it is earlier: delegated tokens never outlive their
// parent.
func (is *Issuer) Mint(c Claims) (string, time.Time, error) {
	now := is.now().Truncate(time.Second)
	exp := now.Add(is.TTL)
	if c.Expiry != nil && c.Expiry.Time().Before(exp) {
		exp = c.Expiry.Time()
	}
	c.Issuer, c.Audience = is.URL, jwt.Audience{is.Audience}
	c.IssuedAt, c.NotBefore, c.Expiry = jwt.NewNumericDate(now), jwt.NewNumericDate(now), jwt.NewNumericDate(exp)
	c.ID = event.NewID()
	s, err := is.Keys.Signer()
	if err != nil {
		return "", time.Time{}, err
	}
	tok, err := jwt.Signed(s).Claims(c).Serialize()
	return tok, exp, err
}

// MintRefresh signs a refresh token for a user who signs in now.
func (is *Issuer) MintRefresh(uid string) (string, error) {
	return is.mintRefresh(uid, is.now(), SignIn{})
}

// mintRefresh signs a refresh token for a user who signed in at authTime.
func (is *Issuer) mintRefresh(uid string, authTime time.Time, in SignIn) (string, error) {
	now := is.now().Truncate(time.Second)
	s, err := is.Keys.Signer()
	if err != nil {
		return "", err
	}
	rc := refreshClaims{Claims: jwt.Claims{
		Issuer: is.URL, Audience: jwt.Audience{is.refreshAudience()}, Subject: uid,
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(is.RefreshTTL)),
		ID: event.NewID(),
	}, Typ: "refresh", SignInProvider: in.Provider, SignInSubject: in.Subject,
		SignInAttributes: in.Attributes, SignInAttributesLeftOut: in.leftOut, SessionClaims: in.session}
	if !authTime.IsZero() {
		rc.AuthTime = jwt.NewNumericDate(authTime.Truncate(time.Second))
		rc.AuthTimeNS = authTime.UnixNano()
	}
	return jwt.Signed(s).Claims(rc).Serialize()
}

// signedInAt sets when the user signed in.
func (c *Claims) signedInAt(at time.Time) {
	if !at.IsZero() {
		c.AuthTime, c.AuthTimeNS = jwt.NewNumericDate(at.Truncate(time.Second)), at.UnixNano()
	}
}

// ErrInvalidToken is returned for any token that does not verify.
var ErrInvalidToken = errors.New("invalid token")

// Verify checks a Flyerbase ID token issued by this issuer.
func (is *Issuer) Verify(raw string) (*Claims, error) {
	var c Claims
	if err := is.verify(raw, is.Audience, &c, &c.Claims); err != nil {
		return nil, err
	}
	return &c, nil
}

// VerifyRefresh checks a refresh token and returns its user id.
func (is *Issuer) VerifyRefresh(raw string) (string, error) {
	uid, _, _, err := is.verifyRefresh(raw)
	return uid, err
}

// verifyRefresh checks a refresh token and returns its user id, sign-in
// time and the rest of the sign-in. A refresh token from before auth_time was kept has a zero time,
// which reads as a sign-in long ago.
func (is *Issuer) verifyRefresh(raw string) (uid string, authTime time.Time, in SignIn, err error) {
	var c refreshClaims
	if err := is.verify(raw, is.refreshAudience(), &c, &c.Claims); err != nil {
		return "", time.Time{}, SignIn{}, err
	}
	if c.Typ != "refresh" || c.Subject == "" {
		return "", time.Time{}, SignIn{}, ErrInvalidToken
	}
	var at time.Time
	switch {
	case c.AuthTimeNS > 0:
		at = time.Unix(0, c.AuthTimeNS).UTC()
	case c.AuthTime != nil:
		at = c.AuthTime.Time().UTC()
	}
	return c.Subject, at, SignIn{c.SignInProvider, c.SignInSubject, c.SignInAttributes, c.SignInAttributesLeftOut, c.SessionClaims}, nil
}

func (is *Issuer) verify(raw, aud string, out any, std *jwt.Claims) error {
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{Alg})
	if err != nil || len(tok.Headers) != 1 {
		return ErrInvalidToken
	}
	keys := is.Keys.Public()
	ks := keys.Key(tok.Headers[0].KeyID)
	if len(ks) == 0 {
		return ErrInvalidToken
	}
	if err := tok.Claims(ks[0].Key, out); err != nil {
		return ErrInvalidToken
	}
	if err := std.ValidateWithLeeway(jwt.Expected{Issuer: is.URL, AnyAudience: jwt.Audience{aud}, Time: is.now()}, 30*time.Second); err != nil {
		return ErrInvalidToken
	}
	return nil
}

// narrow returns want ∩ have. A nil have means unrestricted.
func narrow(want, have []string) []string {
	if have == nil {
		return want
	}
	var out []string
	for _, s := range want {
		if slices.Contains(have, s) {
			out = append(out, s)
		}
	}
	return out
}
