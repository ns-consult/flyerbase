package siteauth_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
)

const work = "owner@work.example"

// linkSite is a page with two owners, and a stand-in Auth API that answers
// POST /v1/accounts:link with *status.
func linkSite(t *testing.T) (iss *siteauthtest.Issuer, page string, now *time.Time, status *int, links *[]string) {
	t.Helper()
	iss, now, status, links = siteauthtest.New(t, "console"), &time.Time{}, new(int), &[]string{}
	*now, *status = time.Now(), http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]string{"access_token": "a1", "refresh_token": "r1"}
		if r.URL.Path == "/v1/accounts:link" {
			var b struct{ IDToken string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b.IDToken == "" {
				t.Error("no ID token")
			}
			*links = append(*links, r.Header.Get("Authorization"))
			answer = map[string]string{"access_token": "a2", "refresh_token": "linked"}
			w.WriteHeader(*status)
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(api.Close)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	site, err := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: iss.ClientID, PublicURL: srv.URL, AuthURL: api.URL,
		Owners: []string{owner, work}, Key: []byte("0123456789abcdef0123456789abcdef"), Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatal(err)
	}
	site.Handle(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "home "+site.Viewer(r).Email) })
	return iss, srv.URL, now, status, links
}

func browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar}
}

func do(t *testing.T, c *http.Client, method, u, origin string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, u, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

var linkURL = regexp.MustCompile(`href="(http[^"]+/auth/link\?code=[^"]+)"`)

func askLink(t *testing.T, c *http.Client, page string) string {
	t.Helper()
	code, body := do(t, c, http.MethodPost, page+"/auth/link", page)
	m := linkURL.FindStringSubmatch(body)
	if code != http.StatusOK || m == nil {
		t.Fatalf("no link: %d %s", code, body)
	}
	return m[1]
}

// The owner's second address becomes a sign-in of the same user, once.
func TestLinkSecondAddress(t *testing.T) {
	iss, page, _, _, links := linkSite(t)
	iss.As(owner, true)
	first, _ := siteauthtest.SignIn(t, page)
	if code, body := do(t, first, http.MethodGet, page+"/auth/link", ""); code != http.StatusOK || !strings.Contains(body, owner) {
		t.Fatalf("the page for the link: %d %s", code, body)
	}
	to := askLink(t, first, page)

	iss.As(work, true)
	second := browser()
	if code, body := do(t, second, http.MethodGet, to, ""); code != http.StatusOK || body != "home "+work {
		t.Fatalf("following the link: %d %s", code, body)
	}
	if len(*links) != 1 || (*links)[0] != "Bearer a1" {
		t.Fatalf("linked %q, want once with the first owner's token", *links)
	}
	at, _ := url.Parse(page + "/auth/token")
	if !hasCookie(second, at, "linked") {
		t.Fatal("the second browser must hold the linked user's token")
	}
	if code, _ := do(t, browser(), http.MethodGet, to, ""); code != http.StatusGone || len(*links) != 1 {
		t.Fatalf("the link works a second time: %d", code)
	}
}

func TestLinkRefusals(t *testing.T) {
	iss, page, now, status, links := linkSite(t)
	iss.As(owner, true)
	first, _ := siteauthtest.SignIn(t, page)

	// Only a signed-in owner's own page gets a link.
	for name, c := range map[string]struct {
		browser *http.Client
		origin  string
	}{"signed out": {browser(), page}, "another site": {first, "https://evil.example"}, "no origin": {first, ""}, "hidden origin": {first, "null"}} {
		if code, body := do(t, c.browser, http.MethodPost, page+"/auth/link", c.origin); code != http.StatusForbidden || strings.Contains(body, "code=") {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if code, _ := do(t, browser(), http.MethodGet, page+"/auth/link", ""); code != http.StatusForbidden {
		t.Errorf("a visitor sees the page: %d", code)
	}

	// signs follows a fresh link as email, and wants the answer and no session.
	signs := func(name, email string, want int, linked int) {
		t.Helper()
		iss.As(owner, true)
		to := askLink(t, first, page)
		iss.As(email, true)
		b := browser()
		*links = nil
		code, _ := do(t, b, http.MethodGet, to, "")
		if code != want || len(*links) != linked {
			t.Errorf("%s: %d after %d links, want %d after %d", name, code, len(*links), want, linked)
		}
		if _, home := do(t, b, http.MethodGet, page+"/", ""); home != "home " {
			t.Errorf("%s: signed in all the same: %s", name, home)
		}
	}
	signs("not an owner", "visitor@example.com", http.StatusForbidden, 0)
	signs("the first address again", owner, http.StatusConflict, 0)
	*status = http.StatusConflict
	signs("has an account already", work, http.StatusConflict, 1)
	*status = http.StatusInternalServerError
	signs("the Auth API is down", work, http.StatusBadGateway, 1)
	*status = http.StatusOK

	old := askLink(t, first, page)
	newer := askLink(t, first, page)
	if code, _ := do(t, browser(), http.MethodGet, old, ""); code != http.StatusGone {
		t.Errorf("a new link must end the last one: %d", code)
	}
	*now = now.Add(11 * time.Minute)
	if code, _ := do(t, browser(), http.MethodGet, newer, ""); code != http.StatusGone {
		t.Errorf("an old link still works: %d", code)
	}
}
