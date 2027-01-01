package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Service implements the Auth API operations for one project environment.
type Service struct {
	Project  string
	Env      string
	Issuer   *Issuer
	Upstream *Verifier
	Dir      *Directory
	Hooks    *Hooks
	Config   *Config
	// Events, when set, enables event delegation (DelegateForEvent).
	Events EventLookup
	// Pods, when set, puts the function revision of the calling pod in
	// workload tokens (function_revision), which the APIs stamp on the
	// events the workload writes as functionrevision.
	Pods PodRevisions
	// EraseSelf, when set, serves DELETE /v1/users/me: it records a
	// request to erase uid and returns the request id (erasure.Ledger's
	// RequestSelf).
	EraseSelf func(ctx context.Context, uid string) (string, error)
	// RecentSignIn is how long after signing in a user may delete their
	// account (DELETE /v1/users/me), like Firebase's requires-recent-login.
	// A stolen ID token or refresh token alone then cannot erase anyone.
	// Zero means DefaultRecentSignIn.
	RecentSignIn time.Duration
	// Accounts, when set, bounds how often one account gets tokens by
	// signing in or refreshing.
	Accounts *AccountLimiter
	// Passwords, when set, lets people sign in with an address and a password.
	Passwords *Passwords
	// EmailLinks, when set, lets people sign in with a link sent by email.
	EmailLinks *EmailLinks
	// Phones, when set, lets people sign in with a code sent by text message.
	Phones *Phones
}

// DefaultRecentSignIn is RecentSignIn's default.
const DefaultRecentSignIn = 5 * time.Minute

// ErrLoginRequired is returned when an action needs a recent sign-in.
var ErrLoginRequired = errors.New("sign in again first")

// Token is what every sign-in and exchange returns. Field names follow
// RFC 6749 and RFC 8693 so OAuth client libraries can read it.
type Token struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int    `json:"expires_in"`
	RefreshToken    string `json:"refresh_token,omitempty"`
	Scope           string `json:"scope,omitempty"`
	UID             string `json:"uid"`
}

// Error kinds the HTTP layer maps to status codes.
var (
	ErrBadRequest = errors.New("bad request")
	ErrForbidden  = errors.New("forbidden")
)

const tokenTypeJWT = "urn:ietf:params:oauth:token-type:jwt"

func (s *Service) origin(at event.AuthType, id string) event.Origin {
	return event.Origin{AuthType: at, AuthID: id, Sensitivity: event.Confidential}
}

// SignInAnonymously creates an anonymous user and returns its tokens. Like
// Firebase, blocking hooks do not run for anonymous sign-in; they run when
// the account is upgraded.
func (s *Service) SignInAnonymously(ctx context.Context) (*Token, error) {
	if s.Config != nil && s.Config.NoAnonymous {
		return nil, fmt.Errorf("%w: anonymous sign-in is off", ErrNotOffered)
	}
	u := &User{UID: event.NewID(), Anonymous: true, CreatedAt: time.Now().UTC()}
	if err := s.Dir.Create(ctx, u, s.origin(event.AuthAnonymous, u.UID)); err != nil {
		return nil, err
	}
	return s.userToken(u, s.Issuer.now(), SignIn{Provider: providerAnonymous})
}

// SignIn exchanges an identity provider's ID token for Flyerbase tokens,
// creating the user on first sign-in.
func (s *Service) SignIn(ctx context.Context, idpToken string) (*Token, error) {
	return s.signIn(ctx, idpToken, "")
}

// signIn is SignIn by provider, or by the one that the token is of ("").
func (s *Service) signIn(ctx context.Context, idpToken, provider string) (*Token, error) {
	up, c, err := s.Upstream.Verify(ctx, idpToken, KindUser)
	if err != nil {
		return nil, err
	}
	in := up.signIn(c)
	if provider != "" {
		in = SignIn{Provider: provider}
	}
	link := ProviderLink{Issuer: up.Issuer, Subject: c.Subject}
	u, err := s.Dir.ByProvider(ctx, link)
	if errors.Is(err, ErrNotFound) && !up.PreserveSubject {
		// A server may have made them already, for whoever has this address.
		if waiting, werr := s.byAddress(ctx, c); werr != nil {
			return nil, werr
		} else if waiting != nil {
			u, err = s.join(ctx, waiting, link, c)
		}
	}
	switch {
	case errors.Is(err, ErrNotFound) && up.PreserveSubject:
		if u, err = s.createPreserved(ctx, c, link, &in); err != nil {
			return nil, err
		}
	case errors.Is(err, ErrNotFound):
		u = &User{UID: event.NewID(), Providers: []ProviderLink{link}, CreatedAt: time.Now().UTC()}
		u.learn(c, &link)
		res, herr := s.Hooks.Call(ctx, HookRequest{Hook: BeforeUserCreated, Project: s.Project, Env: s.Env, User: u, Provider: &link, SignIn: &in})
		if herr != nil {
			return nil, herr
		}
		res.applyTo(u)
		if err := s.Dir.Create(ctx, u, s.origin(event.AuthUser, u.UID)); err != nil {
			if !errors.Is(err, ErrAlreadyInUse) {
				return nil, err
			}
			// Lost a race with a concurrent first sign-in: use the winner.
			if u, err = s.Dir.ByProvider(ctx, link); err != nil {
				return nil, err
			}
		}
	case err != nil:
		return nil, err
	case up.PreserveSubject && u.Anonymous && !c.Anonymous():
		// Upgraded upstream, as Firebase does when an anonymous user links
		// a provider: same sub, no longer anonymous.
		if u, err = s.Dir.Upgrade(ctx, u.UID, c.Email, s.origin(event.AuthUser, u.UID)); err != nil {
			return nil, err
		}
	}
	return s.signedIn(ctx, u, &link, c, in)
}

// createPreserved creates a user under the upstream's sub, for an upstream
// with preserveSubject.
func (s *Service) createPreserved(ctx context.Context, c *UpstreamClaims, link ProviderLink, in *SignIn) (*User, error) {
	if !validUID(c.Subject) {
		return nil, fmt.Errorf("%w: sub %q can't be a uid (at most 128 characters, no /)", ErrBadRequest, c.Subject)
	}
	at := event.AuthUser
	if c.Anonymous() {
		at = event.AuthAnonymous
	}
	u := &User{UID: c.Subject, Anonymous: c.Anonymous(), Providers: []ProviderLink{link}, CreatedAt: time.Now().UTC()}
	u.learn(c, &link)
	res, err := s.Hooks.Call(ctx, HookRequest{Hook: BeforeUserCreated, Project: s.Project, Env: s.Env, User: u, Provider: &link, SignIn: in})
	if err != nil {
		return nil, err
	}
	res.applyTo(u)
	return s.Dir.CreateWithUID(ctx, u, s.origin(at, u.UID))
}

// Link upgrades the caller (an anonymous or signed-in user) by attaching an
// identity provider account. The uid does not change, so everything the
// anonymous user wrote stays theirs.
func (s *Service) Link(ctx context.Context, caller *Claims, idpToken string) (*Token, error) {
	if caller.Kind != KindUser {
		return nil, fmt.Errorf("%w: only users can link accounts", ErrForbidden)
	}
	if err := caller.errByServer(); err != nil {
		return nil, err
	}
	up, c, err := s.Upstream.Verify(ctx, idpToken, KindUser)
	if err != nil {
		return nil, err
	}
	in := up.signIn(c)
	link := ProviderLink{Issuer: up.Issuer, Subject: c.Subject}
	cur, err := s.Dir.Get(ctx, caller.Subject)
	if err != nil {
		return nil, err
	}
	if cur.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	if cur.Anonymous {
		res, herr := s.Hooks.Call(ctx, HookRequest{Hook: BeforeUserCreated, Project: s.Project, Env: s.Env, User: cur, Provider: &link, Upgrading: true, SignIn: &in})
		if herr != nil {
			return nil, herr
		}
		if res.changes() {
			if cur, err = s.Dir.applyHook(ctx, cur.UID, res, s.origin(event.AuthSystem, "auth")); err != nil {
				return nil, err
			}
		}
	}
	u, err := s.Dir.Link(ctx, cur.UID, link, c.Email, s.origin(caller.AuthType(), cur.UID))
	if err != nil {
		return nil, err
	}
	return s.signedIn(ctx, u, &link, c, in)
}

func (s *Service) signedIn(ctx context.Context, u *User, link *ProviderLink, c *UpstreamClaims, in SignIn) (*Token, error) {
	if u.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	if err := s.Accounts.take(u.UID); err != nil {
		return nil, err
	}
	if lu, err := s.Dir.Learn(ctx, u, c, link, s.origin(event.AuthUser, u.UID)); err == nil {
		u = lu
	} else {
		// No reason to keep them out: the next sign-in tells it again.
		slog.WarnContext(ctx, "auth: keep what the identity provider says of a user", "uid", u.UID, "err", err)
	}
	res, err := s.Hooks.Call(ctx, HookRequest{Hook: BeforeUserSignedIn, Project: s.Project, Env: s.Env, User: u, Provider: link, SignIn: &in})
	if err != nil {
		return nil, err
	}
	if res.changes() {
		if u, err = s.Dir.applyHook(ctx, u.UID, res, s.origin(event.AuthSystem, "auth")); err != nil {
			return nil, err
		}
		if u.Disabled {
			return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
		}
	}
	if res != nil {
		in.session = res.SessionClaims
	}
	now := s.Issuer.now()
	tok, err := s.userToken(u, now, in)
	if err != nil {
		return nil, err
	}
	if err := s.Dir.recordSignIn(ctx, u.UID, in, now, s.origin(event.AuthUser, u.UID)); err != nil {
		slog.WarnContext(ctx, "auth: a sign-in isn't written down", "uid", u.UID, "err", err)
	}
	return tok, nil
}

// Refresh mints a new ID token from a refresh token. The user record is read
// again, so deleted or disabled users and changed roles take effect here.
//
// A client agent's refresh token gets the client agent's next token.
func (s *Service) Refresh(ctx context.Context, refresh string) (*Token, error) {
	return s.refreshOn(ctx, refresh, "")
}

// refreshOn is Refresh for a client that says what its machine calls itself.
func (s *Service) refreshOn(ctx context.Context, refresh, device string) (*Token, error) {
	var rc clientRefreshClaims
	if err := s.Issuer.verify(refresh, s.Issuer.refreshAudience(), &rc, &rc.Claims); err != nil {
		return nil, err
	}
	if rc.Typ == typClientRefresh && rc.Subject != "" {
		return s.refreshClient(ctx, &rc, device)
	}
	uid, authTime, in, err := s.Issuer.verifyRefresh(refresh)
	if err != nil {
		return nil, err
	}
	if err := s.Accounts.take(uid); err != nil {
		return nil, err
	}
	u, err := s.Dir.Get(ctx, uid)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	if revoked(u, authTime) {
		return nil, ErrInvalidToken
	}
	return s.userToken(u, authTime, in)
}

func revoked(u *User, authTime time.Time) bool {
	return u.ValidSince != nil && (authTime.IsZero() || authTime.Before(*u.ValidSince))
}

func claimAuthTime(c *Claims) time.Time {
	switch {
	case c.AuthTimeNS > 0:
		return time.Unix(0, c.AuthTimeNS).UTC()
	case c.AuthTime != nil:
		return c.AuthTime.Time().UTC()
	default:
		return time.Time{}
	}
}

// userToken mints u's ID and refresh tokens for a sign-in at authTime.
func (s *Service) userToken(u *User, authTime time.Time, in SignIn) (*Token, error) {
	c := Claims{Claims: jwt.Claims{Subject: u.UID}, Kind: KindUser, Anonymous: u.Anonymous, Roles: u.Roles, Custom: u.Custom}
	in = in.forToken()
	c.profile(u, in.Provider)
	c.SignInSubject, c.SignInAttributes, c.SignInAttributesLeftOut = in.Subject, in.Attributes, in.leftOut
	if len(in.session) > 0 {
		c.Custom = maps.Clone(u.Custom)
		if c.Custom == nil {
			c.Custom = map[string]any{}
		}
		maps.Copy(c.Custom, in.session)
	}
	c.signedInAt(authTime)
	tok, exp, err := s.Issuer.Mint(c)
	if err != nil {
		return nil, err
	}
	rt, err := s.Issuer.mintRefresh(u.UID, authTime, in)
	if err != nil {
		return nil, err
	}
	return s.response(tok, exp, rt, "", u.UID), nil
}

func (s *Service) response(tok string, exp time.Time, refresh, scope, uid string) *Token {
	return &Token{
		AccessToken: tok, IssuedTokenType: tokenTypeJWT, TokenType: "Bearer",
		ExpiresIn: int(exp.Sub(s.Issuer.now()).Round(time.Second).Seconds()), RefreshToken: refresh, Scope: scope, UID: uid,
	}
}

// WorkloadToken exchanges a service account token for the workload's own
// token. An agent gets a token as itself, with its full grant and no user:
// enough to subscribe and read what its grant allows, not to act for anyone.
func (s *Service) WorkloadToken(ctx context.Context, saToken string) (*Token, error) {
	_, c, err := s.Upstream.Verify(ctx, saToken, KindWorkload)
	if err != nil {
		return nil, err
	}
	if a := s.Config.agentFor(c.Subject); a != nil {
		tok, exp, err := s.Issuer.Mint(Claims{
			Claims: jwt.Claims{Subject: a.Name}, Kind: KindAgent, Roles: a.Roles,
			AgentRevision: a.Revision, Scope: strings.Join(a.Scopes, " "),
		})
		if err != nil {
			return nil, err
		}
		return s.response(tok, exp, "", strings.Join(a.Scopes, " "), a.Name), nil
	}
	if w := s.Config.workloadFor(c.Subject); w != nil {
		rev, err := s.functionRevision(ctx, c)
		if err != nil {
			return nil, err
		}
		tok, exp, err := s.Issuer.Mint(Claims{Claims: jwt.Claims{Subject: w.Name}, Kind: KindWorkload, Roles: w.Roles,
			FunctionRevision: rev})
		if err != nil {
			return nil, err
		}
		return s.response(tok, exp, "", "", w.Name), nil
	}
	return nil, fmt.Errorf("%w: %s is not a registered agent or workload", ErrForbidden, c.Subject)
}

// Delegate issues an on-behalf-of token: the agent authenticated by
// actorToken acts for the subject of subjectToken, which is a user token or
// another agent's on-behalf-of token. Authority only narrows:
//
//   - scope = requested ∩ the subject token's scope ∩ the agent's grant;
//     asking for anything outside that is an error, not a silent drop;
//   - the token expires no later than the subject token;
//   - hops grows by one per agent and is capped;
//   - obo stays the original user through the whole chain, and act records
//     every agent in it.
func (s *Service) Delegate(ctx context.Context, subjectToken, actorToken string, requested []string) (*Token, error) {
	parent, err := s.Issuer.Verify(subjectToken)
	if err != nil {
		return nil, err
	}
	if err := parent.errByServer(); err != nil {
		return nil, err
	}
	_, ac, err := s.Upstream.Verify(ctx, actorToken, KindWorkload)
	if err != nil {
		return nil, err
	}
	agent := s.Config.agentFor(ac.Subject)
	if agent == nil {
		return nil, fmt.Errorf("%w: %s is not a registered agent", ErrForbidden, ac.Subject)
	}

	var c Claims
	switch {
	case parent.Kind == KindUser:
		c = Claims{OnBehalfOf: parent.Subject, OnBehalfRoles: parent.Roles, OnBehalfVerified: parent.EmailVerified, Hops: 1}
	case parent.Kind == KindAgent && parent.OnBehalfOf != "":
		c = Claims{
			OnBehalfOf: parent.OnBehalfOf, OnBehalfRoles: parent.OnBehalfRoles, OnBehalfVerified: parent.OnBehalfVerified, Hops: parent.Hops + 1, SignIn: parent.SignIn,
			Actor: &Actor{Sub: parent.Subject, Act: parent.Actor},
		}
	default:
		return nil, fmt.Errorf("%w: subject token must be a user token or an on-behalf-of token", ErrForbidden)
	}
	if limit := s.maxHops(); c.Hops > limit {
		return nil, fmt.Errorf("%w: delegation chain longer than %d", ErrForbidden, limit)
	}

	allowed := narrow(agent.Scopes, parent.Scopes())
	if len(requested) == 0 {
		requested = allowed
	}
	for _, r := range requested {
		if !slices.Contains(allowed, r) {
			return nil, fmt.Errorf("%w: scope %q exceeds the delegated authority", ErrForbidden, r)
		}
	}
	if len(requested) == 0 {
		return nil, fmt.Errorf("%w: no scope left to delegate", ErrForbidden)
	}

	c.Subject, c.Kind, c.Roles, c.AgentRevision = agent.Name, KindAgent, agent.Roles, agent.Revision
	c.Scope = strings.Join(requested, " ")
	c.Expiry = parent.Expiry
	at := claimAuthTime(parent)
	if at.IsZero() && parent.Kind == KindAgent && parent.IssuedAt != nil {
		at = parent.IssuedAt.Time() // from before agents' tokens said it
	}
	c.signedInAt(at)
	tok, exp, err := s.Issuer.Mint(c)
	if err != nil {
		return nil, err
	}
	return s.response(tok, exp, "", c.Scope, agent.Name), nil
}

func (s *Service) maxHops() int {
	if s.Config.MaxHops > 0 {
		return s.Config.MaxHops
	}
	return 4
}

// AdminRole lets a workload manage users, like Firebase's Admin SDK: set
// their roles and custom claims.
const AdminRole = "admin"

// SetUserClaims replaces a user's roles and custom claims (Firebase's
// setCustomUserClaims). Only a workload with the admin role may; the change
// shows in the user's next token, at the latest on refresh.
func (s *Service) SetUserClaims(ctx context.Context, caller *Claims, uid string, roles []string, custom map[string]any) (*User, error) {
	if !isAdmin(caller) {
		return nil, fmt.Errorf("%w: setting claims needs a workload with the %s role", ErrForbidden, AdminRole)
	}
	return s.Dir.SetClaims(ctx, uid, roles, custom, s.origin(caller.AuthType(), caller.Subject))
}

// SetUserDisabled disables or enables a user, like Firebase's
// updateUser({disabled}). Only an admin workload may. A disabled user
// cannot sign in or refresh, and services following the identity stream
// refuse their unexpired tokens.
func (s *Service) SetUserDisabled(ctx context.Context, caller *Claims, uid string, disabled bool) (*User, error) {
	if !isAdmin(caller) {
		return nil, fmt.Errorf("%w: disabling users needs a workload with the %s role", ErrForbidden, AdminRole)
	}
	return s.Dir.SetDisabled(ctx, uid, disabled, s.origin(caller.AuthType(), caller.Subject))
}

// SignOut invalidates all refresh tokens for a user issued from sign-ins before
// now, across all devices and connected client agents. A user may sign out
// themselves (uid empty or equal to their own Subject); an admin workload may
// sign out any user by uid.
func (s *Service) SignOut(ctx context.Context, caller *Claims, uid string) (string, time.Time, error) {
	var target string
	switch {
	case isAdmin(caller):
		if uid == "" {
			return "", time.Time{}, fmt.Errorf("%w: uid is required", ErrBadRequest)
		}
		target = uid
	case caller.Kind == KindUser && caller.Subject != "" && caller.OnBehalfOf == "" && caller.Actor == nil && caller.MintedBy == "":
		if uid != "" && uid != caller.Subject {
			return "", time.Time{}, fmt.Errorf("%w: signing out another user needs a workload with the %s role", ErrForbidden, AdminRole)
		}
		target = caller.Subject
	default:
		return "", time.Time{}, fmt.Errorf("%w: signing out requires the user's own token or an admin workload", ErrForbidden)
	}
	since, err := s.Dir.SignOut(ctx, target, s.Issuer.now, s.origin(caller.AuthType(), caller.Subject))
	if err != nil {
		return "", time.Time{}, err
	}
	return target, since, nil
}

func isAdmin(c *Claims) bool {
	return c.Kind == KindWorkload && slices.Contains(c.Roles, AdminRole) && c.OnBehalfOf == ""
}
