package auth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/event"
)

// TokenTypeClientAgent is the requested token type for a client agent's
// token: an agent a person runs themselves (Claude Code, Codex, Gemini
// CLI), acting for that person.
const TokenTypeClientAgent = "urn:flyerbase:params:oauth:token-type:client-agent"

// ClientPrefix starts every client agent's sub: client:{name}:{uid}.
const ClientPrefix = "client:"

// UndeclaredModel is a client agent's revision when its person declared no
// model, since every agent event names a revision.
const UndeclaredModel = "undeclared"

// DefaultClientScope is a client agent's scope when its config names none.
const DefaultClientScope = "desk"

// Client is a kind of agent people run on their own machines and
// subscriptions, such as claude-code. It has no workload: the person signs
// it in with their own token, and every token it gets acts for that person.
type Client struct {
	// Name is the client's id, such as claude-code. Letters, digits and -.
	Name string `json:"name"`
	// Scopes is the grant every token of this client is narrowed to.
	// Default ["desk"].
	Scopes []string `json:"scopes,omitempty"`
	// Roles are the client agent's own roles, as seen by rules.
	Roles []string `json:"roles,omitempty"`
	// Models, if set, are the models a person may declare for it.
	Models []string `json:"models,omitempty"`
}

func (c Client) scopes() []string {
	if len(c.Scopes) == 0 {
		return []string{DefaultClientScope}
	}
	return c.Scopes
}

var clientName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// declaredModel is what a person may put in model: no spaces or control
// characters, so it reads safely in rules and audit logs.
var declaredModel = regexp.MustCompile(`^[A-Za-z0-9._/@:+-]{1,100}$`)

func (c *Config) clientFor(name string) *Client {
	for i := range c.Clients {
		if c.Clients[i].Name == name {
			return &c.Clients[i]
		}
	}
	return nil
}

// ClientSubject is the sub of a person's client agent. It is per person, so
// rules, audit and independence checks never mix two people's agents.
func ClientSubject(client, uid string) string { return ClientPrefix + client + ":" + uid }

// clientRefreshClaims is a client agent's refresh token. It names the
// person, not the agent, so a refresh re-reads the person.
type clientRefreshClaims struct {
	jwt.Claims
	Typ    string `json:"typ"`
	Client string `json:"client"`
	Model  string `json:"model,omitempty"`
	Scope  string `json:"scope"`
	// SignIn is the id of the sign-in that it is of (signins.go), which every refresh
	// keeps. A refresh token from before those were kept has none.
	SignIn     string `json:"sid,omitempty"`
	AuthTimeNS int64  `json:"auth_time_ns,omitempty"`
}

const typClientRefresh = "client-refresh"

// SignInClient signs a person's own agent in. subjectToken is the person's
// Flyerbase user token; the answer is a short-lived token for the agent,
// with the person in obo, and a refresh token the agent keeps, so the
// person signs in once. device is what the agent's machine calls itself, for the
// person to know the sign-in by, or "".
//
//   - sub is client:{client}:{uid}, kind agent, hops 1;
//   - scope = requested ∩ the client's grant (default the whole grant);
//   - agent_revision is the model the person declared. Flyerbase cannot
//     check it: it runs on the person's own subscription.
//
// Anonymous users can't connect agents: independence checks go by person,
// and anyone can make another anonymous person.
func (s *Service) SignInClient(ctx context.Context, subjectToken, client, model, device string, requested []string) (*Token, error) {
	parent, err := s.Issuer.Verify(subjectToken)
	if err != nil {
		return nil, err
	}
	if err := parent.errByServer(); err != nil {
		return nil, err
	}
	if parent.Kind != KindUser {
		return nil, fmt.Errorf("%w: only a person's own token can sign in a client agent", ErrForbidden)
	}
	if parent.Anonymous {
		return nil, fmt.Errorf("%w: sign in with an account before connecting an agent", ErrForbidden)
	}
	if err := s.Accounts.take(parent.Subject); err != nil {
		return nil, err
	}
	cl, err := s.client(client, model)
	if err != nil {
		return nil, err
	}
	allowed := cl.scopes()
	if len(requested) == 0 {
		requested = allowed
	}
	for _, r := range requested {
		if !slices.Contains(allowed, r) {
			return nil, fmt.Errorf("%w: scope %q is not in client %s's grant", ErrForbidden, r, client)
		}
	}
	u, err := s.Dir.Get(ctx, parent.Subject)
	if err != nil {
		return nil, err
	}
	if err := mayConnect(u); err != nil {
		return nil, err
	}
	authTime := claimAuthTime(parent)
	if revoked(u, authTime) {
		return nil, ErrInvalidToken
	}
	signIn, err := s.newSignIn(ctx, u.UID, cl.Name, model, device)
	if err != nil {
		return nil, err
	}
	return s.clientToken(u, cl, model, strings.Join(requested, " "), signIn, authTime)
}

func (s *Service) client(name, model string) (*Client, error) {
	if !clientName.MatchString(name) {
		return nil, fmt.Errorf("%w: client_id %q: lowercase letters, digits and -", ErrBadRequest, name)
	}
	cl := s.Config.clientFor(name)
	if cl == nil {
		return nil, fmt.Errorf("%w: %s is not a registered client", ErrForbidden, name)
	}
	if model != "" && !declaredModel.MatchString(model) {
		return nil, fmt.Errorf("%w: model %q: letters, digits and ._/@:+- only, at most 100", ErrBadRequest, model)
	}
	if len(cl.Models) > 0 && !slices.Contains(cl.Models, model) {
		return nil, fmt.Errorf("%w: model %q is not allowed for %s", ErrForbidden, model, name)
	}
	return cl, nil
}

// mayConnect refuses a user who can't have agents of their own.
func mayConnect(u *User) error {
	switch {
	case u.Disabled:
		return fmt.Errorf("%w: user disabled", ErrForbidden)
	case u.Anonymous:
		return fmt.Errorf("%w: sign in with an account before connecting an agent", ErrForbidden)
	}
	return nil
}

func (s *Service) clientToken(u *User, cl *Client, model, scope, signIn string, authTime time.Time) (*Token, error) {
	sub := ClientSubject(cl.Name, u.UID)
	c := Claims{
		Claims: jwt.Claims{Subject: sub}, Kind: KindAgent, Roles: cl.Roles,
		OnBehalfOf: u.UID, OnBehalfRoles: u.Roles, OnBehalfVerified: &u.EmailVerified, AgentRevision: cmp.Or(model, UndeclaredModel), Scope: scope, Hops: 1, SignIn: signIn,
	}
	c.signedInAt(authTime)
	tok, exp, err := s.Issuer.Mint(c)
	if err != nil {
		return nil, err
	}
	now := s.Issuer.now().Truncate(time.Second)
	signer, err := s.Issuer.Keys.Signer()
	if err != nil {
		return nil, err
	}
	rc := clientRefreshClaims{Claims: jwt.Claims{
		Issuer: s.Issuer.URL, Audience: jwt.Audience{s.Issuer.refreshAudience()}, Subject: u.UID,
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(s.Issuer.RefreshTTL)),
		ID: event.NewID(),
	}, Typ: typClientRefresh, Client: cl.Name, Model: model, Scope: scope, SignIn: signIn}
	if !authTime.IsZero() {
		rc.AuthTimeNS = authTime.UnixNano()
	}
	rt, err := jwt.Signed(signer).Claims(rc).Serialize()
	if err != nil {
		return nil, err
	}
	return s.response(tok, exp, rt, scope, sub), nil
}

// refreshClient mints a client agent's next token. The person is read
// again, and the client's current grant narrows the scope, so a disabled
// person, a removed client, a shrunk grant or an ended sign-in takes effect here.
func (s *Service) refreshClient(ctx context.Context, c *clientRefreshClaims, device string) (*Token, error) {
	cl, err := s.client(c.Client, c.Model)
	if err != nil {
		return nil, err
	}
	if err := s.Accounts.take(c.Subject); err != nil {
		return nil, err
	}
	scope := narrow(strings.Fields(c.Scope), cl.scopes())
	if len(scope) == 0 {
		return nil, fmt.Errorf("%w: no scope left for %s", ErrForbidden, c.Client)
	}
	u, err := s.Dir.Get(ctx, c.Subject)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if err := mayConnect(u); err != nil {
		return nil, err
	}
	var authTime time.Time
	switch {
	case c.AuthTimeNS > 0:
		authTime = time.Unix(0, c.AuthTimeNS).UTC()
	case c.IssuedAt != nil:
		authTime = c.IssuedAt.Time().UTC()
	}
	if revoked(u, authTime) {
		return nil, ErrInvalidToken
	}
	signIn, err := s.useSignIn(ctx, c, device)
	if err != nil {
		return nil, err
	}
	return s.clientToken(u, cl, c.Model, strings.Join(scope, " "), signIn, authTime)
}
