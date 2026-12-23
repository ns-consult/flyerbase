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
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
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
	issuer := flag.String("issuer", "", "token issuer; bearer tokens are verified against its JWKS")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebaseProject := flag.String("firebase-project", "", "also accept Firebase Auth ID tokens of this Firebase project, mapped to the Flyerbase user linked to them (needs -issuer)")
	firebaseJWKS := flag.String("firebase-jwks", "", "JWKS URL for Firebase ID tokens (default Google's securetoken keys)")
	appCheckProject := flag.String("firebase-app-check", "", "Firebase project number whose App Check tokens (X-Firebase-AppCheck) are verified and passed to rules as the caller's app")
	requireAppCheck := flag.Bool("require-app-check", false, "refuse requests without a valid App Check token (needs -firebase-app-check)")
	appCheckJWKS := flag.String("app-check-jwks", "", "JWKS URL for App Check tokens (default Google's App Check keys)")
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	heartbeat := flag.Duration("heartbeat", 15*time.Second, "sync event interval on idle listeners")
	maxDuration := flag.Duration("max-duration", time.Hour, "close SSE listeners after this long so clients reconnect with a fresh token")
	origins := flag.String("ws-origins", "", "comma-separated page origins (host patterns) allowed to open a WebSocket; empty allows any")
	maxTargets := flag.Int("ws-max-listeners", 100, "listeners per WebSocket connection")
	buffer := flag.Int("buffer", 10000, "recent document events kept in memory for listeners")
	shards := flag.Int("shards", 1, "commit log shards of the database (ADR-0013), as for flyerbase-data; above 1 only document listeners work yet")
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	if *requireAppCheck && *appCheckProject == "" {
		return errors.New("-require-app-check needs -firebase-app-check")
	}
	if *firebaseProject != "" && *issuer == "" {
		return errors.New("-firebase-project needs -issuer")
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
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-realtime")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, *pgURL)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()

	var sharded *commitlog.Sharded
	if *shards > 1 {
		// Only reads: the streams are flyerbase-data's to create.
		if sharded, err = commitlog.NewSharded(js, scope, *shards, 0, 0); err != nil {
			return fmt.Errorf("-shards: %w", err)
		}
	}
	api := &dataapi.API{
		Log: &commitlog.Log{JS: js, Scope: scope}, Shards: sharded, Store: &projection.Store{Pool: pool},
		Rules: &rules.Client{BaseURL: *rulesURL}, Types: types, TrustPayloadHeader: *trustHeader,
		// Listeners take whatever query they are given; indexes only matter
		// for the snapshot, which is one page.
		AllowUnindexed: true,
	}
	if *issuer != "" {
		api.Verifier = authn.Accept(&authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL},
			auth.FirebaseTokens(js, *project, *env, *firebaseProject, *firebaseJWKS))
	}
	if *appCheckProject != "" {
		api.AppCheck = &authn.AppCheckVerifier{ProjectNumber: *appCheckProject, JWKSURL: *appCheckJWKS}
		api.RequireAppCheck = *requireAppCheck
	}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope, Heartbeat: *heartbeat, MaxDuration: *maxDuration, MaxTargets: *maxTargets, Buffer: *buffer}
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
	srv := &http.Server{Addr: *addr, Handler: telemetry.WithMetrics(h), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("listening", "addr", *addr, "stream", scope.Stream())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
