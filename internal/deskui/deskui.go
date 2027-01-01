// Package deskui is the desk's pages for people. /problems/ is a shared
// problem's live map: every task by area, who holds it and what they are
// doing, each attempt, and what needs a person. /locks/ is the lock queue:
// a person reads waiting specs and their cards, opens the test files a
// risky card asks for, and locks specs, as themselves (ADR-0017, AI
// assisted locking). /release/ is what passed and isn't on the main branch
// yet, with what a person needs to decide about it, and /demo/ plays what each of
// those does. /ideas/ is what people would like the problem to do. /progress/ is how far a
// problem is and where its time goes. /mine/ is what a person's own agents do and where
// testers and attackers disagree. /join/ signs a person's
// own agent in at their terminal, and /allow/ one that runs where they have
// none. /devices/ is where a person's own agents are signed in, and takes one
// out. /data/ and /people/ are an app's data and accounts, for a project that has them
// (config.project.data), /files/ its files (config.project.files) and /functions/ its functions
// (config.project.functions). The desk serves them beside its MCP endpoint, and the pages call the same tools an agent's client does (desk_status,
// desk_locks, desk_card, desk_confirm), with the person's own token or as
// a guest. Nothing here decides anything: the desk and the problem's rules
// refuse what isn't allowed. See docs/problems.md, "The problem page" and
// "The lock queue page".
package deskui

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
)

//go:embed ui
var files embed.FS

// Config is what the page needs to know about where it runs.
type Config struct {
	// AuthURL is the Auth API, for signing in with Google through its token
	// exchange. Empty leaves only a pasted token.
	AuthURL string
	// GoogleClientID is the OAuth client the Google button signs in with.
	// Empty hides the button.
	GoogleClientID string
	// SiteAuth is the path of the sign-in of the site that serves the pages,
	// such as /auth on a public console (internal/siteauth): the pages then
	// sign people in there instead. Empty turns it off.
	SiteAuth string
	// PushKey is the public VAPID key that a browser asks for alerts with. Empty hides
	// the box that turns them on.
	PushKey string
}

// Paths are where the desk mounts Handler.
var Paths = []string{"/problems/", "/ideas/", "/locks/", "/progress/", "/mine/", "/release/", "/demo/", "/join/", "/allow/", "/devices/", "/data/", "/files/", "/people/", "/functions/", "/shared/"}

// clientConfig is /shared/config.json.
type clientConfig struct {
	AuthURL        string `json:"authUrl,omitempty"`
	GoogleClientID string `json:"googleClientId,omitempty"`
	SiteAuth       string `json:"siteAuth,omitempty"`
	PushKey        string `json:"pushKey,omitempty"`
}

// Handler serves the pages under Paths.
func Handler(c Config) http.Handler {
	ui, _ := fs.Sub(files, "ui")
	static := http.FileServer(http.FS(ui))
	google := c.GoogleClientID != "" && c.AuthURL != ""
	csp := contentPolicy(c.AuthURL, google)
	// The problem page compares the desk with the problem's file, which a
	// public GitHub repository serves from there.
	mapCSP := strings.Replace(csp, "connect-src 'self'", "connect-src 'self' https://raw.githubusercontent.com", 1)
	cfg := clientConfig{AuthURL: strings.TrimRight(c.AuthURL, "/"), SiteAuth: strings.TrimRight(c.SiteAuth, "/"), PushKey: c.PushKey}
	if google {
		cfg.GoogleClientID = c.GoogleClientID
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if strings.HasPrefix(r.URL.Path, "/problems/") {
			h.Set("Content-Security-Policy", mapCSP)
		} else {
			h.Set("Content-Security-Policy", csp)
		}
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache")
		if r.URL.Path == "/shared/config.json" {
			h.Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cfg)
			return
		}
		static.ServeHTTP(w, r)
	})
}

// contentPolicy lets a page call only the desk and the Auth API, and load
// Google's sign-in script only when the button is on.
func contentPolicy(authURL string, google bool) string {
	connect := "'self'"
	if u, err := url.Parse(authURL); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
		connect += " " + u.Scheme + "://" + u.Host
	}
	script, style, frame := "'self'", "'self'", "'none'"
	if google {
		script += " https://accounts.google.com/gsi/client"
		style += " https://accounts.google.com/gsi/style"
		frame = "https://accounts.google.com/gsi/"
		connect += " https://accounts.google.com/gsi/"
	}
	return "default-src 'self'; script-src " + script + "; style-src " + style + "; frame-src " + frame +
		"; connect-src " + connect + "; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
}
