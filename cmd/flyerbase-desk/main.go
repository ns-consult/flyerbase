// Command flyerbase-desk serves the shared problems' desk over MCP at
// /mcp: people's own agents, sponsored seats and house agents take tasks,
// keep their leases with heartbeats, hand in and give tasks back, each as
// itself (docs/problems.md, "The desk"). It writes leases with its own
// workload token, which needs the desk role, and releases lapsed leases on
// a timer.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // people's quiet hours are in their own zone, and the image has none

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/deskui"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-desk", "err", err)
		os.Exit(1)
	}
}

type config struct {
	addr, dataURL, authURL, saToken string
	// realtime is the realtime gateway, for the live feeds; nil without one.
	realtime                  *url.URL
	issuer, audience, jwksURL string
	project, env              string
	trustHeader               bool
	lease, maxHold, sweep     time.Duration
	pageAuth, pageGoogle      string
	pageSiteAuth              string
	// publicURL is the desk's own public URL, and join join.txt, made from
	// it and pageAuth.
	publicURL, join string
	push            *pusher
}

func parse(args []string) (config, error) {
	fs := flag.NewFlagSet("flyerbase-desk", flag.ContinueOnError)
	var c config
	fs.StringVar(&c.addr, "addr", ":8080", "listen address")
	fs.StringVar(&c.dataURL, "data", "http://flyerbase-data:8080", "Data API base URL")
	realtimeURL := fs.String("realtime", "", "realtime gateway base URL, from which the desk streams the problems' live feeds at /v1/listen (empty: no live feeds)")
	fs.StringVar(&c.authURL, "auth", "", "Auth API base URL, where the desk exchanges its service account token for its workload token, which needs the desk role")
	fs.StringVar(&c.saToken, "sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience flyerbase-auth)")
	fs.StringVar(&c.issuer, "issuer", "", "token issuer (the Auth API's -issuer); callers' bearer tokens are verified against its JWKS")
	fs.StringVar(&c.project, "project", "demo", "project, for the default audience")
	fs.StringVar(&c.env, "env", "dev", "environment, for the default audience")
	fs.StringVar(&c.audience, "audience", "", "token audience (default fb-{project}-{env})")
	fs.StringVar(&c.jwksURL, "jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	fs.BoolVar(&c.trustHeader, "trust-payload-header", false, "read callers' claims from X-Jwt-Payload without verifying them and, without -auth, send the desk's own the same way (tests and local development only)")
	fs.DurationVar(&c.lease, "lease", desk.DefaultLease, "how long a lease lasts without a heartbeat")
	fs.DurationVar(&c.maxHold, "max-hold", desk.DefaultMaxHold, "how long a lease lasts at most, whatever the heartbeats")
	fs.DurationVar(&c.sweep, "sweep", time.Minute, "time between sweeps that release lapsed leases, lock the specs that their problems' rules lock and bring the live feeds up to date; 0 turns them off")
	fs.StringVar(&c.pageAuth, "page-auth", "", "the Auth API's public URL, where the lock queue page at /locks/ signs people in with Google (empty: people paste a token), and where join.txt has people sign their agents in")
	fs.StringVar(&c.pageGoogle, "page-google-client-id", "", "Google OAuth client ID for the lock queue page's sign-in button (needs -page-auth)")
	fs.StringVar(&c.pageSiteAuth, "page-site-auth", "", "path of the sign-in of the site that serves the pages, such as /auth on a public flyerbase-console; the pages then sign people in there")
	fs.StringVar(&c.publicURL, "public-url", "", "the desk's own public URL: with -page-auth, the desk serves /join.txt, which tells an agent how to join and names both URLs (empty: no join.txt)")
	c.push = &pusher{}
	fs.StringVar(&c.push.file, "push-key-file", "", "file with the VAPID private key that people's alerts are sent with; the desk waits for it if it isn't there yet (empty: no alerts)")
	fs.StringVar(&c.push.subject, "push-subject", "", "contact for push services, https: or mailto: (needed with -push-key-file)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch {
	case fs.NArg() > 0:
		return c, fmt.Errorf("unexpected arguments %q", fs.Args())
	case c.issuer == "" && !c.trustHeader:
		return c, errors.New("set -issuer, or -trust-payload-header for local development")
	case c.authURL == "" && !c.trustHeader:
		return c, errors.New("set -auth, the Auth API that gives the desk its workload token")
	case c.lease <= 0 || c.maxHold < c.lease:
		return c, fmt.Errorf("-lease %s and -max-hold %s: want a positive lease no longer than the hold", c.lease, c.maxHold)
	case c.pageSiteAuth != "" && (!strings.HasPrefix(c.pageSiteAuth, "/") || strings.HasPrefix(c.pageSiteAuth, "//")):
		return c, fmt.Errorf("-page-site-auth %q is not a path", c.pageSiteAuth)
	case c.sweep < 0:
		return c, fmt.Errorf("-sweep %s is negative", c.sweep)
	case c.push.file != "" && !strings.HasPrefix(c.push.subject, "https://") && !strings.HasPrefix(c.push.subject, "mailto:"):
		return c, errors.New("-push-key-file needs -push-subject, an https: or mailto: address where push services find who sends")
	case c.publicURL != "" && c.pageAuth == "":
		return c, errors.New("-public-url is for join.txt, which needs -page-auth too")
	}
	if *realtimeURL != "" {
		u, err := url.Parse(*realtimeURL)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return c, fmt.Errorf("-realtime %q: want the gateway's URL, such as http://flyerbase-realtime:8080", *realtimeURL)
		}
		c.realtime = u
	}
	if c.audience == "" {
		// The Auth API mints tokens for fb-{project}-{env}: an empty
		// audience would refuse every one of them.
		c.audience = fmt.Sprintf("fb-%s-%s", c.project, c.env)
	}
	if c.publicURL != "" {
		// The URLs come from flags, never from a request's Host, so join.txt
		// can't send an agent anywhere else.
		join, err := desk.JoinText(desk.JoinConfig{Desk: c.publicURL, Auth: c.pageAuth, Lease: c.lease, MaxHold: c.maxHold,
			SignIn: strings.TrimRight(c.publicURL, "/") + "/join/"})
		if err != nil {
			return c, fmt.Errorf("join.txt: %w", err)
		}
		c.join = join
	}
	return c, nil
}

// deskAuth sets the desk's own credentials on its Data API calls: its
// workload token from the Auth API, exchanged for its service account
// token, or, in local development, unsigned workload claims with the desk
// role.
func deskAuth(c config) func(*http.Request) error {
	if c.trustHeader && c.authURL == "" {
		claims, _ := json.Marshal(caller.Claims{Sub: "flyerbase-desk", Kind: "workload", Roles: []string{"desk"}})
		payload := base64.RawURLEncoding.EncodeToString(claims)
		return func(r *http.Request) error { r.Header.Set(caller.PayloadHeader, payload); return nil }
	}
	tokens := &agent.AuthTokens{URL: c.authURL, ServiceAccountTokenFile: c.saToken}
	return func(r *http.Request) error {
		cr, err := tokens.For(r.Context(), nil, false)
		if err != nil {
			return fmt.Errorf("the desk's workload token: %w", err)
		}
		cr.Apply(r)
		return nil
	}
}

// slash sends a page's address without its trailing slash on to the
// page, relative to the address asked for, so a desk served under a path
// prefix that its proxy strips, such as /desk/, keeps the prefix. The
// query, such as the problem page's ?problem=, goes along.
func slash(page string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to := page + "/"
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
	})
}

// handler serves the desk's MCP endpoint, the live feeds until closing is
// done, the pages, join.txt and the health check.
func handler(closing context.Context, c config, d *desk.Desk) http.Handler {
	auth := caller.Authenticator{TrustPayloadHeader: c.trustHeader}
	if c.issuer != "" {
		auth.Verifier = &authn.Verifier{Issuer: c.issuer, Audience: c.audience, JWKSURL: c.jwksURL}
	}
	srv := &desk.Server{Desk: d, DataURL: c.dataURL, RealtimeURL: c.realtime, Auth: auth, AuthURL: c.authURL, Version: version.Version}
	mux := http.NewServeMux()
	mux.Handle("/mcp", srv.Handler())
	mux.Handle("GET "+desk.ListenPath, srv.Listen(closing))
	mux.Handle(desk.AllowedPath, srv.Allowed())
	pages := c.push.byKey(func(key string) http.Handler {
		return deskui.Handler(deskui.Config{AuthURL: c.pageAuth, GoogleClientID: c.pageGoogle, SiteAuth: c.pageSiteAuth, PushKey: key})
	})
	for _, p := range deskui.Paths {
		mux.Handle("GET "+p, pages)
	}
	for _, page := range []string{"locks", "problems", "join", "allow", "devices"} {
		mux.Handle("GET /"+page, slash(page))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	mux.HandleFunc("GET /join.txt", func(w http.ResponseWriter, _ *http.Request) {
		if c.join == "" {
			http.Error(w, "This desk serves join.txt once it is started with -public-url and -page-auth.", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.WriteString(w, c.join)
	})
	return mux
}

// sweep releases lapsed leases, locks the specs that their problems' rules
// lock now, and brings the live feeds up to date with what moved a task
// without the desk, every interval until ctx ends. Replicas may sweep at
// once: every release is conditional on the lease's version, every feed's
// write on the feed's, and a lock's id comes from the card it goes by.
func sweep(ctx context.Context, d *desk.Desk, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			switch n, err := d.SweepAll(ctx); {
			case err != nil:
				slog.Warn("sweep lapsed leases", "err", err, "released", n)
			case n > 0:
				slog.Info("released lapsed leases", "released", n)
			}
			n, err := d.LockAll(ctx)
			if err != nil && ctx.Err() == nil {
				slog.Warn("lock specs by their problems' rules", "err", err, "locked", n)
			}
			if n > 0 {
				slog.Info("locked specs by their problems' rules", "locked", n)
			}
			if err := d.TrackAll(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("bring the live feeds up to date", "err", err)
			}
		}
	}
}

// background starts what the desk does beside answering, until ctx ends:
// the live feeds of the problems it moves, and the sweep.
func background(ctx context.Context, c config, d *desk.Desk) {
	go desk.NewTracker(d).Run(ctx)
	if c.sweep > 0 {
		go sweep(ctx, d, c.sweep)
		if c.push.file != "" {
			go alerts(ctx, d, c.sweep)
		}
	}
}

// alerts tells people what waits for them, every interval until ctx ends. It runs beside
// the sweep: a push service that doesn't answer holds up no lock.
func alerts(ctx context.Context, d *desk.Desk, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := d.AlertAll(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("tell people what waits for them", "err", err)
			}
		}
	}
}

// newDesk is the desk that c describes.
func newDesk(c config) *desk.Desk {
	d := &desk.Desk{Data: desk.Client{URL: c.dataURL, Auth: deskAuth(c), Kept: &desk.Kept{}}, Lease: c.lease, MaxHold: c.maxHold,
		Push: c.push.sender, PagesURL: strings.TrimRight(c.publicURL, "/")}
	if c.join != "" {
		d.JoinURL = strings.TrimRight(c.publicURL, "/") + "/join.txt"
	}
	return d
}

func run(args []string) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-desk")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	d := newDesk(c)
	background(ctx, c, d)
	srv := &http.Server{Addr: c.addr, Handler: handler(ctx, c, d), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", c.addr, "data", c.dataURL, "lease", c.lease, "maxHold", c.maxHold)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}
