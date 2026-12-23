// Package authn verifies the access tokens the Auth API issues: ES256 JWTs
// with a kid, checked against the issuer's JWKS, the issuer, the audience
// and the expiry. It also verifies Firebase Auth ID tokens (RS256, see
// Firebase) so apps that keep Firebase Auth can call Flyerbase directly.
//
// The gateway verifies the same token first. Services verify again so that
// nothing behind the gateway trusts a header a caller could set.
package authn

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrInvalid is returned for any token that fails verification.
var ErrInvalid = errors.New("invalid token")

// Verifier checks tokens from one issuer for one audience.
type Verifier struct {
	Issuer   string
	Audience string
	// Alg is the one signing algorithm accepted: "ES256" (the default,
	// P-256 keys) or "RS256" (RSA keys of at least 2048 bits).
	Alg string
	// JWKSURL defaults to {Issuer}/.well-known/jwks.json.
	JWKSURL string
	// Client defaults to a client with a 5 s timeout.
	Client *http.Client
	// CacheFor is how long a fetched key set is used. Default 5 minutes.
	// An unknown kid triggers a refetch at most every MinRefetch (10 s).
	CacheFor   time.Duration
	MinRefetch time.Duration
	// Leeway allowed on exp and nbf. Default 30 s.
	Leeway time.Duration
	Now    func() time.Time

	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

func (v *Verifier) alg() string {
	if v.Alg == "" {
		return "ES256"
	}
	return v.Alg
}

// Verify checks the compact JWS and returns its raw JSON payload.
func (v *Verifier) Verify(ctx context.Context, token string) (json.RawMessage, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: not a compact JWS", ErrInvalid)
	}
	var hdr struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
	}
	if err := decodeJSON(parts[0], &hdr); err != nil {
		return nil, err
	}
	if hdr.Alg != v.alg() {
		return nil, fmt.Errorf("%w: alg %q", ErrInvalid, hdr.Alg)
	}
	if len(hdr.Crit) > 0 {
		return nil, fmt.Errorf("%w: unsupported crit header", ErrInvalid)
	}
	key, err := v.key(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: bad signature encoding", ErrInvalid)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !verifySig(key, digest[:], sig) {
		return nil, fmt.Errorf("%w: signature", ErrInvalid)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: payload encoding", ErrInvalid)
	}
	if err := v.checkClaims(payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func verifySig(key crypto.PublicKey, digest, sig []byte) bool {
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		if len(sig) != 64 {
			return false
		}
		r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(k, digest, r, s)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, digest, sig) == nil
	}
	return false
}

type registered struct {
	Iss string          `json:"iss"`
	Sub string          `json:"sub"`
	Aud json.RawMessage `json:"aud"`
	Exp *float64        `json:"exp"`
	Nbf *float64        `json:"nbf"`
}

func (v *Verifier) checkClaims(payload []byte) error {
	var c registered
	if err := json.Unmarshal(payload, &c); err != nil {
		return fmt.Errorf("%w: payload json", ErrInvalid)
	}
	if c.Iss != v.Issuer {
		return fmt.Errorf("%w: issuer %q", ErrInvalid, c.Iss)
	}
	var auds []string
	var one string
	if json.Unmarshal(c.Aud, &one) == nil {
		auds = []string{one}
	} else if json.Unmarshal(c.Aud, &auds) != nil {
		return fmt.Errorf("%w: aud", ErrInvalid)
	}
	if !slices.Contains(auds, v.Audience) {
		return fmt.Errorf("%w: audience %v", ErrInvalid, auds)
	}
	now := v.now()
	leeway := v.Leeway
	if leeway == 0 {
		leeway = 30 * time.Second
	}
	if c.Exp == nil || now.After(unix(*c.Exp).Add(leeway)) {
		return fmt.Errorf("%w: expired", ErrInvalid)
	}
	if c.Nbf != nil && now.Add(leeway).Before(unix(*c.Nbf)) {
		return fmt.Errorf("%w: not yet valid", ErrInvalid)
	}
	if c.Sub == "" {
		return fmt.Errorf("%w: no sub", ErrInvalid)
	}
	return nil
}

func (v *Verifier) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	cacheFor, minRefetch := v.CacheFor, v.MinRefetch
	if cacheFor == 0 {
		cacheFor = 5 * time.Minute
	}
	if minRefetch == 0 {
		minRefetch = 10 * time.Second
	}
	age := v.now().Sub(v.fetched)
	k, ok := v.keys[kid]
	if ok && age < cacheFor {
		return k, nil
	}
	if v.keys == nil || age >= cacheFor || age >= minRefetch {
		keys, err := v.fetch(ctx)
		if err != nil {
			if ok { // keep serving a known key through a JWKS outage
				return k, nil
			}
			return nil, err
		}
		v.keys, v.fetched = keys, v.now()
	}
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("%w: unknown kid %q", ErrInvalid, kid)
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
	Alg string `json:"alg"`
}

func (v *Verifier) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	url := v.JWKSURL
	if url == "" {
		url = strings.TrimRight(v.Issuer, "/") + "/.well-known/jwks.json"
	}
	client := v.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks: %s", resp.Status)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	alg := v.alg()
	for _, k := range set.Keys {
		if (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != alg) {
			continue
		}
		var pub crypto.PublicKey
		var err error
		switch {
		case alg == "ES256" && k.Kty == "EC" && k.Crv == "P-256":
			pub, err = ecKey(k)
		case alg == "RS256" && k.Kty == "RSA":
			pub, err = rsaKey(k)
		default:
			continue
		}
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	return keys, nil
}

func rsaKey(k jwk) (*rsa.PublicKey, error) {
	n, err := base64.RawURLEncoding.DecodeString(k.N)
	if err != nil || len(n) < 256 { // at least 2048 bits
		return nil, ErrInvalid
	}
	e, err := base64.RawURLEncoding.DecodeString(k.E)
	if err != nil || len(e) == 0 || len(e) > 4 {
		return nil, ErrInvalid
	}
	exp := int(new(big.Int).SetBytes(e).Int64())
	if exp < 3 || exp%2 == 0 {
		return nil, ErrInvalid
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exp}, nil
}

func ecKey(k jwk) (*ecdsa.PublicKey, error) {
	x, err := base64.RawURLEncoding.DecodeString(k.X)
	if err != nil || len(x) != 32 {
		return nil, ErrInvalid
	}
	y, err := base64.RawURLEncoding.DecodeString(k.Y)
	if err != nil || len(y) != 32 {
		return nil, ErrInvalid
	}
	uncompressed := append(append([]byte{4}, x...), y...)
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
}

func decodeJSON(seg string, v any) error {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return fmt.Errorf("%w: header encoding", ErrInvalid)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%w: header json", ErrInvalid)
	}
	return nil
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func unix(f float64) time.Time { return time.Unix(int64(f), 0) }

// BearerToken returns the token from an Authorization: Bearer header.
func BearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	t := strings.TrimSpace(h[7:])
	return t, t != ""
}
