// Command flyerbase-modelgw is the model gateway: the only egress from
// agents to model providers. Provider credentials live in its environment
// only. See docs/agents.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/examples/flyer-triage/stub"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/liveauth"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-modelgw", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	liveRoles := flag.Bool("live-roles", true, "follow the identity stream so role changes and disabled users take effect within seconds, not at token expiry (internal/liveauth)")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	models := flag.String("models", "/etc/flyerbase/models", "directory of Model manifests (*.yaml)")
	budgets := flag.String("budgets", "", `JSON object of tokens per session by agent, e.g. {"flyer-extractor": 40000}`)
	defBudget := flag.Int("default-budget", 50000, "tokens per session for agents not in -budgets (0: unlimited)")
	swarms := flag.String("swarms", "", "directory of Swarm manifests (*.yaml); members of a swarm with budget.tokens share that budget per window")
	corrBudget := flag.Int("correlation-budget", 0, "tokens shared by every agent session caused by one event chain (its correlation id), so agents reacting to each other cannot spend without bound (0: unlimited)")
	issuer := flag.String("issuer", "", "token issuer; agent bearer tokens are verified against its JWKS")
	trustHeader := flag.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload unverified (tests and local development only)")
	replicas := flag.Int("replicas", 1, "agents stream and budget bucket replicas")
	geminiProject := flag.String("gemini-project", os.Getenv("GOOGLE_CLOUD_PROJECT"), "Google Cloud project for Gemini on Vertex AI (workload identity); empty uses GEMINI_API_KEY")
	geminiLocation := flag.String("gemini-location", "global", "Vertex AI location for Gemini")
	flag.Parse()
	if *issuer == "" && !*trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-modelgw")
	if err != nil {
		return err
	}
	defer func() { _ = shutdown(context.Background()) }()

	g := &modelgw.Gateway{
		Models: map[string]v1alpha1.ModelSpec{}, Budgets: map[string]int{}, DefaultBudget: *defBudget, CorrelationBudget: *corrBudget,
		Providers: map[string]modelgw.Provider{"anthropic": modelgw.NewAnthropic(), "hash": modelgw.Hash{}, stub.ProviderName: stub.Provider()},
		Project:   *project, Env: *env, Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/modelgw", *project, *env),
		Auth: caller.Authenticator{TrustPayloadHeader: *trustHeader},
	}
	if *issuer != "" {
		g.Auth.Verifier = &authn.Verifier{Issuer: *issuer, Audience: fmt.Sprintf("fb-%s-%s", *project, *env)}
	}
	files, _ := filepath.Glob(filepath.Join(*models, "*.yaml"))
	for _, f := range files {
		m, err := v1alpha1.LoadModel(f)
		if err != nil {
			return err
		}
		g.Models[m.Metadata.Name] = m.Spec
	}
	for name, m := range g.Models {
		if m.Provider != "gemini" || g.Providers["gemini"] != nil {
			continue
		}
		gem, err := modelgw.NewGemini(*geminiProject, *geminiLocation)
		if err != nil {
			return fmt.Errorf("model %s: %w", name, err)
		}
		g.Providers["gemini"] = gem
	}
	if *swarms != "" {
		files, _ := filepath.Glob(filepath.Join(*swarms, "*.yaml"))
		for _, f := range files {
			sw, err := v1alpha1.LoadSwarm(f)
			if err != nil {
				return err
			}
			g.Swarms = append(g.Swarms, sw)
		}
	}
	if len(g.Models) == 0 {
		return fmt.Errorf("no Model manifests in %s", *models)
	}
	if *budgets != "" {
		if err := json.Unmarshal([]byte(*budgets), &g.Budgets); err != nil {
			return fmt.Errorf("-budgets: %w", err)
		}
	}

	nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	if *liveRoles {
		g.Auth.Live = liveauth.Start(ctx, js, *project, *env, 10*time.Second)
	}
	if _, err := js.CreateOrUpdateStream(ctx, agent.StreamConfig(*project, *env, *replicas)); err != nil {
		return err
	}
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: fmt.Sprintf("FB_%s_%s_BUDGETS", *project, *env), TTL: 7 * 24 * time.Hour, Replicas: *replicas,
	})
	if err != nil {
		return err
	}
	g.JS, g.Budget = js, modelgw.KVBudget{KV: kv}
	// Swarm runs (ADR-0015): the console's run controller records each
	// run here; calls in a run that is over are refused.
	runs, err := js.CreateOrUpdateKeyValue(ctx, modelgw.RunsBucket(*project, *env, *replicas))
	if err != nil {
		return err
	}
	g.Runs = modelgw.KVRuns{KV: runs}

	srv := &http.Server{Addr: *addr, Handler: g.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("model gateway listening", "addr", *addr, "models", len(g.Models))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
