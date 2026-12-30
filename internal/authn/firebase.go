package authn

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// FirebaseJWKSURL serves the public keys Firebase Auth signs ID tokens with.
const FirebaseJWKSURL = "https://www.googleapis.com/service_accounts/v1/jwk/securetoken@system.gserviceaccount.com"

// FirebaseIssuer is the iss of a Firebase ID token for a Firebase project.
func FirebaseIssuer(project string) string {
	return "https://securetoken.google.com/" + project
}

// SubjectResolver maps a Firebase uid to the Flyerbase uid of the same
// user: the user the Auth API linked to that identity, or the Firebase uid
// itself when there is no link yet (which is what preserveSubject creates).
type SubjectResolver interface {
	Resolve(ctx context.Context, issuer, sub string) (uid string, err error)
}

// FirebaseVerifier verifies Firebase Auth ID tokens for one Firebase
// project and returns them as Flyerbase claims, so that an app that keeps
// Firebase Auth gets the same principal as with a Flyerbase token for that
// user. The checks are the ones Firebase documents for verifying ID tokens
// without the Admin SDK: RS256 with a key from FirebaseJWKSURL, aud equal
// to the project id, iss equal to FirebaseIssuer, exp in the future, iat
// and auth_time in the past, and a non-empty sub of at most 128 characters.
//
// The returned claims are sub (the Flyerbase uid), anonymous (the
// sign-in provider was "anonymous"), roles (a "roles" custom claim that is
// a list of strings), claims (the other custom claims), exp, iss,
// firebase_uid (the sub as Firebase has it), and token (the whole verified payload, which is what
// Firestore Security Rules call request.auth.token). Live roles (caller.ApplyLive) then apply as for any user.
type FirebaseVerifier struct {
	Project string
	// JWKSURL defaults to FirebaseJWKSURL; tests point it at a local key.
	JWKSURL  string
	Subjects SubjectResolver
	// Tenants are the Identity Platform tenants of the project whose people
	// may come in. Somebody of a tenant is TenantUID(tenant, sub), never one
	// that Subjects knows. Everybody else's tenant is refused.
	Tenants []string
	// RequireTenant refuses the project's own people.
	RequireTenant bool

	once sync.Once
	v    *Verifier
}

// Firebase returns a verifier for ID tokens of a Firebase project.
func Firebase(project string) *FirebaseVerifier {
	return &FirebaseVerifier{Project: project}
}

// Issuer is the iss the verifier accepts.
func (f *FirebaseVerifier) Issuer() string { return FirebaseIssuer(f.Project) }

func (f *FirebaseVerifier) inner() *Verifier {
	f.once.Do(func() {
		url := f.JWKSURL
		if url == "" {
			url = FirebaseJWKSURL
		}
		f.v = &Verifier{Issuer: f.Issuer(), Audience: f.Project, JWKSURL: url, Alg: "RS256",
			// Google rotates these keys every few hours and publishes the
			// next one ahead; an unknown kid still refetches.
			CacheFor: time.Hour}
	})
	return f.v
}

// Firebase ID token claims that are not custom claims.
var firebaseReserved = map[string]bool{
	"iss": true, "aud": true, "auth_time": true, "user_id": true, "sub": true, "iat": true,
	"exp": true, "email": true, "email_verified": true, "phone_number": true, "name": true,
	"picture": true, "firebase": true, "nbf": true, "jti": true, "acr": true, "amr": true,
	"at_hash": true, "nonce": true, "azp": true, "c_hash": true, "cnf": true,
}

// Verify checks a Firebase ID token and returns Flyerbase claims for it.
func (f *FirebaseVerifier) Verify(ctx context.Context, token string) (json.RawMessage, error) {
	if f.Project == "" {
		return nil, fmt.Errorf("%w: no Firebase project configured", ErrInvalid)
	}
	v := f.inner()
	raw, err := v.Verify(ctx, token)
	if err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	var c struct {
		Sub      string   `json:"sub"`
		Exp      float64  `json:"exp"`
		Iat      *float64 `json:"iat"`
		AuthTime *float64 `json:"auth_time"`
		Firebase struct {
			SignInProvider string `json:"sign_in_provider"`
			Tenant         string `json:"tenant"`
		} `json:"firebase"`
	}
	if json.Unmarshal(raw, &all) != nil || json.Unmarshal(raw, &c) != nil {
		return nil, fmt.Errorf("%w: payload json", ErrInvalid)
	}
	if len(c.Sub) > 128 {
		return nil, fmt.Errorf("%w: sub longer than 128 characters", ErrInvalid)
	}
	future := v.now().Add(30 * time.Second)
	if c.Iat == nil || unix(*c.Iat).After(future) {
		return nil, fmt.Errorf("%w: iat in the future", ErrInvalid)
	}
	if c.AuthTime == nil || unix(*c.AuthTime).After(future) {
		return nil, fmt.Errorf("%w: auth_time in the future", ErrInvalid)
	}
	uid, err := f.uid(ctx, c.Firebase.Tenant, c.Sub)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"sub": uid, "iss": v.Issuer, "exp": c.Exp, "auth_time": *c.AuthTime, "firebase_uid": c.Sub,
		"anonymous": c.Firebase.SignInProvider == "anonymous",
		// What Firestore Security Rules see as request.auth.token.
		"token": all,
	}
	custom := map[string]json.RawMessage{}
	for k, val := range all {
		if !firebaseReserved[k] {
			custom[k] = val
		}
	}
	var roles []string
	if r, ok := custom["roles"]; ok && json.Unmarshal(r, &roles) == nil {
		out["roles"] = roles
	}
	if len(custom) > 0 {
		out["claims"] = custom
	}
	return json.Marshal(out)
}

// uid is the Flyerbase uid of the person that a token is of. The token's
// signature, project, issuer and times have to be right already.
func (f *FirebaseVerifier) uid(ctx context.Context, tenant, sub string) (string, error) {
	switch {
	case tenant != "" && len(f.Tenants) == 0:
		return "", fmt.Errorf("%w: multi-tenant Firebase tokens are not supported", ErrInvalid)
	case tenant != "" && !slices.Contains(f.Tenants, tenant):
		return "", fmt.Errorf("%w: Firebase tenant %q isn't one that may come in", ErrInvalid, tenant)
	case tenant != "":
		// The Auth API's links are of the project's own people.
		return TenantUID(tenant, sub), nil
	case f.RequireTenant:
		return "", fmt.Errorf("%w: a Firebase token without a tenant", ErrInvalid)
	}
	uid := sub
	if f.Subjects != nil {
		var err error
		if uid, err = f.Subjects.Resolve(ctx, f.Issuer(), sub); err != nil {
			return "", fmt.Errorf("resolve firebase uid: %w", err)
		}
	}
	for _, t := range f.Tenants {
		if strings.HasPrefix(uid, TenantUID(t, "")) {
			return "", fmt.Errorf("%w: uid reads like one of Firebase tenant %q", ErrInvalid, t)
		}
	}
	return uid, nil
}

// TenantUID is the Flyerbase uid of somebody in an Identity Platform tenant.
// Two tenants, and the project itself, can each have somebody with one
// Firebase uid. The tenant's name has no dot, so the first one ends it.
func TenantUID(tenant, sub string) string { return tenant + "." + sub }

// ByIssuer sends each token to the verifier for its (unverified) iss, so a
// service can accept Flyerbase tokens and Firebase ID tokens on one
// header. A token whose iss no verifier accepts is invalid.
type ByIssuer map[string]interface {
	Verify(ctx context.Context, token string) (json.RawMessage, error)
}

// Verify picks the verifier by iss and lets it check everything.
func (b ByIssuer) Verify(ctx context.Context, token string) (json.RawMessage, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: not a compact JWS", ErrInvalid)
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if err := decodeJSON(parts[1], &c); err != nil {
		return nil, err
	}
	v, ok := b[c.Iss]
	if !ok {
		return nil, fmt.Errorf("%w: issuer %q", ErrInvalid, c.Iss)
	}
	return v.Verify(ctx, token)
}

// Accept combines the Flyerbase token verifier with an optional Firebase
// ID token verifier. With no Firebase verifier it is fb itself.
func Accept(fb *Verifier, firebase *FirebaseVerifier) interface {
	Verify(ctx context.Context, token string) (json.RawMessage, error)
} {
	if firebase == nil {
		return fb
	}
	return ByIssuer{fb.Issuer: fb, firebase.Issuer(): firebase}
}
