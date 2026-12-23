// Command flyerbase-config runs beside flagd and serves the Config API's flag
// sets (docs/config.md):
//
//   - on -sync-addr (loopback), GET /v1/sets/{set}: the current revision of
//     each set from the config stream, which flagd polls as an http source;
//   - on -addr, the OFREP endpoints (/ofrep/v1/evaluate/flags...), with the
//     caller verified and the evaluation context's targetingKey and
//     flyerbase attributes set from the token, proxied to flagd.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	identity "github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-config", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "OFREP listen address")
	syncAddr := flag.String("sync-addr", "127.0.0.1:8090", "listen address of the sync source flagd polls")
	flagdURL := flag.String("flagd", "http://127.0.0.1:8016", "flagd's OFREP address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect within seconds, not at token expiry (internal/liveauth)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "config stream replicas")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer)")
	audience := flag.String("audience", "", "token audience (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	firebase := identity.RegisterFirebaseFlags(flag.CommandLine)
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)")
	flag.Parse()

	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	if err := firebase.Check(*issuer); err != nil {
		return err
	}
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	upstream, err := url.Parse(*flagdURL)
	if err != nil {
		return fmt.Errorf("-flagd: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-config")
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
	ce := config.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := ce.Ensure(ctx); err != nil {
		return fmt.Errorf("config stream: %w", err)
	}
	cache := &config.Cache{Env: ce}
	go func() {
		for ctx.Err() == nil {
			if err := cache.Run(ctx); err != nil && ctx.Err() == nil {
				slog.Error("config cache stopped; restarting", "err", err)
				time.Sleep(2 * time.Second)
			}
		}
	}()

	auth := caller.Authenticator{TrustPayloadHeader: *trustHeader}
	var flyerbaseTokens *authn.Verifier
	if *issuer != "" {
		flyerbaseTokens = &authn.Verifier{Issuer: *issuer, Audience: *audience, JWKSURL: *jwksURL}
	}
	firebase.Apply(&auth, js, *project, *env, flyerbaseTokens)
	if *liveRoles {
		auth.Live = liveauth.Start(ctx, js, *project, *env, 10*time.Second)
	}
	public := http.NewServeMux()
	public.Handle("/ofrep/", (&config.Proxy{Flagd: upstream, Auth: auth}).Handler())
	public.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	public.Handle("GET /metrics", telemetry.MetricsHandler())

	servers := []*http.Server{
		{Addr: *addr, Handler: public, ReadHeaderTimeout: 5 * time.Second},
		{Addr: *syncAddr, Handler: cache.SyncHandler(), ReadHeaderTimeout: 5 * time.Second},
	}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	slog.Info("listening", "ofrep", *addr, "sync", *syncAddr, "flagd", *flagdURL)
	select {
	case <-ctx.Done():
	case err := <-errc:
		stop()
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(sctx)
	}
	return nil
}
