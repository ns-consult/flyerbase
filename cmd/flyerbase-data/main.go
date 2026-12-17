// Command flyerbase-data serves the Data API for one database and runs its
// projection materializer. See docs/data-api.md.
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

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-data", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	pgURL := flag.String("pg", "", "Postgres URL for the projection")
	rulesURL := flag.String("rules", "http://flyerbase-rules:8181", "rules engine base URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	db := flag.String("database", "default", "database")
	replicas := flag.Int("replicas", 1, "commit log stream replicas")
	typeMap := flag.String("types", "", "collection=EntityType pairs, comma separated, e.g. posts=Post,events=Event")
	materialize := flag.Bool("materialize", true, "run the projection materializer in this process")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer); bearer tokens are verified against its JWKS")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}

	types, err := parseTypes(*typeMap)
	if err != nil {
		return err
	}
	scope := subject.Scope{Project: *project, Env: *env, Database: *db}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-data")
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

	log := &commitlog.Log{JS: js, Scope: scope}
	if err := log.Ensure(ctx, *replicas); err != nil {
		return fmt.Errorf("stream: %w", err)
	}
	store := &projection.Store{Pool: pool}
	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if *materialize {
		gen, err := store.Live(ctx)
		if err != nil {
			return err
		}
		go func() {
			m := &projection.Materializer{JS: js, Scope: scope, Store: store, Gen: gen}
			if err := m.Run(ctx); err != nil {
				slog.Error("materializer stopped", "err", err)
				stop()
			}
		}()
	}

	api := &dataapi.API{
		Log: log, Store: store, Rules: &rules.Client{BaseURL: *rulesURL}, Types: types,
		Source:             fmt.Sprintf("//flyerbase/projects/%s/envs/%s/databases/%s", *project, *env, *db),
		TrustPayloadHeader: *trustHeader,
	}
	if *issuer != "" {
		api.Verifier = &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL}
	}
	srv := &http.Server{Addr: *addr, Handler: api.Handler(), ReadHeaderTimeout: 5 * time.Second}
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

func parseTypes(s string) (map[string]string, error) {
	out := map[string]string{}
	if s == "" {
		return out, nil
	}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("bad -types entry %q", pair)
		}
		out[k] = v
	}
	return out, nil
}
