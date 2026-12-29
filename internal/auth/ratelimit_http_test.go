package auth_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// One account over its limit gets 429 with Retry-After for a refresh and for
// a sign-in, which browsers may read, while another account signs in.
func TestAccountOverItsLimit(t *testing.T) {
	e := setup(t)
	e.svc.Accounts = auth.NewAccountLimiter(3)
	srv := httptest.NewServer(auth.CORS([]string{"https://app.example"}, e.svc.Handler()))
	defer srv.Close()
	post := func(f url.Values) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/v1/token", strings.NewReader(f.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://app.example")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	signIn := func(who string) url.Values {
		return url.Values{"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeIDToken}, "subject_token": {e.idp.token(t, who, "flyerbase-app", nil)}}
	}
	tok, err := e.svc.SignIn(t.Context(), e.idp.token(t, "ana", "flyerbase-app", nil))
	if err != nil {
		t.Fatal(err)
	}
	refresh := url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}
	for range 2 {
		if res := post(refresh); res.StatusCode != http.StatusOK {
			t.Fatalf("under the limit: %d", res.StatusCode)
		}
	}
	for name, f := range map[string]url.Values{"refresh": refresh, "sign-in": signIn("ana")} {
		res := post(f)
		after, err := strconv.Atoi(res.Header.Get("Retry-After"))
		if res.StatusCode != http.StatusTooManyRequests || err != nil || after < 1 || after > 20 {
			t.Errorf("%s over the limit: %d, Retry-After %q", name, res.StatusCode, res.Header.Get("Retry-After"))
		}
		if !strings.Contains(res.Header.Get("Access-Control-Expose-Headers"), "Retry-After") {
			t.Errorf("%s: a browser can't read Retry-After", name)
		}
	}
	if res := post(signIn("ben")); res.StatusCode != http.StatusOK {
		t.Errorf("another account: %d", res.StatusCode)
	}
}
