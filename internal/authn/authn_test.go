package authn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type signer struct {
	kid string
	key *ecdsa.PrivateKey
}

func newSigner(t *testing.T, kid string) signer {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{kid, k}
}

func (s signer) jwk() map[string]string {
	b, _ := s.key.PublicKey.Bytes() // 0x04 || X || Y
	return map[string]string{
		"kty": "EC", "crv": "P-256", "kid": s.kid, "use": "sig", "alg": "ES256",
		"x": base64.RawURLEncoding.EncodeToString(b[1:33]),
		"y": base64.RawURLEncoding.EncodeToString(b[33:]),
	}
}

func (s signer) sign(t *testing.T, alg string, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": s.kid, "typ": "JWT"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(in))
	r, ss, err := ecdsa.Sign(rand.Reader, s.key, d[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	ss.FillBytes(sig[32:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

const iss = "http://flyerbase-auth:8080"

var now = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func claims(over map[string]any) map[string]any {
	c := map[string]any{
		"iss": iss, "aud": "fb-demo-dev", "sub": "alice", "kind": "user",
		"roles": []string{"editor"}, "exp": now.Add(10 * time.Minute).Unix(),
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

func TestVerify(t *testing.T) {
	good := newSigner(t, "k1")
	other := newSigner(t, "k1") // same kid, different key
	var fetches atomic.Int32
	var mu sync.Mutex
	keys := []map[string]string{good.jwk()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches.Add(1)
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	defer srv.Close()
	v := &Verifier{Issuer: iss, Audience: "fb-demo-dev", JWKSURL: srv.URL, Now: func() time.Time { return now }}

	cases := []struct {
		name  string
		token string
		ok    bool
	}{
		{"valid", good.sign(t, "ES256", claims(nil)), true},
		{"aud list", good.sign(t, "ES256", claims(map[string]any{"aud": []string{"x", "fb-demo-dev"}})), true},
		{"refresh token audience", good.sign(t, "ES256", claims(map[string]any{"aud": iss + "#refresh"})), false},
		{"other env", good.sign(t, "ES256", claims(map[string]any{"aud": "fb-demo-prod"})), false},
		{"wrong issuer", good.sign(t, "ES256", claims(map[string]any{"iss": "http://evil"})), false},
		{"expired", good.sign(t, "ES256", claims(map[string]any{"exp": now.Add(-time.Minute).Unix()})), false},
		{"within leeway", good.sign(t, "ES256", claims(map[string]any{"exp": now.Add(-10 * time.Second).Unix()})), true},
		{"no exp", good.sign(t, "ES256", claims(map[string]any{"exp": nil})), false},
		{"not yet valid", good.sign(t, "ES256", claims(map[string]any{"nbf": now.Add(time.Hour).Unix()})), false},
		{"no sub", good.sign(t, "ES256", claims(map[string]any{"sub": nil})), false},
		{"wrong key", other.sign(t, "ES256", claims(nil)), false},
		{"alg none", good.sign(t, "none", claims(nil)), false},
		{"garbage", "a.b", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), c.token)
			if c.ok && err != nil {
				t.Fatalf("want ok, got %v", err)
			}
			if !c.ok && !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("JWKS fetched %d times, want 1 (cached)", n)
	}

	// Key rotation: a new kid is picked up once MinRefetch has passed.
	rotated := newSigner(t, "k2")
	mu.Lock()
	keys = append(keys, rotated.jwk())
	mu.Unlock()
	tok := rotated.sign(t, "ES256", claims(nil))
	if _, err := v.Verify(context.Background(), tok); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown kid before MinRefetch: %v", err)
	}
	now = now.Add(11 * time.Second)
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
}

func TestBearerToken(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, ok := BearerToken(r); ok {
		t.Fatal("no header should give no token")
	}
	r.Header.Set("Authorization", "bearer abc")
	if tok, ok := BearerToken(r); !ok || tok != "abc" {
		t.Fatalf("got %q %v", tok, ok)
	}
}
