package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
)

// MinterRole lets a workload mint user tokens (MintToken) and nothing else of
// what AdminRole does. AdminRole includes it.
const MinterRole = "token-minter"

// MintRequest asks for a token of a user that a server names, as Firebase's
// custom tokens do.
type MintRequest struct {
	UID string `json:"uid"`
	// Claims are in this token only, over the user's own custom claims.
	Claims map[string]any `json:"claims"`
	// ExpiresIn is the token's lifetime in seconds: at most, and by
	// default, that of any ID token.
	ExpiresIn int `json:"expiresIn"`
	// Create makes a user record for a uid that never had one.
	Create bool `json:"create"`
}

// maxMintClaims is how long a token's claims may be as JSON, which is
// Firebase's limit for custom claims. Every request carries them.
const maxMintClaims = 1000

// reservedClaims can't be set for one token: the names that Firebase
// reserves, "firebase" among them, by which rules know a minted token.
var reservedClaims = []string{"acr", "amr", "at_hash", "aud", "auth_time", "azp", "cnf", "c_hash", "exp",
	"firebase", "iat", "iss", "jti", "nbf", "nonce", "sub"}

// MintToken gives a trusted workload a short-lived token of the user it
// names. The token has no refresh token, and can't be traded for a longer or
// wider one (see byServer).
func (s *Service) MintToken(ctx context.Context, caller *Claims, r MintRequest) (*Token, error) {
	if caller.Kind != KindWorkload || caller.OnBehalfOf != "" ||
		!slices.Contains(caller.Roles, MinterRole) && !slices.Contains(caller.Roles, AdminRole) {
		return nil, fmt.Errorf("%w: minting tokens needs a workload with the %s role", ErrForbidden, MinterRole)
	}
	if !validUID(r.UID) {
		return nil, fmt.Errorf("%w: uid needs 1 to 128 characters, and no /", ErrBadRequest)
	}
	for _, name := range slices.Sorted(maps.Keys(r.Claims)) {
		if slices.Contains(reservedClaims, name) {
			return nil, fmt.Errorf("%w: the claim name %q is reserved", ErrBadRequest, name)
		}
	}
	if b, err := json.Marshal(r.Claims); err != nil || len(b) > maxMintClaims {
		return nil, fmt.Errorf("%w: claims may be at most %d bytes of JSON", ErrBadRequest, maxMintClaims)
	}
	ttl := s.Issuer.TTL
	if r.ExpiresIn != 0 {
		if r.ExpiresIn < 0 || r.ExpiresIn > int(ttl.Seconds()) {
			return nil, fmt.Errorf("%w: expiresIn is 1 to %d seconds", ErrBadRequest, int(ttl.Seconds()))
		}
		ttl = time.Duration(r.ExpiresIn) * time.Second
	}
	u, err := s.Dir.Get(ctx, r.UID)
	if errors.Is(err, ErrNotFound) && r.Create {
		u = &User{UID: r.UID, CreatedAt: time.Now().UTC()}
		err = s.Dir.Create(ctx, u, s.origin(caller.AuthType(), caller.Subject))
		if errors.Is(err, errConcurrent) {
			// Somebody else made the record just now, or there was one: the
			// uid of a deleted user isn't given out again.
			u, err = s.Dir.Get(ctx, r.UID)
		}
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	now := s.Issuer.now()
	c := Claims{
		Claims: jwt.Claims{Subject: u.UID, Expiry: jwt.NewNumericDate(now.Add(ttl))},
		Kind:   KindUser, Anonymous: u.Anonymous, Roles: u.Roles, MintedBy: caller.Subject, Custom: map[string]any{},
	}
	maps.Copy(c.Custom, u.Custom)
	maps.Copy(c.Custom, r.Claims)
	c.Custom["firebase"] = map[string]any{"sign_in_provider": providerCustom}
	c.profile(u, providerCustom)
	c.signedInAt(now)
	tok, exp, err := s.Issuer.Mint(c)
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "auth: a server minted a user's token", "uid", u.UID, "by", caller.Subject, "expires", exp)
	return s.response(tok, exp, "", "", u.UID), nil
}

// errByServer refuses what only somebody who signed in themselves may do. A
// minted token is short-lived and may be narrowed by its claims, so it must
// not lead to a token that isn't, nor erase the account.
func (c *Claims) errByServer() error {
	if c.MintedBy == "" {
		return nil
	}
	return fmt.Errorf("%w: a token that a server minted can't do this", ErrForbidden)
}

func (s *Service) mintToken(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body MintRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields() // a misspelled limit must not be no limit
	if err := dec.Decode(&body); err != nil {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.MintToken(r.Context(), caller, body)
	if errors.Is(err, ErrNotFound) {
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
		return
	}
	s.write(w, t, err)
}
