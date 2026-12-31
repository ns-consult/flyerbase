// Command flyerbase-realtime serves realtime listeners for one database:
// a snapshot from the projection, then changes read from the commit log.
// It is stateless; run as many replicas as needed. See docs/realtime.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	identity "github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/cors"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/pgconnect"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-realtime")
	if err := run(); err != nil {
		slog.Error("flyerbase-realtime", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	pgURL := flag.String("pg", "", "Postgres URL of the projection (read only)")
	replicas := flag.Int("replicas", 1, "replicas of the hibernation bucket, if it has to create it")
	hibernateOn := flag.Bool("hibernate", false, "stamp projection activity, so listeners wake a hibernated database (internal/hibernate)")
	rulesURL := flag.String("rules", "http://flyerbase-rules:8181", "rules engine base URL")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect on open listeners within seconds (internal/liveauth)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	db := flag.String("database", "default", "database")
	typeMap := flag.String("types", "", "collection=EntityType pairs, as for flyerbase-data")
	fsRuleset := flag.String("firestore-ruleset", "", "directory of a ruleset imported with `flyerbase rules import`, for its paths.json; replaces -types, as for flyerbase-data (docs/rules-firestore.md)")
	issuer := flag.String("issuer", "", "token issuer; bearer tokens are verified against its JWKS")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebase := identity.RegisterFirebaseFlags(flag.CommandLine)
	sharesFile := flag.String("shares", "", "JSON file of the collections this environment shares read-only with other project environments, as for flyerbase-data (ADR-0019); a removed or expired share closes its listeners within -heartbeat")
	sharesEvery := flag.Duration("shares-interval", 10*time.Second, "how often -shares is reloaded")
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	heartbeat := flag.Duration("heartbeat", 15*time.Second, "sync event interval on idle listeners")
	maxDuration := flag.Duration("max-duration", time.Hour, "close SSE listeners after this long so clients reconnect with a fresh token")
	origins := flag.String("ws-origins", "", "comma-separated page origins (host patterns) allowed to open a WebSocket; empty allows any")
	maxDocuments := flag.Int("max-documents", 10000, "documents a listener with documents=all may hold in memory; past it the listener ends with an error")
	maxTargets := flag.Int("ws-max-listeners", 100, "listeners per WebSocket connection")
	buffer := flag.Int("buffer", 10000, "recent document events kept in memory for listeners")
	shards := flag.Int("shards", 1, "commit log shards of the database (ADR-0013), as for flyerbase-data; above 1 only document listeners work yet")
	corsList := flag.String("cors-origins", "", cors.Usage)
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	corsOrigins, err := cors.Parse(*corsList)
	if err != nil {
		return err
	}
	if err := firebase.Check(*issuer); err != nil {
		return err
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	types := map[string]string{}
	for _, pair := range strings.Split(*typeMap, ",") {
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return fmt.Errorf("bad -types entry %q", pair)
		}
		types[k] = v
	}
	rulesClient := &rules.Client{BaseURL: *rulesURL}
	var manifest *firestore.Manifest
	var manifests *dataapi.Manifests
	if *fsRuleset != "" {
		var err error
		if manifests, err = dataapi.NewManifests(rulesClient, *fsRuleset); err != nil {
			return fmt.Errorf("-firestore-ruleset: %w", err)
		}
		manifest = manifests.Live()
	}
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-realtime")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := natsconn.JetStream(nc)
	if err != nil {
		return err
	}
	pool, err := pgconnect.New(ctx, *pgURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	// Close waits for the connections in use, so what uses them has to be told first,
	// also when the start fails further down.
	defer cancel()

	var sharded *commitlog.Sharded
	if *shards > 1 {
		// Only reads: the streams are flyerbase-data's to create.
		if sharded, err = commitlog.NewSharded(js, scope, *shards, 0, 0); err != nil {
			return fmt.Errorf("-shards: %w", err)
		}
	}
	if manifests != nil {
		go manifests.Follow(ctx, 5*time.Second)
	}
	api := &dataapi.API{
		Log: &commitlog.Log{JS: js, Scope: scope}, Shards: sharded, Store: &projection.Store{Pool: pool, Singles: &projection.SingleIndexes{}},
		Rules: rulesClient, Types: types, Firestore: manifest, Manifests: manifests, TrustPayloadHeader: *trustHeader,
		// Listeners take whatever query they are given; indexes only matter
		// for the snapshot, which is one page.
		AllowUnindexed: true,
	}
	if *issuer != "" {
		api.Verifier = firebase.Verifier(js, *project, *env, &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL})
	}
	api.AppCheck, api.RequireAppCheck = firebase.AppCheckVerifier(), *firebase.RequireAppCheck
	if *sharesFile != "" {
		if err := api.UseShares(ctx, *sharesFile, *sharesEvery, func(f string, a ...any) { slog.InfoContext(ctx, fmt.Sprintf(f, a...)) }); err != nil {
			return fmt.Errorf("-shares: %w", err)
		}
	}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope, Heartbeat: *heartbeat, MaxDuration: *maxDuration, MaxTargets: *maxTargets, Buffer: *buffer, MaxDocuments: *maxDocuments}
	defer gw.Close()
	if *liveRoles {
		w := liveauth.Start(ctx, js, *project, *env, 10*time.Second)
		api.Live, gw.Users = w, w
	}
	if *origins != "" {
		gw.OriginPatterns = strings.Split(*origins, ",")
	}
	h := otelhttp.NewHandler(gw.Handler(), "realtime")
	if *hibernateOn {
		kv, err := hibernate.Ensure(ctx, js, *project, *env, *replicas)
		if err != nil {
			return fmt.Errorf("hibernate bucket: %w", err)
		}
		h = hibernate.Middleware(&hibernate.Tracker{KV: kv}, h)
	}
	pages := cors.Rule{
		Origins: corsOrigins,
		Methods: []string{"GET"},
		Headers: []string{"Authorization", "Last-Event-ID", authn.AppCheckHeader},
	}
	srv := &http.Server{Addr: *addr, Handler: pages.Handler(telemetry.WithMetrics(h)), ReadHeaderTimeout: 5 * time.Second}
	srv.RegisterOnShutdown(gw.End)
	slog.InfoContext(ctx, "listening", "addr", *addr, "stream", scope.Stream())
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}
