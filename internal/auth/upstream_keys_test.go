package auth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// A key that the issuer withdrew ends within minutes, and an issuer that is away changes nothing.
func TestKeysOfAnIssuerThatWithdrawsOne(t *testing.T) {
	iss := newFakeIssuer(t)
	away, keys, asked := false, []jose.JSONWebKey{{Key: &iss.key.PublicKey, KeyID: "rk1", Algorithm: "RS256", Use: "sig"}}, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked++; away {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: keys})
	}))
	defer srv.Close()
	now := time.Now()
	v := &auth.Verifier{Now: func() time.Time { return now },
		Upstreams: []auth.Upstream{{Issuer: iss.srv.URL, Audience: "app", Kind: auth.KindUser, JWKSURL: srv.URL}}}
	tok := iss.token(t, "ann", "app", map[string]any{"exp": now.Add(24 * time.Hour).Unix()})
	check := func(what string, ok bool, requests int) {
		t.Helper()
		_, _, err := v.Verify(context.Background(), tok, auth.KindUser)
		if (err == nil) != ok || asked != requests {
			t.Fatalf("%s: %v after %d requests, want %d", what, err, asked, requests)
		}
	}
	check("first", true, 1)
	now = now.Add(9 * time.Minute)
	check("soon after", true, 1)
	away = true
	now = now.Add(2 * time.Minute)
	check("the issuer is away", true, 2)
	check("and isn't asked at each sign-in", true, 2)
	now = now.Add(2 * time.Minute)
	check("a minute later it is", true, 3)
	away, keys = false, []jose.JSONWebKey{}
	now = now.Add(2 * time.Minute)
	check("the key is withdrawn", false, 4)
}
