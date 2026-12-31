package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Upstream is an external token issuer the Auth API trusts: an identity
// provider (Keycloak realm, Ory, any OIDC provider) for users, or a
// Kubernetes cluster's service account issuer for workloads and agents.
type Upstream struct {
	// Issuer is the exact iss value.
	Issuer string `json:"issuer"`
	// Audience the token must carry: the client id for an IdP, the
	// projected token audience for service accounts.
	Audience string `json:"audience"`
	// JWKSURL is optional; without it, OIDC discovery under Issuer is used.
	JWKSURL string `json:"jwksUrl,omitempty"`
	// Kind is "user" for identity providers, "workload" for service
	// account issuers, "deployer" for a CI service's identity tokens. A token is
	// only accepted where its kind fits.
	Kind string `json:"kind"`
	// CAFile and TokenFile are for an issuer that only serves its keys to
	// authenticated callers over a private CA, such as the cluster's own
	// API server (https://kubernetes.default.svc/openid/v1/jwks): the CA
	// bundle to trust and a bearer token file, read on each fetch.
	CAFile    string `json:"caFile,omitempty"`
	TokenFile string `json:"tokenFile,omitempty"`
	// PreserveSubject makes a user's first sign-in through this upstream
	// create the user under the token's sub instead of a new uid, so users
	// migrating from Firebase Auth keep their uid. Only for kind "user".
	PreserveSubject bool `json:"preserveSubject,omitempty"`
	// SignInProvider is what a user's token calls a sign-in through this upstream,
	// such as "oidc.acme". Only for kind "user"; see provider for the default.
	SignInProvider string `json:"signInProvider,omitempty"`
	// Federation is for an upstream with other providers behind it. Only for kind
	// "user".
	Federation *Federation `json:"federation,omitempty"`
}

// How a user signed in, in Firebase's words. An email link counts as a password
// there too.
const (
	providerAnonymous = "anonymous"
	providerPassword  = "password"
	providerPhone     = "phone"
	providerCustom    = "custom"
)

// provider is how somebody with this token signed in: what the config says, what
// Firebase said, Firebase's name of a well-known issuer, or the issuer itself.
func (u *Upstream) provider(c *UpstreamClaims) string {
	switch {
	case u.SignInProvider != "":
		return u.SignInProvider
	case c.Firebase != nil && c.Firebase.SignInProvider != "":
		return c.Firebase.SignInProvider
	case u.Issuer == "https://accounts.google.com":
		return "google.com"
	case u.Issuer == "https://appleid.apple.com":
		return "apple.com"
	}
	return u.Issuer
}

// UpstreamClaims is what the Auth API reads from upstream tokens.
type UpstreamClaims struct {
	jwt.Claims
	Email         string `json:"email,omitempty"`
	EmailVerified bool   `json:"email_verified,omitempty"`
	Name          string `json:"name,omitempty"`
	// Firebase is set on Firebase Auth ID tokens.
	Firebase *FirebaseClaims `json:"firebase,omitempty"`
	// Kubernetes is set on projected service account tokens.
	Kubernetes *KubernetesClaims `json:"kubernetes.io,omitempty"`

	// all are the token's claims as they are.
	all map[string]json.RawMessage
}

// FirebaseClaims is the firebase claim of a Firebase Auth ID token.
type FirebaseClaims struct {
	SignInProvider string `json:"sign_in_provider,omitempty"`
	// Tenant is there, whatever it holds, on a token of somebody in an Identity
	// Platform tenant.
	Tenant json.RawMessage `json:"tenant,omitempty"`
	// Identities are who the user is at each provider, and SignInAttributes what a
	// SAML or OIDC provider said at this sign-in.
	Identities       map[string]json.RawMessage `json:"identities,omitempty"`
	SignInAttributes map[string]json.RawMessage `json:"sign_in_attributes,omitempty"`
}

// Anonymous reports a Firebase anonymous sign-in.
func (c *UpstreamClaims) Anonymous() bool {
	return c.Firebase != nil && c.Firebase.SignInProvider == "anonymous"
}

// Verifier checks upstream tokens against their issuers' JWKS, fetched lazily
// and refreshed when an unknown key id shows up (at most once a minute) or they are old.
type Verifier struct {
	Upstreams []Upstream
	Client    *http.Client
	Now       func() time.Time

	mu    sync.Mutex
	cache map[string]*jwksEntry
}

type jwksEntry struct {
	set     jose.JSONWebKeySet
	fetched time.Time
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify checks raw against the upstream named by its iss claim and returns
// the upstream and the verified claims.
func (v *Verifier) Verify(ctx context.Context, raw, kind string) (*Upstream, *UpstreamClaims, error) {
	tok, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256, jose.ES256, jose.PS256, jose.EdDSA})
	if err != nil || len(tok.Headers) != 1 {
		return nil, nil, ErrInvalidToken
	}
	// Read iss without verifying, only to pick the key set.
	var peek jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&peek); err != nil {
		return nil, nil, ErrInvalidToken
	}
	var up *Upstream
	// One issuer may be listed once for each client whose tokens it signs:
	// take the entry for this token's audience, checked below.
	for i := range v.Upstreams {
		u := &v.Upstreams[i]
		if u.Issuer == peek.Issuer && u.Kind == kind && (up == nil || peek.Audience.Contains(u.Audience)) {
			up = u
		}
	}
	if up == nil {
		return nil, nil, fmt.Errorf("%w: untrusted issuer %q", ErrInvalidToken, peek.Issuer)
	}
	key, err := v.key(ctx, up, tok.Headers[0].KeyID)
	if err != nil {
		return nil, nil, err
	}
	var c UpstreamClaims
	if err := tok.Claims(key.Key, &c, &c.all); err != nil {
		return nil, nil, ErrInvalidToken
	}
	if err := c.ValidateWithLeeway(jwt.Expected{Issuer: up.Issuer, AnyAudience: jwt.Audience{up.Audience}, Time: v.now()}, 30*time.Second); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	if c.Subject == "" {
		return nil, nil, ErrInvalidToken
	}
	// A tenant's people are others than the project's own, though a uid can be in
	// both. Links and uids here are of the project's own.
	if c.Firebase != nil && c.Firebase.Tenant != nil {
		return nil, nil, fmt.Errorf("%w: people of a Firebase tenant can't sign in here", ErrInvalidToken)
	}
	return up, &c, nil
}

// jwksAge is how long an issuer's keys are good without asking for them again: a key that
// it withdrew, since somebody stole it, ends here too.
const jwksAge = 10 * time.Minute

func (v *Verifier) key(ctx context.Context, up *Upstream, kid string) (jose.JSONWebKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cache == nil {
		v.cache = map[string]*jwksEntry{}
	}
	e := v.cache[up.Issuer]
	if e != nil {
		if ks := e.set.Key(kid); len(ks) > 0 && v.now().Sub(e.fetched) < jwksAge {
			return ks[0], nil
		} else if len(ks) == 0 && v.now().Sub(e.fetched) < time.Minute {
			return jose.JSONWebKey{}, ErrInvalidToken
		}
	}
	set, err := v.fetch(ctx, up)
	if err != nil && e != nil && len(e.set.Key(kid)) > 0 {
		// An issuer that is away for a while must not stop people who have its token.
		slog.WarnContext(ctx, "an issuer's keys can't be fetched, so its old ones stay for now", "issuer", up.Issuer, "err", err)
		e.fetched = v.now().Add(time.Minute - jwksAge) // ask again in a minute
		return e.set.Key(kid)[0], nil
	}
	if err != nil {
		return jose.JSONWebKey{}, fmt.Errorf("jwks for %s: %w", up.Issuer, err)
	}
	v.cache[up.Issuer] = &jwksEntry{set: set, fetched: v.now()}
	if ks := set.Key(kid); len(ks) > 0 {
		return ks[0], nil
	}
	return jose.JSONWebKey{}, ErrInvalidToken
}

func (v *Verifier) fetch(ctx context.Context, up *Upstream) (jose.JSONWebKeySet, error) {
	var set jose.JSONWebKeySet
	u := up.JWKSURL
	if u == "" {
		var disc struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := v.getJSON(ctx, up, strings.TrimSuffix(up.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
			return set, err
		}
		if disc.JWKSURI == "" {
			return set, fmt.Errorf("discovery has no jwks_uri")
		}
		u = disc.JWKSURI
	}
	err := v.getJSON(ctx, up, u, &set)
	return set, err
}

func (v *Verifier) getJSON(ctx context.Context, up *Upstream, url string, out any) error {
	c := v.Client
	if c == nil {
		c = &http.Client{Timeout: 5 * time.Second}
	}
	if up.CAFile != "" {
		pem, err := os.ReadFile(up.CAFile)
		if err != nil {
			return err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("%s: no certificates", up.CAFile)
		}
		c = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if up.TokenFile != "" {
		tok, err := os.ReadFile(up.TokenFile)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(out)
}
