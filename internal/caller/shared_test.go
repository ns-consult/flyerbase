package caller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// issVerifier accepts unsigned test tokens whose iss and aud match.
type issVerifier struct{ iss, aud string }

func (v issVerifier) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	_, raw, err := decodeTestToken(tok)
	if err != nil {
		return nil, err
	}
	var c struct {
		Iss string `json:"iss"`
		Aud string `json:"aud"`
	}
	if err := json.Unmarshal(raw, &c); err != nil || c.Iss != v.iss || c.Aud != v.aud {
		return nil, errors.New("wrong issuer or audience")
	}
	return raw, nil
}

func testToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func decodeTestToken(tok string) (string, []byte, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", nil, errors.New("not a JWS")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	return parts[0], raw, err
}

func sharedAuth() Authenticator {
	return Authenticator{
		Verifier: issVerifier{"https://auth.example", "fb-catalog-prod"},
		Shared: []SharedVerifier{{
			Project: "storefront", Env: "prod", Issuer: "https://auth.example", Audience: "fb-storefront-prod",
			Verifier: issVerifier{"https://auth.example", "fb-storefront-prod"},
		}},
		Live: liveMap{"alice": {Roles: []string{"admin"}}},
	}
}

func TestSharedPrincipal(t *testing.T) {
	a := sharedAuth()
	req := func(claims map[string]any) (Principal, error) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+testToken(t, claims))
		return a.Principal(r)
	}

	own, err := req(map[string]any{"iss": "https://auth.example", "aud": "fb-catalog-prod", "sub": "alice"})
	if err != nil || own.Shared != nil || own.ID != "alice" || !slices.Equal(own.Roles, []string{"admin"}) {
		t.Fatalf("own user = %+v, %v", own, err)
	}

	p, err := req(map[string]any{"iss": "https://auth.example", "aud": "fb-storefront-prod", "sub": "alice",
		"roles": []string{"admin"}, "claims": map[string]any{"tier": "gold"}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Shared == nil || *p.Shared != (Origin{"storefront", "prod"}) {
		t.Fatalf("origin = %+v", p.Shared)
	}
	// The same sub as an own user must not become that user, and B's
	// roles, claims and live roles must not carry over.
	if p.ID != "storefront/prod/user/alice" || p.UID != p.ID || len(p.Roles) != 0 || p.Token != nil {
		t.Fatalf("shared principal = %+v", p)
	}
	ref := p.Ref()
	if ref.Type != SharedType || ref.ID != p.ID || ref.Properties["project"] != "storefront" ||
		ref.Properties["env"] != "prod" || ref.Properties["kind"] != "user" || len(ref.Properties) != 3 {
		t.Fatalf("ref = %+v", ref)
	}

	ag, err := req(map[string]any{"iss": "https://auth.example", "aud": "fb-storefront-prod", "sub": "triage",
		"kind": "agent", "obo": "alice", "obo_roles": []string{"admin"}, "scope": "posts:write", "hops": 2})
	if err != nil {
		t.Fatal(err)
	}
	if ag.AuthType != event.AuthAgent || ag.Delegated() || len(ag.Scopes) != 0 || ag.Hops != 2 || ag.Person() != "" {
		t.Fatalf("shared agent = %+v", ag)
	}

	// A token for an audience no share names, or a forged one for the
	// grantee that its verifier refuses, is unauthenticated.
	for _, claims := range []map[string]any{
		{"iss": "https://auth.example", "aud": "fb-other-prod", "sub": "x"},
		{"iss": "https://evil.example", "aud": "fb-storefront-prod", "sub": "x"},
	} {
		if _, err := req(claims); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%v: err = %v, want unauthenticated", claims, err)
		}
	}
}

func TestSharedPrincipalFromToken(t *testing.T) {
	a := sharedAuth()
	tok := testToken(t, map[string]any{"iss": "https://auth.example", "aud": "fb-storefront-prod", "sub": "bob", "exp": 2000000000})
	p, exp, err := a.PrincipalFromToken(context.Background(), tok)
	if err != nil || p.ID != "storefront/prod/user/bob" || exp.Unix() != 2000000000 {
		t.Fatalf("p = %+v, exp %v, err %v", p, exp, err)
	}
}
