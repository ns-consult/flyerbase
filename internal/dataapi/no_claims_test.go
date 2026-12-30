package dataapi

import (
	"net/http"
	"testing"
)

// Somebody who is signed in without a single claim misses each of them, so a default
// stands in for it, as with Firebase. An agent and a guest have no claims to miss.
func TestSignedInWithoutClaims(t *testing.T) {
	t.Parallel()
	e := newClaimDocsEnv(t, `
    match /plans/{id} { allow get: if request.auth.token.get('plan', 'free') == 'free'; }
    match /open/{id} { allow get: if request.auth.token.get('roles', []).size() == 0; }
    match /mine/{id} { allow get: if !request.auth.token.get('banned', false); }
    match /staff/{id} { allow get: if request.auth.token.role == 'staff'; }`)
	for _, path := range []string{"plans/a", "open/a", "mine/a", "staff/a"} {
		e.seed(path, map[string]any{"n": 1})
	}
	ask := func(c *Claims, path string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, e.srv.URL+"/v1/documents/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c != nil {
			req.Header.Set(PayloadHeader, token(*c))
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	person := &Claims{Sub: "ann"}
	for path, want := range map[string]int{"plans/a": 200, "open/a": 200, "mine/a": 200, "staff/a": 403} {
		if got := ask(person, path); got != want {
			t.Errorf("%s for somebody without claims: %d, want %d", path, got, want)
		}
		if got := ask(nil, path); got != http.StatusForbidden && got != http.StatusUnauthorized {
			t.Errorf("%s for a guest: %d, want a refusal", path, got)
		}
		if got := ask(&Claims{Sub: "bot", Kind: "agent", ActOnBehalf: "ann"}, path); got != http.StatusForbidden {
			t.Errorf("%s for an agent: %d, want 403", path, got)
		}
	}
}
