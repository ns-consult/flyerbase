package siteauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// An owner with two addresses, say one of their own and one from work, can
// be the same Flyerbase user with both. The Auth API links a second sign-in
// to a user as long as it has no user of its own yet, so this has to come
// before the first ordinary sign-in with that address:
//
//  1. Signed in with the first address, the owner asks for a link at
//     /auth/link.
//  2. They open it where they can sign in with the second one, such as a
//     private window, since the issuer keeps one sign-in for each browser.
//  3. The callback links that sign-in, if its address is an owner's too.
//
// A link works once, for linkTTL, and only while this process runs: it
// stands for the owner's access token, which stays here.

const linkTTL = 10 * time.Minute

type link struct {
	email string // of the owner who asked for it
	token string // their access token
	exp   time.Time
}

var linkTmpl = template.Must(template.New("l").Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Add another sign-in</title><link rel="stylesheet" href="/app.css"></head><body><main class="signin-msg"><h1>Add another sign-in</h1>
{{- if .Link}}<p>Open this link in a private window and sign in there with your other address:</p><p><a href="{{.Link}}">{{.Link}}</a></p><p>It works once, for the next 10 minutes. Whoever opens it and signs in as an owner becomes you here, so don't share it.</p>
{{- else}}<p>You're signed in as {{.Email}}. You can add a second address of yours, which is then the same account with the same rights. The address has to be on this page's list of owners, and must not have signed in here before.</p><form method="post" action="/auth/link"><button type="submit">Get a link</button></form>
{{- end}}<p><a href="/">Back to the page</a></p></main></body></html>`))

func (s *Site) showLink(w http.ResponseWriter, email, to string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin") // with no-referrer, the form's POST has no Origin
	_ = linkTmpl.Execute(w, struct{ Email, Link string }{email, to})
}

// linkPage offers an owner a link, or follows one.
func (s *Site) linkPage(w http.ResponseWriter, r *http.Request) {
	if code := r.URL.Query().Get("code"); code != "" {
		if _, ok := s.findLink(code, false); !ok {
			s.page(w, http.StatusGone, "This link was used already or is too old. Ask for a new one.")
			return
		}
		s.start(w, r, "/", code)
		return
	}
	email, ok := s.owner(r)
	if !ok {
		s.page(w, http.StatusForbidden, "Sign in with your first address before you add another one.")
		return
	}
	s.showLink(w, email, "")
}

// newLink makes a link for the signed-in owner. Only this page's own form
// may ask: browsers say where a POST comes from.
func (s *Site) newLink(w http.ResponseWriter, r *http.Request) {
	email, ok := s.owner(r)
	c, err := r.Cookie(tokenCookie)
	if !ok || err != nil || r.Header.Get("Origin") != s.origin() {
		s.page(w, http.StatusForbidden, "Sign in with your first address before you add another one.")
		return
	}
	t, err := s.authToken(r.Context(), url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {c.Value}})
	if errors.Is(err, errRefused) {
		s.setToken(w, "")
		s.page(w, http.StatusForbidden, "Your sign-in has ended. Sign in again before you add another address.")
		return
	}
	if err != nil {
		slog.Warn("siteauth: refresh the owner's token", "err", err)
		s.page(w, http.StatusBadGateway, "Sign-in is unavailable right now. Try again.")
		return
	}
	s.setToken(w, t.RefreshToken)
	code, now := random(), s.now()
	s.mu.Lock()
	for k, l := range s.links { // the owner's last link ends with a new one
		if l.email == email || !now.Before(l.exp) {
			delete(s.links, k)
		}
	}
	if s.links == nil {
		s.links = map[string]link{}
	}
	s.links[code] = link{email: email, token: t.AccessToken, exp: now.Add(linkTTL)}
	s.mu.Unlock()
	s.showLink(w, email, s.cfg.PublicURL+"/auth/link?code="+code)
}

// origin is what browsers call the page in an Origin header.
func (s *Site) origin() string {
	u, err := url.Parse(s.cfg.PublicURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// findLink finds a link that still works; take also uses it up.
func (s *Site) findLink(code string, take bool) (link, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.links[code]
	if ok && !s.now().Before(l.exp) {
		ok, take = false, true
	}
	if take {
		delete(s.links, code)
	}
	return l, ok
}

// link makes the sign-in behind idToken one of the user who asked for the
// link, and reports whether the callback can go on. If not, it has answered.
// The callback has checked that email is an owner's.
func (s *Site) link(w http.ResponseWriter, r *http.Request, code, email, idToken string) bool {
	l, ok := s.findLink(code, true)
	switch {
	case !ok:
		s.page(w, http.StatusGone, "This link was used already or is too old. Ask for a new one.")
		return false
	case !s.isOwner(l.email):
		s.page(w, http.StatusForbidden, "Whoever asked for this link is no owner any more.")
		return false
	case strings.EqualFold(l.email, email):
		s.page(w, http.StatusConflict, "You signed in with the address that asked for this link. Ask for a new link, open it in a private window, and sign in with the other address.")
		return false
	}
	t, status, err := s.linkAccounts(r.Context(), l.token, idToken)
	if status == http.StatusConflict {
		s.page(w, http.StatusConflict, "This address has an account of its own here already, so it can't be added to yours.")
		return false
	}
	if err != nil {
		slog.Warn("siteauth: link a sign-in", "err", err) // never the email
		s.page(w, http.StatusBadGateway, "The address could not be added. Ask for a new link and try again.")
		return false
	}
	s.setToken(w, t.RefreshToken)
	return true
}

// linkAccounts asks the Auth API to add idToken's sign-in to token's user.
func (s *Site) linkAccounts(ctx context.Context, token, idToken string) (*flyerbaseToken, int, error) {
	body, _ := json.Marshal(map[string]string{"idToken": idToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(s.cfg.AuthURL, "/")+"/v1/accounts:link", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.cfg.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, errors.New("the Auth API: " + resp.Status)
	}
	var t flyerbaseToken
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil || t.RefreshToken == "" {
		return nil, resp.StatusCode, errors.New("the Auth API: no token")
	}
	return &t, resp.StatusCode, nil
}
