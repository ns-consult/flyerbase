package siteauth_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
)

// authAPI is a stand-in Auth API that swaps ID tokens and refresh tokens.
func authAPI(t *testing.T) (url string, exchanges *atomic.Int32, refuse *atomic.Bool) {
	t.Helper()
	exchanges, refuse = &atomic.Int32{}, &atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f := r.PostForm
		switch {
		case refuse.Load():
			http.Error(w, "no", http.StatusUnauthorized)
		case f.Get("subject_token") != "" && strings.HasSuffix(f.Get("subject_token_type"), ":id_token"):
			exchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "a0", "refresh_token": "r0"})
		case f.Get("refresh_token") == "r0":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "a1", "refresh_token": "r1"})
		default:
			http.Error(w, "no", http.StatusUnauthorized)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, exchanges, refuse
}

func tokenPage(t *testing.T, iss *siteauthtest.Issuer, authURL string) string {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	site, err := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: iss.ClientID, PublicURL: srv.URL, AuthURL: authURL,
		Owners: []string{owner}, Key: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	site.Handle(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.URL.RequestURI()) })
	return srv.URL
}

func askToken(t *testing.T, c *http.Client, page string, header bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, page+"/auth/token", nil)
	if header {
		req.Header.Set("X-Flyerbase-Console", "1")
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// The owner's page gets short-lived tokens; the refresh token never leaves
// its cookie, and a visitor or another site gets nothing.
func TestOwnerToken(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	api, exchanges, refuse := authAPI(t)
	page := tokenPage(t, iss, api)

	iss.As("visitor@example.com", true)
	v, _ := siteauthtest.SignIn(t, page)
	if code, body := askToken(t, v, page, true); code != http.StatusNoContent || body != "" || exchanges.Load() != 0 {
		t.Fatalf("visitor: %d %q after %d exchanges", code, body, exchanges.Load())
	}

	iss.As(owner, true)
	c, _ := siteauthtest.SignIn(t, page)
	if code, _ := askToken(t, c, page, false); code != http.StatusForbidden {
		t.Fatalf("without the header: %d", code)
	}
	code, body := askToken(t, c, page, true)
	if code != http.StatusOK || !strings.Contains(body, `"a1"`) || strings.Contains(body, "r1") {
		t.Fatalf("owner: %d %q", code, body)
	}
	at, _ := url.Parse(page + "/auth/token")
	root, _ := url.Parse(page + "/")
	if !hasCookie(c, at, "r1") || hasCookie(c, root, "r1") {
		t.Fatal("the new refresh token must be in a cookie for /auth/ only")
	}
	refuse.Store(true)
	if code, _ := askToken(t, c, page, true); code != http.StatusNoContent || hasCookie(c, at, "r1") {
		t.Fatalf("a refused refresh token: %d, want 204 and the cookie gone", code)
	}
}

func hasCookie(c *http.Client, u *url.URL, value string) bool {
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Value == value {
			return true
		}
	}
	return false
}

// Signing in returns to where it started, on this site only.
func TestReturn(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	page := tokenPage(t, iss, "")
	iss.As(owner, true)
	for to, want := range map[string]string{
		"/desk/problems/?problem=x": "/desk/problems/?problem=x",
		"":                          "/",
		"https://evil.example/":     "/",
		"//evil.example/":           "/",
		`/\evil.example/`:           "/",
		"javascript:alert(1)":       "/",
	} {
		jar, _ := cookiejar.New(nil)
		res, err := (&http.Client{Jar: jar}).Get(page + "/auth/login?return=" + url.QueryEscape(to))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(b) != want {
			t.Errorf("return=%q ended at %q, want %q", to, b, want)
		}
	}
}
