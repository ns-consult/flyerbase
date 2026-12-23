// Package siteauthtest is a fake OpenID Connect issuer for tests of pages
// that use siteauth: it signs every authorization in as whichever email the
// test chose, so a test can walk the whole browser flow.
package siteauthtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Issuer is a fake OpenID Connect issuer.
type Issuer struct {
	URL      string
	ClientID string

	mu sync.Mutex
	// Email and Verified are what the next ID token says.
	email    string
	verified bool
	// BadNonce makes the next token carry the wrong nonce.
	badNonce bool
	codes    map[string]string // code -> nonce
	signer   jose.Signer
	jwks     jose.JSONWebKeySet
}

// New starts an issuer for clientID.
func New(t *testing.T, clientID string) *Issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	iss := &Issuer{ClientID: clientID, codes: map[string]string{}, signer: signer,
		jwks: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "ES256", Use: "sig"}}}}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	iss.URL = srv.URL
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": iss.URL, "authorization_endpoint": iss.URL + "/authorize",
			"token_endpoint": iss.URL + "/token", "jwks_uri": iss.URL + "/jwks"})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(iss.jwks) })
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("client_id") != iss.ClientID || q.Get("code_challenge_method") != "S256" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		code := rand.Text()
		iss.mu.Lock()
		iss.codes[code] = q.Get("nonce")
		iss.mu.Unlock()
		back, _ := url.Parse(q.Get("redirect_uri"))
		bq := back.Query()
		bq.Set("code", code)
		bq.Set("state", q.Get("state"))
		back.RawQuery = bq.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		iss.mu.Lock()
		nonce, ok := iss.codes[r.PostForm.Get("code")]
		delete(iss.codes, r.PostForm.Get("code"))
		email, verified, bad := iss.email, iss.verified, iss.badNonce
		iss.mu.Unlock()
		if !ok || r.PostForm.Get("code_verifier") == "" {
			http.Error(w, "invalid_grant", http.StatusBadRequest)
			return
		}
		if bad {
			nonce = "wrong"
		}
		now := time.Now()
		raw, err := jwt.Signed(iss.signer).Claims(jwt.Claims{Issuer: iss.URL, Subject: "user-1", Audience: jwt.Audience{iss.ClientID},
			IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(5 * time.Minute))}).
			Claims(map[string]any{"email": email, "email_verified": verified, "nonce": nonce}).Serialize()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": raw, "token_type": "Bearer"})
	})
	return iss
}

// As makes the next sign-in come back as email.
func (i *Issuer) As(email string, verified bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.email, i.verified, i.badNonce = email, verified, false
}

// BreakNonce makes the next sign-in's token carry the wrong nonce.
func (i *Issuer) BreakNonce() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.badNonce = true
}

// SignIn walks a browser through pageURL/auth/login and back, and returns
// the browser (its cookie jar holds any session) and the callback's status.
func SignIn(t *testing.T, pageURL string) (*http.Client, int) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	res, err := c.Get(pageURL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	// Redirects end at the page ("/") on success, or at the callback's
	// own answer otherwise.
	return c, res.StatusCode
}
