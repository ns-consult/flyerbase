package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
)

func writeKey(t *testing.T, dir, name string, curve elliptic.Curve) {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Rotation: the newest key signs, older keys stay in the JWKS so tokens they
// signed still verify.
func TestKeyRotation(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, dir, "2026-11-01.pem", elliptic.P256())
	old, err := LoadKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	is := &Issuer{URL: "https://a", Audience: "fb-a-dev", Keys: old, TTL: time.Minute}
	tok, _, err := is.Mint(Claims{Claims: jwt.Claims{Subject: "u1"}, Kind: KindUser})
	if err != nil {
		t.Fatal(err)
	}

	writeKey(t, dir, "2026-12-17.pem", elliptic.P256())
	is.Keys, err = LoadKeys(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(is.Keys.Public().Keys); n != 2 {
		t.Fatalf("jwks has %d keys, want 2", n)
	}
	if is.Keys.signing().KeyID != "2026-12-17" {
		t.Fatalf("signing with %s", is.Keys.signing().KeyID)
	}
	if _, err := is.Verify(tok); err != nil {
		t.Fatalf("token from the retired key no longer verifies: %v", err)
	}

	bad := t.TempDir()
	writeKey(t, bad, "k.pem", elliptic.P384())
	if _, err := LoadKeys(bad); err == nil {
		t.Fatal("accepted a P-384 key for ES256")
	}
	if _, err := LoadKeys(t.TempDir()); err == nil {
		t.Fatal("accepted an empty key directory")
	}
}

func TestNarrow(t *testing.T) {
	if got := narrow([]string{"a", "b"}, nil); len(got) != 2 {
		t.Fatal(got)
	}
	if got := narrow([]string{"a", "b"}, []string{"b", "c"}); len(got) != 1 || got[0] != "b" {
		t.Fatal(got)
	}
}
