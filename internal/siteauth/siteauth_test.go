package siteauth_test

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/siteauth/siteauthtest"
)

const owner = "owner@example.com"

type page struct {
	site *siteauth.Site
	url  string
}

func newPage(t *testing.T, iss *siteauthtest.Issuer, now func() time.Time) *page {
	t.Helper()
	p := &page{}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	site, err := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: iss.ClientID, PublicURL: srv.URL,
		Owners: []string{" Owner@Example.com "}, Key: []byte("0123456789abcdef0123456789abcdef"), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	site.Handle(mux)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if site.Owner(r) {
			_, _ = io.WriteString(w, "owner")
			return
		}
		_, _ = io.WriteString(w, "visitor")
	})
	p.site, p.url = site, srv.URL
	return p
}

func whoAmI(t *testing.T, c *http.Client, u string) string {
	t.Helper()
	res, err := c.Get(u + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

func TestOwnerSignsIn(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	p := newPage(t, iss, nil)
	iss.As("OWNER@example.com", true)
	c, code := siteauthtest.SignIn(t, p.url)
	if code != http.StatusOK || whoAmI(t, c, p.url) != "owner" {
		t.Fatalf("owner sign-in: %d", code)
	}
	// Signing out ends it.
	req, _ := http.NewRequest(http.MethodPost, p.url+"/auth/logout", nil)
	req.Header.Set("X-Flyerbase-Console", "1")
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if whoAmI(t, c, p.url) != "visitor" {
		t.Fatal("still the owner after signing out")
	}
}

func TestOthersOnlyView(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	p := newPage(t, iss, nil)
	cases := map[string]func(){
		"someone else":         func() { iss.As("visitor@example.com", true) },
		"unverified owner":     func() { iss.As(owner, false) },
		"owner with bad nonce": func() { iss.As(owner, true); iss.BreakNonce() },
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			set()
			c, code := siteauthtest.SignIn(t, p.url)
			if code == http.StatusOK {
				t.Fatalf("sign-in answered 200")
			}
			if whoAmI(t, c, p.url) != "visitor" {
				t.Fatal("got owner")
			}
			u, _ := url.Parse(p.url)
			if cs := c.Jar.Cookies(u); len(cs) > 0 {
				t.Fatalf("cookies kept: %v", cs)
			}
		})
	}
}

func TestForgedAndOldSessions(t *testing.T) {
	iss := siteauthtest.New(t, "console")
	clock := time.Now()
	p := newPage(t, iss, func() time.Time { return clock })
	iss.As(owner, true)
	c, _ := siteauthtest.SignIn(t, p.url)
	u, _ := url.Parse(p.url)
	var value string
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == siteauth.SessionCookie {
			value = ck.Value
		}
	}
	if value == "" {
		t.Fatal("no session cookie")
	}
	try := func(v string) bool {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: siteauth.SessionCookie, Value: v})
		return p.site.Owner(r)
	}
	if !try(value) {
		t.Fatal("real session refused")
	}
	body, sig, _ := strings.Cut(value, ".")
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		t.Fatal(err)
	}
	// Flip one byte in the middle of the signature: always a different MAC.
	raw[len(raw)/2] ^= 0x01
	if try(body + "." + base64.RawURLEncoding.EncodeToString(raw)) {
		t.Fatal("session with a changed signature accepted")
	}
	raw[len(raw)/2] ^= 0x01
	// A different body under the real signature.
	if try("e30."+sig) || try("e30.AAAA") {
		t.Fatal("forged session accepted")
	}
	// The same signature bytes spelled another way (the last character's
	// unused low bits set) is refused: only the canonical spelling opens.
	last := strings.IndexByte(alphabet, sig[len(sig)-1])
	alt := sig[:len(sig)-1] + string(alphabet[last^1])
	if same, _ := base64.RawURLEncoding.DecodeString(alt); string(same) != string(raw) {
		t.Fatal("test setup: alt spelling should decode to the same bytes leniently")
	}
	if try(body + "." + alt) {
		t.Fatal("non-canonical spelling accepted")
	}
	// A key from another page does not open it either.
	other, _ := siteauth.New(siteauth.Config{Issuer: iss.URL, ClientID: "console", PublicURL: p.url, Owners: []string{owner}, Key: []byte("ffffffffffffffffffffffffffffffff")})
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: siteauth.SessionCookie, Value: value})
	if other.Owner(r) {
		t.Fatal("another key opened the session")
	}
	clock = clock.Add(13 * time.Hour)
	if try(value) {
		t.Fatal("expired session accepted")
	}
}

func TestFailsClosed(t *testing.T) {
	ok := siteauth.Config{Issuer: "https://id.example", ClientID: "c", PublicURL: "https://p.example", Owners: []string{owner}, Key: make([]byte, 32)}
	bad := map[string]func(*siteauth.Config){
		"no owners":  func(c *siteauth.Config) { c.Owners = nil },
		"short key":  func(c *siteauth.Config) { c.Key = make([]byte, 16) },
		"no issuer":  func(c *siteauth.Config) { c.Issuer = "" },
		"bad public": func(c *siteauth.Config) { c.PublicURL = "console" },
	}
	for name, change := range bad {
		c := ok
		c.Owners = append([]string(nil), ok.Owners...)
		change(&c)
		if _, err := siteauth.New(c); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestReadOwners(t *testing.T) {
	f := t.TempDir() + "/owners"
	if err := writeFile(f, "# owners\na@example.com, b@example.com\n\nc@example.com\n"); err != nil {
		t.Fatal(err)
	}
	got, err := siteauth.ReadOwners(f)
	if err != nil || len(got) != 3 || got[2] != "c@example.com" {
		t.Fatalf("got %v %v", got, err)
	}
}

const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

func writeFile(path, s string) error { return os.WriteFile(path, []byte(s), 0o600) }
