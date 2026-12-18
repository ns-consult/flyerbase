package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// The cluster's API server serves its service account keys only over its
// own CA and only to callers with a bearer token.
func TestUpstreamWithCAAndBearerToken(t *testing.T) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &k.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	}))
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	tokenFile := filepath.Join(dir, "token")
	_ = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	_ = os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600)

	const iss = "https://kubernetes.default.svc.cluster.local"
	s, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: k, KeyID: "k1"}}, nil)
	now := time.Now()
	raw, err := jwt.Signed(s).Claims(jwt.Claims{Issuer: iss, Subject: sa3, Audience: jwt.Audience{"flyerbase-auth"},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Minute))}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	up := auth.Upstream{Issuer: iss, Audience: "flyerbase-auth", Kind: auth.KindWorkload, JWKSURL: srv.URL + "/openid/v1/jwks"}

	// Without the CA, TLS fails; without the token, the server refuses.
	if _, _, err := (&auth.Verifier{Upstreams: []auth.Upstream{up}}).Verify(context.Background(), raw, auth.KindWorkload); err == nil {
		t.Fatal("verified without trusting the CA")
	}
	up.CAFile = ca
	if _, _, err := (&auth.Verifier{Upstreams: []auth.Upstream{up}}).Verify(context.Background(), raw, auth.KindWorkload); err == nil {
		t.Fatal("verified without a bearer token")
	}
	up.TokenFile = tokenFile
	_, c, err := (&auth.Verifier{Upstreams: []auth.Upstream{up}}).Verify(context.Background(), raw, auth.KindWorkload)
	if err != nil || c.Subject != sa3 {
		t.Fatalf("verify: %v %+v", err, c)
	}
}
