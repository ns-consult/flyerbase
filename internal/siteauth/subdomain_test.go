package siteauth_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
)

// On https every cookie is one that a browser takes from this host alone, and
// a cookie under the plain name, which another subdomain can plant, is nothing.
func TestCookiesOfThisHostOnly(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	api, _, _ := authAPI(t)
	site, err := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: iss.ClientID, PublicURL: "https://console.example", AuthURL: api,
		Owners: []string{owner}, Key: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	site.Handle(mux)
	iss.As(owner, true)

	do := func(method, target string, cookies []*http.Cookie) *http.Response {
		r := httptest.NewRequest(method, target, nil)
		r.Header.Set("X-Flyerbase-Console", "1")
		for _, c := range cookies {
			r.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		res := rec.Result()
		for _, c := range res.Cookies() {
			if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" {
				t.Errorf("%s %s sets %v", method, r.URL.Path, c)
			}
		}
		return res
	}
	login := do("GET", "https://console.example/auth/login", nil)
	// The issuer answers with a redirect to the callback; don't follow it.
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	at, err := c.Get(login.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	_ = at.Body.Close()
	back, err := url.Parse(at.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	in := do("GET", back.String(), login.Cookies())
	var held []*http.Cookie
	for _, k := range in.Cookies() {
		if k.MaxAge > 0 {
			held = append(held, k)
		}
	}
	if in.StatusCode != http.StatusFound || len(held) != 2 {
		t.Fatalf("callback: %d, cookies %v", in.StatusCode, held)
	}
	if res := do("POST", "https://console.example/auth/token", held); res.StatusCode != http.StatusOK {
		t.Fatalf("token for the owner: %d", res.StatusCode)
	}
	plain := make([]*http.Cookie, 0, len(held))
	for _, k := range held {
		plain = append(plain, &http.Cookie{Name: strings.TrimPrefix(k.Name, "__Host-"), Value: k.Value})
	}
	if res := do("POST", "https://console.example/auth/token", plain); res.StatusCode != http.StatusNoContent {
		t.Fatalf("token for cookies under plain names: %d", res.StatusCode)
	}
	if res := do("POST", "https://console.example/auth/logout", held); res.StatusCode != http.StatusNoContent || len(res.Cookies()) != 2 {
		t.Fatalf("logout: %d, cookies %v", res.StatusCode, res.Cookies())
	}
}

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		site, origin string
		want         bool
	}{
		{"", "", true},
		{"same-origin", "https://console.example", true},
		{"none", "", true},
		{"same-site", "https://x1.built.example", false},
		{"same-site", "", false},
		{"cross-site", "", false},
		{"cross-site", "https://console.example", false},
		{"", "https://console.example", true},
		{"", "https://x1.console.example", false},
		{"", "null", false},
	} {
		r := httptest.NewRequest(http.MethodPost, "https://console.example/auth/token", nil)
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := siteauth.SameOrigin(r); got != tc.want {
			t.Errorf("Sec-Fetch-Site %q, Origin %q: %v, want %v", tc.site, tc.origin, got, tc.want)
		}
	}
}

// Another subdomain's page can't get the owner's token or sign the owner out.
func TestAuthRefusesOtherSubdomains(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	api, _, _ := authAPI(t)
	page := tokenPage(t, iss, api)
	iss.As(owner, true)
	c, _ := siteauthtest.SignIn(t, page)
	for _, path := range []string{"/auth/token", "/auth/logout"} {
		req, _ := http.NewRequest(http.MethodPost, page+path, nil)
		req.Header.Set("X-Flyerbase-Console", "1")
		req.Header.Set("Sec-Fetch-Site", "same-site")
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s from another subdomain: %d", path, res.StatusCode)
		}
	}
	if code, _ := askToken(t, c, page, true); code != http.StatusOK {
		t.Fatalf("the owner's own page afterwards: %d", code)
	}
}
