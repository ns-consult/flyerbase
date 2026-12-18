package auth_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

func TestAdminSetsUserRoles(t *testing.T) {
	e := setup(t)
	workload := func(sa string) string {
		return e.call("/v1/token", 200, url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
			"subject_token": {e.cluster.token(t, sa, "flyerbase-auth", nil)},
		}, "", "").AccessToken
	}
	user := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	uc, _ := payload(t, user.AccessToken)
	set := func(want int, bearer, uid string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/v1/accounts:setClaims",
			strings.NewReader(`{"uid":"`+uid+`","roles":["approver"],"claims":{"team":"events"}}`))
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("setClaims: %d, want %d", resp.StatusCode, want)
		}
	}
	set(403, user.AccessToken, uc.Subject)  // users can't grant themselves roles
	set(403, workload(sa3), uc.Subject)     // nor can workloads without the admin role
	set(404, workload(sa4), "no-such-user") // unknown users
	set(200, workload(sa4), uc.Subject)

	// The next token, here a refresh, carries the role.
	ref := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {user.RefreshToken}}, "", "")
	if rc, _ := payload(t, ref.AccessToken); !slices.Contains(rc.Roles, "approver") {
		t.Fatalf("refreshed claims %+v", rc)
	}
}
