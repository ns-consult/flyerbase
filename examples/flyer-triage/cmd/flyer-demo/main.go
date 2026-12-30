// Command flyer-demo hosts the flyer triage demo on a cluster
// (deploy/demo): a web page that plays the same story as hack/demo.sh, and
// a narrow same-origin proxy to the platform APIs it needs.
//
// A visitor is Alice, an anonymous user who uploads flyers from the golden
// set or a flyer of their own (the browser shrinks it to a JPEG first). The host also signs in Carol and makes her an approver, so the
// visitor can try approving a flagged event as both. Everything the page
// does is checked by the platform's own rules: the proxy only limits which
// routes a browser can reach.
//
// The checker compares every event with the whole calendar, so one
// visitor's flyers would clash with the next one's. The host's sweeper
// deletes events a while after it first sees them, and a new session
// clears out finished and abandoned runs.
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/examples/flyer-triage/golden"
	"github.com/ns-consult/flyerbase/internal/agent"
)

//go:embed ui
var ui embed.FS

func main() {
	if err := run(); err != nil {
		slog.Error("flyer-demo", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	authURL := flag.String("auth", "http://auth-api.identity.svc.cluster.local", "Auth API base URL")
	dataURL := flag.String("data", "http://flyerbase-data:8080", "Data API base URL")
	storageURL := flag.String("storage", "http://flyerbase-storage:8080", "Storage API base URL")
	saToken := flag.String("sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience flyerbase-auth)")
	maxAge := flag.Duration("max-age", 15*time.Minute, "delete events this long after the sweeper first sees them")
	sweepEvery := flag.Duration("sweep", time.Minute, "how often the sweeper runs (0 disables it)")
	sessionsPerMinute := flag.Int("sessions-per-minute", 30, "new demo sessions allowed per minute, across all visitors")
	ownPerMinute := flag.Int("own-uploads-per-minute", 10, "visitors' own flyers (each one costs a model call) allowed per minute, across all visitors")
	flag.Parse()

	h, err := newHost(*authURL, *dataURL, *storageURL, *saToken, *maxAge, *sessionsPerMinute)
	if err != nil {
		return err
	}
	h.ownLimit = &limiter{max: *ownPerMinute}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *sweepEvery > 0 {
		go h.sweepLoop(ctx, *sweepEvery)
	}
	srv := &http.Server{Addr: *addr, Handler: h.routes(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("flyer-demo listening", "addr", *addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type host struct {
	auth, data, storage *url.URL
	tokens              *agent.AuthTokens
	hc                  *http.Client
	maxAge              time.Duration
	limit               *limiter
	ownLimit            *limiter // visitors' own flyers

	mu   sync.Mutex
	seen map[string]time.Time // event path -> when the sweeper first saw it
}

func newHost(authURL, dataURL, storageURL, saToken string, maxAge time.Duration, perMinute int) (*host, error) {
	h := &host{
		hc:       &http.Client{Timeout: 20 * time.Second},
		maxAge:   maxAge,
		limit:    &limiter{max: perMinute},
		ownLimit: &limiter{max: perMinute},
		seen:     map[string]time.Time{},
		tokens:   &agent.AuthTokens{URL: authURL, ServiceAccountTokenFile: saToken},
	}
	for _, p := range []struct {
		dst **url.URL
		raw string
	}{{&h.auth, authURL}, {&h.data, dataURL}, {&h.storage, storageURL}} {
		u, err := url.Parse(p.raw)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("bad URL %q", p.raw)
		}
		*p.dst = u
	}
	return h, nil
}

// The only platform routes a browser may reach through the host.
var (
	dataRoute    = regexp.MustCompile(`^/v1/(query|documents/(events|approvals)/[A-Za-z0-9_-]+)$`)
	storageRoute = regexp.MustCompile(`^/v1/buckets/uploads/objects/flyers/[A-Za-z0-9_-]+/[0-9]{2}-[a-z0-9-]+\.png$`)
	// A visitor's own flyer, shrunk to a JPEG by the page.
	ownRoute = regexp.MustCompile(`^/v1/buckets/uploads/objects/flyers/[A-Za-z0-9_-]+/own-[a-z0-9]{8,32}\.jpg$`)
)

// maxOwnFlyer is the largest own flyer the host passes on. The page sends
// JPEGs at most 1600 px on the long side, well under this.
const maxOwnFlyer = 2 << 20

func (h *host) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(ui, "ui")
	mux.Handle("GET /", noCache(http.FileServerFS(static)))
	flyers, _ := fs.Sub(golden.Flyers, "flyers")
	mux.Handle("GET /flyers/", http.StripPrefix("/flyers/", http.FileServerFS(flyers)))
	mux.HandleFunc("GET /api/flyers", h.listFlyers)
	mux.HandleFunc("POST /api/session", h.newSession)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })

	data := proxy(h.data, "/api/data")
	dataHandler := func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/data")
		ok := dataRoute.MatchString(p) && (r.Method == http.MethodGet || r.Method == http.MethodPost ||
			(r.Method == http.MethodDelete && strings.HasPrefix(p, "/v1/documents/events/")))
		if !ok || (p == "/v1/query" && r.Method != http.MethodPost) {
			http.Error(w, "not part of the demo", http.StatusNotFound)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		data.ServeHTTP(w, r)
	}
	for _, m := range []string{"GET", "POST", "DELETE"} {
		mux.HandleFunc(m+" /api/data/", dataHandler)
	}
	storage := proxy(h.storage, "/api/storage")
	mux.HandleFunc("PUT /api/storage/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/storage")
		switch {
		case storageRoute.MatchString(p):
		case ownRoute.MatchString(p):
			if r.Header.Get("Content-Type") != "image/jpeg" {
				http.Error(w, "send your flyer as image/jpeg", http.StatusUnsupportedMediaType)
				return
			}
			if r.ContentLength > maxOwnFlyer {
				http.Error(w, "that flyer is too big (2 MiB at most)", http.StatusRequestEntityTooLarge)
				return
			}
			if !h.ownLimit.allow(time.Now()) {
				http.Error(w, "lots of people are reading flyers right now, try again in a minute", http.StatusTooManyRequests)
				return
			}
		default:
			http.Error(w, "not part of the demo", http.StatusNotFound)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxOwnFlyer)
		storage.ServeHTTP(w, r)
	})
	return securityHeaders(mux)
}

func proxy(target *url.URL, prefix string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = strings.TrimSuffix(target.Path, "/") + strings.TrimPrefix(pr.In.URL.Path, prefix)
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Cookie")
		},
	}
}

func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob: https://flyer-base.com; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

type flyer struct {
	ID    string  `json:"id"`
	Title *string `json:"title"`
	Venue *string `json:"venue"`
	Start *string `json:"start"`
}

func (h *host) listFlyers(w http.ResponseWriter, _ *http.Request) {
	var out []flyer
	for _, c := range golden.Cases() {
		if _, err := fs.Stat(golden.Flyers, "flyers/"+c.ID+".png"); err != nil {
			continue
		}
		out = append(out, flyer{ID: c.ID, Title: c.Expect.Title, Venue: c.Expect.Venue, Start: c.Expect.Start})
	}
	writeJSON(w, http.StatusOK, out)
}

type user struct {
	UID   string   `json:"uid"`
	Token string   `json:"token"`
	Roles []string `json:"roles,omitempty"`
}

// newSession signs in Alice (the visitor) and Carol (an approver).
func (h *host) newSession(w http.ResponseWriter, r *http.Request) {
	if !h.limit.allow(time.Now()) {
		http.Error(w, "the demo is busy, try again in a minute", http.StatusTooManyRequests)
		return
	}
	ctx := r.Context()
	if err := h.clearStale(ctx, time.Now()); err != nil {
		slog.WarnContext(ctx, "clear finished runs", "err", err)
	}
	alice, _, err := h.signIn(ctx)
	if err != nil {
		h.fail(w, "sign in Alice", err)
		return
	}
	carol, refresh, err := h.signIn(ctx)
	if err != nil {
		h.fail(w, "sign in Carol", err)
		return
	}
	admin, err := h.workloadToken(ctx)
	if err != nil {
		h.fail(w, "admin token", err)
		return
	}
	body, _ := json.Marshal(map[string]any{"uid": carol.UID, "roles": []string{"approver"}})
	if err := h.call(ctx, http.MethodPost, h.auth, "/v1/accounts:setClaims", admin, "application/json", body, nil); err != nil {
		h.fail(w, "make Carol an approver", err)
		return
	}
	var t struct {
		AccessToken string `json:"access_token"`
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
	if err := h.call(ctx, http.MethodPost, h.auth, "/v1/token", "", "application/x-www-form-urlencoded", []byte(form.Encode()), &t); err != nil {
		h.fail(w, "refresh Carol's token", err)
		return
	}
	carol.Token = t.AccessToken
	carol.Roles = []string{"approver"}
	writeJSON(w, http.StatusOK, map[string]user{"alice": alice, "carol": carol})
}

func (h *host) fail(w http.ResponseWriter, what string, err error) {
	slog.Error(what, "err", err)
	http.Error(w, "could not start the demo: "+what, http.StatusBadGateway)
}

func (h *host) signIn(ctx context.Context) (user, string, error) {
	var t struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := h.call(ctx, http.MethodPost, h.auth, "/v1/accounts:signInAnonymously", "", "", nil, &t); err != nil {
		return user{}, "", err
	}
	sub, err := subject(t.AccessToken)
	return user{UID: sub, Token: t.AccessToken}, t.RefreshToken, err
}

func (h *host) workloadToken(ctx context.Context) (string, error) {
	c, err := h.tokens.For(ctx, nil, false)
	if err != nil {
		return "", err
	}
	b, ok := c.(agent.Bearer)
	if !ok {
		return "", errors.New("unexpected credential type")
	}
	return string(b), nil
}

type eventDoc struct {
	Path string `json:"path"`
	Data struct {
		Status    string `json:"status"`
		Published bool   `json:"published"`
	} `json:"data"`
}

func (h *host) events(ctx context.Context, tok string) ([]eventDoc, error) {
	var res struct {
		Documents []eventDoc `json:"documents"`
	}
	q, _ := json.Marshal(map[string]any{"collection": "events", "limit": 500})
	err := h.call(ctx, http.MethodPost, h.data, "/v1/query", tok, "application/json", q, &res)
	return res.Documents, err
}

func (h *host) deleteEvent(ctx context.Context, tok, path string) error {
	return h.call(ctx, http.MethodDelete, h.data, "/v1/documents/"+path, tok, "", nil, nil)
}

// clearStale deletes, before a new session, every published event and
// every event older than staleAfter: a run someone left half done (say, a
// flagged Poetry Slam nobody approved) would otherwise flag the next
// visitor's Jazz Night. Only runs from the last couple of minutes stay.
func (h *host) clearStale(ctx context.Context, now time.Time) error {
	tok, err := h.workloadToken(ctx)
	if err != nil {
		return err
	}
	docs, err := h.events(ctx, tok)
	if err != nil {
		return err
	}
	for _, d := range docs {
		h.mu.Lock()
		first, ok := h.seen[d.Path]
		if !ok {
			h.seen[d.Path] = now
			first = now
		}
		h.mu.Unlock()
		if d.Data.Published || now.Sub(first) >= staleAfter {
			if err := h.deleteEvent(ctx, tok, d.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// staleAfter is how long a run may sit before a new session clears it.
const staleAfter = 2 * time.Minute

func (h *host) sweepLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if err := h.sweep(ctx, now); err != nil {
				slog.WarnContext(ctx, "sweep", "err", err)
			}
		}
	}
}

// sweep deletes events maxAge after it first saw them.
func (h *host) sweep(ctx context.Context, now time.Time) error {
	tok, err := h.workloadToken(ctx)
	if err != nil {
		return err
	}
	docs, err := h.events(ctx, tok)
	if err != nil {
		return err
	}
	h.mu.Lock()
	live := map[string]bool{}
	var old []string
	for _, d := range docs {
		live[d.Path] = true
		first, ok := h.seen[d.Path]
		if !ok {
			h.seen[d.Path] = now
		} else if now.Sub(first) >= h.maxAge {
			old = append(old, d.Path)
		}
	}
	for p := range h.seen {
		if !live[p] {
			delete(h.seen, p)
		}
	}
	h.mu.Unlock()
	for _, p := range old {
		if err := h.deleteEvent(ctx, tok, p); err != nil {
			return err
		}
	}
	if len(old) > 0 {
		slog.InfoContext(ctx, "swept old events", "count", len(old))
	}
	return nil
}

func (h *host) call(ctx context.Context, method string, base *url.URL, path, bearer, contentType string, body []byte, out any) error {
	u := *base
	u.Path = strings.TrimSuffix(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := h.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// subject reads the sub claim of a token the Auth API just issued.
func subject(tok string) (string, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", errors.New("not a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	var c struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(b, &c); err != nil || c.Sub == "" {
		return "", errors.New("token has no sub")
	}
	return c.Sub, nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// limiter allows max events per rolling minute.
type limiter struct {
	mu    sync.Mutex
	max   int
	times []time.Time
}

func (l *limiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := 0
	for cut < len(l.times) && now.Sub(l.times[cut]) >= time.Minute {
		cut++
	}
	l.times = l.times[cut:]
	if len(l.times) >= l.max {
		return false
	}
	l.times = append(l.times, now)
	return true
}
