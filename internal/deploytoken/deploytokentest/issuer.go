// Package deploytokentest makes deploy tokens for tests.
package deploytokentest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Issuer signs tokens as the Auth API does.
type Issuer struct {
	t   *testing.T
	key *ecdsa.PrivateKey
	// URL is the issuer's, with its keys.
	URL string
}

// NewIssuer starts one.
func NewIssuer(t *testing.T) Issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"EC","crv":"P-256","alg":"ES256","use":"sig","kid":"k","x":%q,"y":%q}]}`, b64(pub[1:33]), b64(pub[33:]))
	}))
	t.Cleanup(srv.Close)
	return Issuer{t, key, srv.URL}
}

// Token is a token of the credential "shop-ci", used by "run 7", for a minute.
func (i Issuer) Token(aud, kind string, allow ...string) string {
	i.t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"iss": i.URL, "aud": aud, "sub": "shop-ci", "kind": kind, "by": "run 7", "allow": allow,
		"exp": time.Now().Add(time.Minute).Unix()})
	signed := b64([]byte(`{"alg":"ES256","kid":"k"}`)) + "." + b64(claims)
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, i.key, sum[:])
	if err != nil {
		i.t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + b64(sig)
}
