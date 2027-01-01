// Package auth is the Auth API: it signs short-lived project-scoped JWTs,
// publishes their keys as JWKS, and turns upstream credentials (an identity
// provider's ID token, a Kubernetes service account token, or another
// Flyerbase token) into Flyerbase tokens. See docs/auth-api.md.
package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-jose/go-jose/v4"
)

// Alg is the signing algorithm for every token the Auth API issues. ES256 is
// supported by Envoy's JWT filter and every mainstream JOSE library.
const Alg = jose.ES256

// KeySet holds the signing keys. The last key signs; every key is published
// in the JWKS, so tokens signed by a retired key still verify until that key
// is removed. Rotation is: add a new key file, restart, wait one token
// lifetime plus one refresh lifetime, remove the old file.
type KeySet struct {
	keys []jose.JSONWebKey // sorted by kid; last one signs
}

// LoadKeys reads every *.pem file in dir as an EC P-256 private key (PKCS#8
// or SEC 1). The file name without extension is the key id. Files are
// ordered by name, so name them by date, e.g. 2026-12-17.pem.
func LoadKeys(dir string) (*KeySet, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.pem"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("auth: no *.pem keys in %s", dir)
	}
	sort.Strings(files)
	ks := &KeySet{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		k, err := parseECKey(b)
		if err != nil {
			return nil, fmt.Errorf("auth: %s: %w", f, err)
		}
		kid := strings.TrimSuffix(filepath.Base(f), ".pem")
		ks.keys = append(ks.keys, jose.JSONWebKey{Key: k, KeyID: kid, Algorithm: string(Alg), Use: "sig"})
	}
	return ks, nil
}

// ParseKey is the set of one key that somebody has in memory, such as a Secret's.
func ParseKey(kid string, pem []byte) (*KeySet, error) {
	k, err := parseECKey(pem)
	if err != nil {
		return nil, fmt.Errorf("auth: key %s: %w", kid, err)
	}
	return &KeySet{keys: []jose.JSONWebKey{{Key: k, KeyID: kid, Algorithm: string(Alg), Use: "sig"}}}, nil
}

func parseECKey(b []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("not PEM")
	}
	if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
		return checkCurve(k)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an EC key")
	}
	return checkCurve(ec)
}

func checkCurve(k *ecdsa.PrivateKey) (*ecdsa.PrivateKey, error) {
	if k.Curve != elliptic.P256() {
		return nil, errors.New("key must be P-256 for ES256")
	}
	return k, nil
}

// EphemeralKeys makes a one-key set that lives only in memory. For tests and
// local development: every restart invalidates all tokens.
func EphemeralKeys(kid string) (*KeySet, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return &KeySet{keys: []jose.JSONWebKey{{Key: k, KeyID: kid, Algorithm: string(Alg), Use: "sig"}}}, nil
}

func (ks *KeySet) signing() jose.JSONWebKey { return ks.keys[len(ks.keys)-1] }

// Public returns the JWKS document with the public half of every key.
func (ks *KeySet) Public() jose.JSONWebKeySet {
	var out jose.JSONWebKeySet
	for _, k := range ks.keys {
		out.Keys = append(out.Keys, k.Public())
	}
	return out
}

// Signer returns a JWS signer using the newest key.
func (ks *KeySet) Signer() (jose.Signer, error) {
	return jose.NewSigner(jose.SigningKey{Algorithm: Alg, Key: ks.signing()},
		(&jose.SignerOptions{}).WithType("JWT"))
}
