// Package siteauth signs people in to a Flyerbase web page that anyone may
// read but only its owners may change, such as the console when it is on the
// public internet (docs/console.md, "On the internet").
//
// Sign-in is OpenID Connect's authorization code flow with PKCE against one
// issuer (the env's Keycloak realm, which brokers Google). The page is a
// public client: it holds no client secret. After the callback the ID token
// is checked (signature, issuer, audience, expiry, nonce) and its email must
// be verified and on the owners list. Only then does the page set a session
// cookie, signed with a key from a Secret. Anyone else is told they can only
// view, and nothing about them is kept.
//
// The owners list is read from a file (a mounted Secret), so the addresses
// never sit in the chart, the repo or the logs.
package siteauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// On https these names get hostPrefix (Site.cookie).
const (
	// SessionCookie holds a signed-in owner's session.
	SessionCookie = "fb_site"
	// tokenCookie holds the owner's Flyerbase refresh token (Config.AuthURL).
	// No page script can read it.
	tokenCookie = "fb_site_refresh"
	// hostPrefix makes a browser take a cookie only from this very host, so
	// that an app on another subdomain can't plant one of its own here.
	hostPrefix = "__Host-"
	flowCookie = "fb_site_flow"
	flowTTL    = 10 * time.Minute
)

// Config is one page's sign-in.
type Config struct {
	// Issuer is the OpenID Connect issuer, such as
	// https://id.flyer-base.com/realms/demo-dev.
	Issuer string
	// ClientID is the page's public client at the issuer.
	ClientID string
	// PublicURL is where people reach the page, such as
	// https://console.flyer-base.com. The callback is PublicURL/auth/callback.
	PublicURL string
	// Owners are the emails that may change things, compared without case.
	Owners []string
	// Key signs session cookies; at least 32 bytes.
	Key []byte
	// AuthURL is the Auth API as the page's server reaches it. With it,
	// signing in also signs the owner in to Flyerbase, and POST /auth/token
	// gives the page's own scripts a short-lived token to call services
	// with. The Auth API must list Issuer with audience ClientID as an
	// upstream. Empty turns this off.
	AuthURL string
	// SessionTTL is how long a sign-in lasts. Zero means 12 hours.
	SessionTTL time.Duration
	// Client is for the issuer's endpoints (nil: 10 s timeout).
	Client *http.Client
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

// Site is a configured sign-in.
type Site struct {
	cfg      Config
	verifier *auth.Verifier
	secure   bool

	mu   sync.Mutex
	disc *discovery
}

type discovery struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	JWKS          string `json:"jwks_uri"`
	EndSession    string `json:"end_session_endpoint"`
}

// New checks cfg and returns the sign-in. It fails closed: no owners or a
// short key is an error, not an open page.
func New(cfg Config) (*Site, error) {
	switch {
	case cfg.Issuer == "" || cfg.ClientID == "" || cfg.PublicURL == "":
		return nil, errors.New("siteauth: issuer, client id and public URL are required")
	case len(cfg.Owners) == 0:
		return nil, errors.New("siteauth: no owners")
	case len(cfg.Key) < 32:
		return nil, errors.New("siteauth: session key must be at least 32 bytes")
	}
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("siteauth: bad public URL %q", cfg.PublicURL)
	}
	cfg.PublicURL = strings.TrimSuffix(cfg.PublicURL, "/")
	for i, o := range cfg.Owners {
		cfg.Owners[i] = strings.ToLower(strings.TrimSpace(o))
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 12 * time.Hour
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 10 * time.Second}
	}
	return &Site{
		cfg:      cfg,
		secure:   u.Scheme == "https",
		verifier: &auth.Verifier{Upstreams: []auth.Upstream{{Issuer: cfg.Issuer, Audience: cfg.ClientID, Kind: "user"}}, Client: cfg.Client, Now: cfg.Now},
	}, nil
}

// ReadOwners reads a file of owner emails, one per line or comma separated;
// blank lines and lines starting with # are skipped.
func ReadOwners(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, e := range strings.Split(line, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	}
	return out, nil
}

// cookie is one of the page's cookies. On https its name has hostPrefix, for
// which a browser wants Path=/. On http, as in development, a browser would
// refuse that prefix, so path stays as it is.
func (s *Site) cookie(name, value, path string, maxAge int, same http.SameSite) *http.Cookie {
	if s.secure {
		path = "/"
	}
	return &http.Cookie{Name: s.cookieName(name), Value: value, Path: path, MaxAge: maxAge, HttpOnly: true, Secure: s.secure, SameSite: same}
}

func (s *Site) cookieName(name string) string {
	if s.secure {
		return hostPrefix + name
	}
	return name
}

// SameOrigin reports whether r can have come from the page's own scripts. A
// browser says so in Sec-Fetch-Site, where another subdomain is only
// "same-site", and SameSite cookies don't keep that one out. An older browser
// sends just Origin. A request with neither is not from a browser's page.
func SameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none": // none: the person typed the address
		return true
	case "":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

// fromPage refuses a request that the page's own scripts did not send, and
// reports whether it may go on.
func fromPage(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Header.Get("X-Flyerbase-Console") != "1":
		http.Error(w, "missing X-Flyerbase-Console header", http.StatusForbidden)
	case !SameOrigin(r):
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
	default:
		return true
	}
	return false
}

func (s *Site) now() time.Time {
	if s.cfg.Now != nil {
		return s.cfg.Now()
	}
	return time.Now()
}

// Viewer is who is looking at the page.
type Viewer struct {
	// CanWrite is true only for a signed-in owner.
	CanWrite bool `json:"canWrite"`
	// Email is the owner's, and empty for everyone else.
	Email      string `json:"email,omitempty"`
	SignInURL  string `json:"signInUrl,omitempty"`
	SignOutURL string `json:"signOutUrl,omitempty"`
}

// Viewer reads the request's session.
func (s *Site) Viewer(r *http.Request) Viewer {
	v := Viewer{SignInURL: "/auth/login"}
	if email, ok := s.owner(r); ok {
		v = Viewer{CanWrite: true, Email: email, SignOutURL: "/auth/logout"}
	}
	return v
}

// Owner reports whether the request carries a signed-in owner's session.
func (s *Site) Owner(r *http.Request) bool {
	_, ok := s.owner(r)
	return ok
}

type session struct {
	Email string `json:"e"`
	Exp   int64  `json:"x"`
}

func (s *Site) owner(r *http.Request) (string, bool) {
	c, err := r.Cookie(s.cookieName(SessionCookie))
	if err != nil {
		return "", false
	}
	var se session
	if !s.openAs("session", c.Value, &se) || s.now().Unix() >= se.Exp {
		return "", false
	}
	// Check the list again: taking an address off it ends its sessions.
	if !s.isOwner(se.Email) {
		return "", false
	}
	return se.Email, true
}

func (s *Site) isOwner(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	for _, o := range s.cfg.Owners {
		if hmac.Equal([]byte(o), []byte(email)) {
			return true
		}
	}
	return false
}

var b64 = base64.RawURLEncoding.Strict()

// seal signs v as base64(json).base64(hmac).
func (s *Site) seal(purpose string, v any) string {
	raw, _ := json.Marshal(v)
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + base64.RawURLEncoding.EncodeToString(s.mac(purpose, body))
}

func (s *Site) openAs(purpose, value string, v any) bool {
	body, sig, ok := strings.Cut(value, ".")
	if !ok {
		return false
	}
	// Strict: one spelling per value, so a cookie can't be re-encoded with
	// different trailing bits and still open.
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(purpose, body)) {
		return false
	}
	raw, err := b64.DecodeString(body)
	return err == nil && json.Unmarshal(raw, v) == nil
}

func (s *Site) mac(purpose, body string) []byte {
	m := hmac.New(sha256.New, s.cfg.Key)
	m.Write([]byte(purpose + "\x00" + body))
	return m.Sum(nil)
}

func (s *Site) discover(ctx context.Context) (*discovery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disc != nil {
		return s.disc, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(s.cfg.Issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery: %s", resp.Status)
	}
	var d discovery
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&d); err != nil {
		return nil, err
	}
	if d.Issuer != s.cfg.Issuer || d.Authorization == "" || d.Token == "" {
		return nil, errors.New("discovery: issuer mismatch or missing endpoints")
	}
	s.disc = &d
	return &d, nil
}

// Handle adds /auth/login, /auth/callback, /auth/token and /auth/logout to
// mux.
func (s *Site) Handle(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("POST /auth/token", s.token)
	mux.HandleFunc("POST /auth/logout", s.logout)
}

type flow struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Return   string `json:"r,omitempty"`
	Exp      int64  `json:"x"`
}

// localPath is p if it is a path on this site, and "/" for anything else,
// so a sign-in link can't send the owner to another site.
func localPath(p string) string {
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.Contains(p, "\\") {
		return "/"
	}
	return p
}

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Site) redirectURI() string { return s.cfg.PublicURL + "/auth/callback" }

func (s *Site) login(w http.ResponseWriter, r *http.Request) {
	d, err := s.discover(r.Context())
	if err != nil {
		slog.WarnContext(r.Context(), "siteauth: discovery", "err", err)
		http.Error(w, "sign-in is unavailable right now", http.StatusBadGateway)
		return
	}
	f := flow{State: random(), Nonce: random(), Verifier: random(), Return: localPath(r.URL.Query().Get("return")), Exp: s.now().Add(flowTTL).Unix()}
	http.SetCookie(w, s.cookie(flowCookie, s.seal("flow", f), "/auth/", int(flowTTL/time.Second), http.SameSiteLaxMode))
	sum := sha256.Sum256([]byte(f.Verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {s.cfg.ClientID},
		"redirect_uri":          {s.redirectURI()},
		"scope":                 {"openid email"},
		"state":                 {f.State},
		"nonce":                 {f.Nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, d.Authorization+"?"+q.Encode(), http.StatusFound)
}

func (s *Site) callback(w http.ResponseWriter, r *http.Request) {
	done := s.cookie(flowCookie, "", "/auth/", -1, http.SameSiteLaxMode)
	c, err := r.Cookie(s.cookieName(flowCookie))
	var f flow
	if err != nil || !s.openAs("flow", c.Value, &f) || s.now().Unix() >= f.Exp {
		s.page(w, http.StatusBadRequest, "That sign-in took too long or started elsewhere. Try again.")
		return
	}
	http.SetCookie(w, done)
	q := r.URL.Query()
	if q.Get("error") != "" {
		s.page(w, http.StatusUnauthorized, "Sign-in was canceled.")
		return
	}
	if q.Get("state") == "" || !hmac.Equal([]byte(q.Get("state")), []byte(f.State)) || q.Get("code") == "" {
		s.page(w, http.StatusBadRequest, "That sign-in did not match. Try again.")
		return
	}
	email, idToken, err := s.exchange(r.Context(), q.Get("code"), f)
	if err != nil {
		slog.WarnContext(r.Context(), "siteauth: sign-in refused", "err", err) // never the email
		s.page(w, http.StatusUnauthorized, "Sign-in failed. Try again.")
		return
	}
	if !s.isOwner(email) {
		// Nothing about the visitor is kept or logged.
		s.page(w, http.StatusForbidden, "You're signed in, but this page is view only for you. Only its owner can change things.")
		return
	}
	se := session{Email: strings.ToLower(email), Exp: s.now().Add(s.cfg.SessionTTL).Unix()}
	http.SetCookie(w, s.cookie(SessionCookie, s.seal("session", se), "/", int(s.cfg.SessionTTL/time.Second), http.SameSiteLaxMode))
	if s.cfg.AuthURL != "" {
		tok, err := s.authToken(r.Context(), url.Values{"grant_type": {auth.GrantTokenExchange},
			"subject_token": {idToken}, "subject_token_type": {auth.TokenTypeIDToken}})
		if err != nil { // the console still works; the token endpoint says to sign in again
			slog.WarnContext(r.Context(), "siteauth: no Flyerbase token for the owner", "err", err)
		} else {
			s.setToken(w, tok.RefreshToken)
		}
	}
	http.Redirect(w, r, localPath(f.Return), http.StatusFound)
}

// setToken keeps the owner's refresh token, or drops it if rt is empty.
func (s *Site) setToken(w http.ResponseWriter, rt string) {
	age := int(s.cfg.SessionTTL / time.Second)
	if rt == "" {
		age = -1
	}
	http.SetCookie(w, s.cookie(tokenCookie, rt, "/auth/", age, http.SameSiteStrictMode))
}

type flyerbaseToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

var errRefused = errors.New("the Auth API refused")

// authToken asks the Auth API's token endpoint.
func (s *Site) authToken(ctx context.Context, form url.Values) (*flyerbaseToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(s.cfg.AuthURL, "/")+"/v1/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, fmt.Errorf("%w: %s", errRefused, resp.Status)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Auth API: %s", resp.Status)
	}
	var t flyerbaseToken
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&t); err != nil || t.AccessToken == "" || t.RefreshToken == "" {
		return nil, errors.New("the Auth API: no token")
	}
	return &t, nil
}

// token gives the page's scripts a fresh access token for the signed-in
// owner, never the refresh token. 204 means nobody is signed in. fromPage
// keeps other sites and other subdomains out.
func (s *Site) token(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !fromPage(w, r) {
		return
	}
	c, err := r.Cookie(s.cookieName(tokenCookie))
	if err != nil || s.cfg.AuthURL == "" || !s.Owner(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	t, err := s.authToken(r.Context(), url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {c.Value}})
	if errors.Is(err, errRefused) {
		s.setToken(w, "")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		slog.WarnContext(r.Context(), "siteauth: refresh the owner's token", "err", err)
		http.Error(w, "sign-in is unavailable right now", http.StatusBadGateway)
		return
	}
	s.setToken(w, t.RefreshToken)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"access_token": t.AccessToken})
}

// exchange trades the code for an ID token and returns its verified email
// and the token.
func (s *Site) exchange(ctx context.Context, code string, f flow) (email, idToken string, err error) {
	d, err := s.discover(ctx)
	if err != nil {
		return "", "", err
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {s.redirectURI()},
		"client_id":     {s.cfg.ClientID},
		"code_verifier": {f.Verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.Token, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("token endpoint: %s", resp.Status)
	}
	var tok struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&tok); err != nil || tok.IDToken == "" {
		return "", "", errors.New("token endpoint: no id_token")
	}
	_, claims, err := s.verifier.Verify(ctx, tok.IDToken, "user")
	if err != nil {
		return "", "", err
	}
	// The signature is checked; read the nonce from the same token.
	parsed, err := jwt.ParseSigned(tok.IDToken, []jose.SignatureAlgorithm{jose.RS256, jose.ES256, jose.PS256, jose.EdDSA})
	if err != nil {
		return "", "", err
	}
	var extra struct {
		Nonce string `json:"nonce"`
	}
	if err := parsed.UnsafeClaimsWithoutVerification(&extra); err != nil || !hmac.Equal([]byte(extra.Nonce), []byte(f.Nonce)) {
		return "", "", errors.New("nonce mismatch")
	}
	if !claims.EmailVerified || claims.Email == "" {
		return "", "", errors.New("email not verified")
	}
	return claims.Email, tok.IDToken, nil
}

func (s *Site) logout(w http.ResponseWriter, r *http.Request) {
	if !fromPage(w, r) {
		return
	}
	s.setToken(w, "")
	http.SetCookie(w, s.cookie(SessionCookie, "", "/", -1, http.SameSiteLaxMode))
	w.WriteHeader(http.StatusNoContent)
}

var pageTmpl = template.Must(template.New("p").Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Sign-in</title><link rel="stylesheet" href="/app.css"></head><body><main class="signin-msg"><p>{{.}}</p><p><a href="/">Back to the page</a></p></main></body></html>`))

func (s *Site) page(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = pageTmpl.Execute(w, msg)
}
