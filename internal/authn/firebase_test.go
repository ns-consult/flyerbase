package authn

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type rsaSigner struct {
	kid string
	key *rsa.PrivateKey
}

func newRSASigner(t *testing.T, kid string) rsaSigner {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return rsaSigner{kid, k}
}

func (s rsaSigner) jwk() map[string]string {
	return map[string]string{
		"kty": "RSA", "kid": s.kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(s.key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(s.key.E)).Bytes()),
	}
}

func (s rsaSigner) sign(t *testing.T, alg string, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": s.kid, "typ": "JWT"})
	p, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func keySet(t *testing.T, keys ...map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fbClaims(over map[string]any) map[string]any {
	c := map[string]any{
		"iss": "https://securetoken.google.com/acme-app", "aud": "acme-app",
		"sub": "fbUid", "user_id": "fbUid", "auth_time": now.Add(-time.Hour).Unix(),
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(59 * time.Minute).Unix(),
		"email": "a@example.com", "email_verified": true,
		"firebase": map[string]any{"sign_in_provider": "google.com", "identities": map[string]any{}},
		"roles":    []string{"editor"}, "plan": "pro",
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

type mapResolver map[string]string

func (m mapResolver) Resolve(_ context.Context, issuer, sub string) (string, error) {
	if issuer != "https://securetoken.google.com/acme-app" {
		return "", errors.New("wrong issuer")
	}
	if uid, ok := m[sub]; ok {
		return uid, nil
	}
	return sub, nil
}

func TestFirebaseVerifier(t *testing.T) {
	good := newRSASigner(t, "g1")
	srv := keySet(t, good.jwk(), newSigner(t, "ec1").jwk())
	v := &FirebaseVerifier{Project: "acme-app", JWKSURL: srv.URL, Subjects: mapResolver{"linkedFb": "u-42"}}
	v.inner().Now = func() time.Time { return now }
	ctx := context.Background()

	raw, err := v.Verify(ctx, good.sign(t, "RS256", fbClaims(nil)))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Sub         string         `json:"sub"`
		Anonymous   bool           `json:"anonymous"`
		Roles       []string       `json:"roles"`
		Claims      map[string]any `json:"claims"`
		Token       map[string]any `json:"token"`
		FirebaseUID string         `json:"firebase_uid"`
		Kind        string         `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Sub != "fbUid" || out.FirebaseUID != "fbUid" || out.Anonymous || len(out.Roles) != 1 || out.Roles[0] != "editor" {
		t.Fatalf("claims %s", raw)
	}
	if out.Claims["plan"] != "pro" || out.Claims["email"] != nil || out.Token["email"] != "a@example.com" {
		t.Fatalf("custom claims %v, token %v", out.Claims, out.Token)
	}

	raw, err = v.Verify(ctx, good.sign(t, "RS256", fbClaims(map[string]any{"sub": "linkedFb", "kind": "agent",
		"firebase": map[string]any{"sign_in_provider": "anonymous"}})))
	if err != nil {
		t.Fatal(err)
	}
	out.Kind = ""
	_ = json.Unmarshal(raw, &out)
	if out.Sub != "u-42" || out.FirebaseUID != "linkedFb" || !out.Anonymous || out.Kind != "" {
		t.Fatalf("linked anonymous claims %s", raw)
	}

	other := newRSASigner(t, "g1") // same kid, different key
	for name, tok := range map[string]string{
		"other key":         other.sign(t, "RS256", fbClaims(nil)),
		"es256":             newSigner(t, "ec1").sign(t, "ES256", fbClaims(nil)),
		"wrong project aud": good.sign(t, "RS256", fbClaims(map[string]any{"aud": "other-app"})),
		"wrong issuer":      good.sign(t, "RS256", fbClaims(map[string]any{"iss": "https://securetoken.google.com/other-app"})),
		"expired":           good.sign(t, "RS256", fbClaims(map[string]any{"exp": now.Add(-time.Minute).Unix()})),
		"iat in future":     good.sign(t, "RS256", fbClaims(map[string]any{"iat": now.Add(time.Hour).Unix()})),
		"no iat":            good.sign(t, "RS256", fbClaims(map[string]any{"iat": nil})),
		"auth_time future":  good.sign(t, "RS256", fbClaims(map[string]any{"auth_time": now.Add(time.Hour).Unix()})),
		"no auth_time":      good.sign(t, "RS256", fbClaims(map[string]any{"auth_time": nil})),
		"empty sub":         good.sign(t, "RS256", fbClaims(map[string]any{"sub": ""})),
		"long sub":          good.sign(t, "RS256", fbClaims(map[string]any{"sub": strings.Repeat("x", 129)})),
		"tenant":            good.sign(t, "RS256", fbClaims(map[string]any{"firebase": map[string]any{"tenant": "t1"}})),
		"unknown kid":       newRSASigner(t, "g2").sign(t, "RS256", fbClaims(nil)),
	} {
		if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestRSAKeysMustBeStrong(t *testing.T) {
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	s := rsaSigner{"w1", weak}
	v := &FirebaseVerifier{Project: "acme-app", JWKSURL: keySet(t, s.jwk()).URL}
	v.inner().Now = func() time.Time { return now }
	if _, err := v.Verify(context.Background(), s.sign(t, "RS256", fbClaims(nil))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("1024-bit key accepted: %v", err)
	}
}

func TestByIssuerRoutesTokens(t *testing.T) {
	ec, rs := newSigner(t, "k1"), newRSASigner(t, "g1")
	fb := &Verifier{Issuer: iss, Audience: "fb-demo-dev", JWKSURL: keySet(t, ec.jwk()).URL, Now: func() time.Time { return now }}
	fire := &FirebaseVerifier{Project: "acme-app", JWKSURL: keySet(t, rs.jwk()).URL}
	fire.inner().Now = func() time.Time { return now }
	v := Accept(fb, fire)
	ctx := context.Background()
	if _, err := v.Verify(ctx, ec.sign(t, "ES256", claims(nil))); err != nil {
		t.Fatalf("Flyerbase token: %v", err)
	}
	if _, err := v.Verify(ctx, rs.sign(t, "RS256", fbClaims(nil))); err != nil {
		t.Fatalf("Firebase token: %v", err)
	}
	// A Firebase-signed token claiming the Flyerbase issuer goes to the
	// Flyerbase verifier, which refuses its algorithm and key.
	if _, err := v.Verify(ctx, rs.sign(t, "RS256", claims(nil))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("RS256 token with the Flyerbase issuer: %v", err)
	}
	if _, err := v.Verify(ctx, ec.sign(t, "ES256", claims(map[string]any{"iss": "https://elsewhere"}))); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown issuer: %v", err)
	}
	if Accept(fb, nil) != any(fb) {
		t.Fatal("Accept without Firebase should be the Flyerbase verifier")
	}
}
