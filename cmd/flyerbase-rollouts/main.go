// Command flyerbase-rollouts runs the rollout engine for one project env: it
// keeps rollouts in a JetStream KV bucket, moves release pointers and
// Knative traffic, checks Prometheus, and publishes rollout events. See
// docs/rollouts.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rollout/httproute"
	"github.com/ns-consult/flyerbase/internal/rollout/knative"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	telemetry.Logs("flyerbase-rollouts")
	if err := run(); err != nil {
		slog.Error("flyerbase-rollouts", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8282", "API address for deploy tokens of the Auth API, which name the targets that their holder may move")
	operatorAddr := flag.String("operator-addr", "127.0.0.1:8283", "API address that trusts every caller; keep it on loopback, where kubectl port-forward gets to; empty for none")
	issuer := flag.String("issuer", "", "token issuer (the Auth API's -issuer); without it -addr serves no rollouts")
	audience := flag.String("audience", "", "audience of the environment's tokens (default fb-{project}-{env})")
	jwksURL := flag.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "KV bucket and deploy stream replicas")
	prom := flag.String("prometheus", "", "Prometheus URL for checks; empty disables checks")
	kn := flag.Bool("knative", false, "also move Knative Service traffic, and the weights of httproute/ targets, for kind function (needs in-cluster RBAC)")
	flag.Parse()

	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-rollouts")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := natsconn.Connect(*natsURL, nats.Name("flyerbase-rollouts"), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := natsconn.JetStream(nc)
	if err != nil {
		return err
	}
	kv, err := js.CreateOrUpdateKeyValue(ctx, rollout.BucketConfig(subject.EnvStream(*project, *env, "ROLLOUTS"), *replicas))
	if err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	deployStream := subject.EnvStream(*project, *env, "DEPLOY")
	if _, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: deployStream, Subjects: []string{subject.DeployFilter(*project, *env)},
		Replicas: *replicas, MaxAge: 365 * 24 * time.Hour, Duplicates: 2 * time.Minute,
	}); err != nil {
		return fmt.Errorf("deploy stream: %w", err)
	}

	pointer := rollout.PointerRouter{KV: kv}
	fn := rollout.Router(pointer)
	if *kn {
		rc, err := knative.InCluster()
		if err != nil {
			return err
		}
		services, routes := rollout.Chain(knative.Router{Client: rc}, pointer), httproute.Router{API: rc}
		fn = rollout.RouterFunc(func(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
			if httproute.Is(spec.Target) {
				return routes.Route(ctx, spec, t)
			}
			return services.Route(ctx, spec, t)
		})
	}
	c := &rollout.Controller{
		Routers: map[rollout.Kind]rollout.Router{
			rollout.KindFunction: fn,
			rollout.KindRuleSet:  pointer,
			rollout.KindAgent:    pointer,
			rollout.KindSite:     pointer,
			rollout.KindConfig:   pointer,
		},
		Emitter: rollout.StreamEmitter{JS: js, Subject: func(id string) string { return subject.Deploy(*project, *env, id) }},
		Source:  fmt.Sprintf("//flyerbase/projects/%s/envs/%s/rollouts", *project, *env),
	}
	if *prom != "" {
		c.Metrics = rollout.Prometheus{URL: *prom, Client: &http.Client{Timeout: 10 * time.Second}}
	}
	m := rollout.NewManager(c)
	m.Store = rollout.KVStore{KV: kv}
	if err := m.Restore(ctx); err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return fmt.Errorf("restore: %w", err)
	}
	go m.Run(ctx)

	mux := http.NewServeMux()
	if *audience == "" {
		*audience = fmt.Sprintf("fb-%s-%s", *project, *env)
	}
	if *issuer != "" {
		mux.Handle("/v1/", rollout.DeployHandler(m, &authn.Verifier{Issuer: *issuer, Audience: deploytoken.Audience(*audience), JWKSURL: *jwksURL}))
	} else {
		mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) {
			deploytoken.Answer(w, http.StatusForbidden, "forbidden", "this service takes no tokens, since it runs without -issuer: an operator reaches it at its -operator-addr")
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if nc.Status() != nats.CONNECTED {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	servers := []*http.Server{{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}}
	if *operatorAddr != "" {
		servers = append(servers, &http.Server{Addr: *operatorAddr, Handler: rollout.Handler(m), ReadHeaderTimeout: 5 * time.Second})
	}
	slog.InfoContext(ctx, "listening", "addr", *addr, "operators", *operatorAddr, "bucket", kv.Bucket())
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.ServeAll(told, grace, servers...)
}
