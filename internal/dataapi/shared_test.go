package dataapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/share"
)

// jwtVerifier accepts unsigned test JWTs with its iss and aud.
type jwtVerifier struct{ iss, aud string }

func (v jwtVerifier) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWS")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c struct{ Iss, Aud string }
	if err := json.Unmarshal(raw, &c); err != nil || c.Iss != v.iss || c.Aud != v.aud {
		return nil, errors.New("wrong issuer or audience")
	}
	return raw, nil
}

func jwt(iss, aud, sub string, extra map[string]any) string {
	c := map[string]any{"iss": iss, "aud": aud, "sub": sub}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

// allowAll allows every decision and records the subjects it saw, so the
// tests see what the gate lets through to the rules.
type allowAll struct {
	mu   sync.Mutex
	seen []rules.Ref
}

func (a *allowAll) Evaluate(_ context.Context, r rules.Request) (rules.Decision, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, r.Subject)
	return rules.Decision{Allow: true}, nil
}

const iss = "https://auth.example"

func sharedSetup(t *testing.T) (fixture, *allowAll) {
	t.Helper()
	f := setup(t)
	az := &allowAll{}
	f.api.Rules = az
	f.api.TrustPayloadHeader = false
	f.api.Verifier = jwtVerifier{iss, "fb-acme-dev"}
	f.api.Governance = map[string]Governance{"posts": {Sensitivity: event.Internal, Purpose: []string{"catalog"},
		Personal: &Personal{Subject: "field:owner"}}}
	set, err := share.Parse([]byte(`[{"name": "posts-for-shop", "collection": "posts",
		"to": [{"project": "shop", "env": "prod", "issuer": "` + iss + `"}], "principals": ["user", "workload"]}]`))
	if err != nil {
		t.Fatal(err)
	}
	f.api.Shares = share.NewLive(set)
	f.api.SharedVerifier = NewSharedVerifiers(func(g share.Grantee) caller.TokenVerifier { return jwtVerifier{g.Issuer, g.Aud()} })
	return f, az
}

func (f fixture) send(t *testing.T, tok, method, path string, body any) (int, http.Header, map[string]any) {
	t.Helper()
	var rd bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = *bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, f.srv.URL+path, &rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, res.Header, out
}

func TestSharedReadsOnly(t *testing.T) {
	f, az := sharedSetup(t)
	own := jwt(iss, "fb-acme-dev", "alice", nil)
	shop := jwt(iss, "fb-shop-prod", "alice", map[string]any{"roles": []string{"admin"}})
	shopFn := jwt(iss, "fb-shop-prod", "sync", map[string]any{"kind": "workload"})
	shopAgent := jwt(iss, "fb-shop-prod", "bot", map[string]any{"kind": "agent"})

	var lastV float64
	for _, p := range []string{"posts/p1", "orders/o1", "posts/p1/comments/c1"} {
		code, _, out := f.send(t, own, http.MethodPost, "/v1/documents/"+p, post("alice", "public", true))
		if code != http.StatusCreated {
			t.Fatalf("seed %s: %d %v", p, code, out)
		}
		lastV = out["version"].(float64)
	}
	// Wait until the projection has every seed, through the owner.
	if code, _, out := f.send(t, own, http.MethodPost, "/v1/query", map[string]any{"collection": "orders", "limit": 10, "minVersion": lastV}); code != http.StatusOK {
		t.Fatalf("own query: %d %v", code, out)
	}

	// Reads of the shared collection pass the gate, as SharedPrincipals.
	code, h, out := f.send(t, shop, http.MethodGet, "/v1/documents/posts/p1", nil)
	if code != http.StatusOK {
		t.Fatalf("shared get: %d %v", code, out)
	}
	if g := h.Get(GovernanceHeader); g != `{"sensitivity":"internal","purpose":["catalog"]}` {
		t.Errorf("governance header %q", g)
	}
	last := az.seen[len(az.seen)-1]
	if last.Type != caller.SharedType || last.ID != "shop/prod/user/alice" {
		t.Fatalf("rules saw %+v", last)
	}
	for _, tok := range []string{shop, shopFn} {
		if code, _, out := f.send(t, tok, http.MethodPost, "/v1/query", map[string]any{"collection": "posts", "limit": 10}); code != http.StatusOK || len(out["documents"].([]any)) != 1 {
			t.Fatalf("shared query: %d %v", code, out)
		}
	}
	if _, h, _ := f.send(t, own, http.MethodGet, "/v1/documents/posts/p1", nil); h.Get(GovernanceHeader) != "" {
		t.Error("own reads get no governance header")
	}

	// Everything else is refused before the rules.
	for _, c := range []struct {
		name, tok, method, path string
		body                    any
	}{
		{"create", shop, http.MethodPost, "/v1/documents/posts/p2", post("x", "public", true)},
		{"set", shop, http.MethodPut, "/v1/documents/posts/p1", post("x", "public", true)},
		{"update", shop, http.MethodPatch, "/v1/documents/posts/p1", map[string]any{"title": "x"}},
		{"delete", shop, http.MethodDelete, "/v1/documents/posts/p1", nil},
		{"batch", shop, http.MethodPost, "/v1/batch", map[string]any{"writes": []any{map[string]any{"op": "delete", "path": "posts/p1"}}}},
		{"transaction", shop, http.MethodPost, "/v1/transactions/commit", map[string]any{"writes": []any{map[string]any{"op": "update", "path": "posts/p1", "data": map[string]any{"title": "x"}}}}},
		{"other collection", shop, http.MethodGet, "/v1/documents/orders/o1", nil},
		{"missing document elsewhere", shop, http.MethodGet, "/v1/documents/orders/nope", nil},
		{"subcollection", shop, http.MethodGet, "/v1/documents/posts/p1/comments/c1", nil},
		{"query other", shop, http.MethodPost, "/v1/query", map[string]any{"collection": "orders", "limit": 10}},
		{"query subcollection", shop, http.MethodPost, "/v1/query", map[string]any{"collection": "posts/p1/comments", "limit": 10}},
		{"group query", shop, http.MethodPost, "/v1/query", map[string]any{"collectionGroup": "comments", "limit": 10}},
		{"aggregate other", shop, http.MethodPost, "/v1/aggregate", map[string]any{"collection": "orders", "aggregations": []any{map[string]any{"op": "count"}}}},
		{"agent not admitted", shopAgent, http.MethodGet, "/v1/documents/posts/p1", nil},
	} {
		before := len(az.seen)
		code, _, out := f.send(t, c.tok, c.method, c.path, c.body)
		if code != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", c.name, code, out)
		}
		if len(az.seen) != before {
			t.Errorf("%s reached the rules", c.name)
		}
	}

	// A token from an audience no share names is unauthenticated.
	if code, _, _ := f.send(t, jwt(iss, "fb-other-prod", "alice", nil), http.MethodGet, "/v1/documents/posts/p1", nil); code != http.StatusUnauthorized {
		t.Errorf("unknown audience: %d", code)
	}

	// Revoking: the next request is refused.
	f.api.Shares.Store(&share.Set{})
	if code, _, _ := f.send(t, shop, http.MethodGet, "/v1/documents/posts/p1", nil); code != http.StatusUnauthorized {
		t.Errorf("after revoke: %d, want 401", code)
	}
	// An expired share admits nobody, without a reload.
	past := time.Now().Add(-time.Minute)
	f.api.Shares.Store(&share.Set{Shares: []share.Share{{Name: "old", Collection: "posts", Expires: &past,
		To: []share.Grantee{{Project: "shop", Env: "prod", Issuer: iss}}}}})
	if code, _, _ := f.send(t, shop, http.MethodGet, "/v1/documents/posts/p1", nil); code != http.StatusForbidden {
		t.Errorf("expired: %d, want 403", code)
	}
}
