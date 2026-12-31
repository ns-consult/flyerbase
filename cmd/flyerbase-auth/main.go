// Command flyerbase-auth serves the Auth API for one project environment:
// anonymous sign-in and upgrade, sign-in with an identity provider token,
// workload and agent tokens, on-behalf-of delegation, and the JWKS the
// gateway verifies tokens with. See docs/auth-api.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/erasure"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	if len(os.Args) > 1 && os.Args[1] == "realm" { // the job of deploy/charts/flyerbase-identity
		if err := auth.RealmCommand(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "realm:", err)
			os.Exit(1)
		}
		return
	}
	telemetry.Logs("flyerbase-auth")
	if err := run(); err != nil {
		slog.Error("flyerbase-auth", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	issuer := flag.String("issuer", "http://flyerbase-auth:8080", "token issuer (iss); the gateway fetches {issuer}/.well-known/jwks.json")
	keyDir := flag.String("keys", "", "directory of P-256 *.pem signing keys; empty generates an in-memory key (development only)")
	config := flag.String("config", "", "JSON config: upstreams, agents, workloads, hooks (docs/auth-api.md)")
	ttl := flag.Duration("ttl", 15*time.Minute, "ID token lifetime")
	refreshTTL := flag.Duration("refresh-ttl", 30*24*time.Hour, "refresh token lifetime")
	hookTimeout := flag.Duration("hook-timeout", 2*time.Second, "blocking hook timeout")
	accountRate := flag.Int("account-rate", 60, "tokens one account may get in a minute by signing in or refreshing, for each replica of this service; more get 429. 0 is no limit")
	replicas := flag.Int("replicas", 1, "identity stream replicas")
	recentSignIn := flag.Duration("recent-sign-in", auth.DefaultRecentSignIn, "with -self-erasure, how recently a user must have signed in to delete their account")
	selfErasure := flag.Bool("self-erasure", false, "serve DELETE /v1/users/me, which records a request in the erasure ledger (FB_{P}_{E}_ERASURE) for flyerbase-data -erasure to carry out")
	functionRevisions := flag.Bool("function-revisions", false, "put the Knative revision of the calling pod in workload tokens; needs get on pods in function namespaces")
	corsOrigins := flag.String("cors-origins", "", "comma-separated browser origins allowed to call the API, such as https://app.example")
	flag.Parse()

	cfg := &auth.Config{}
	if *config != "" {
		var err error
		if cfg, err = auth.LoadConfig(*config); err != nil {
			return err
		}
	}
	var keys *auth.KeySet
	var err error
	if *keyDir == "" {
		slog.Warn("no -keys given: using an in-memory signing key; every restart invalidates all tokens")
		keys, err = auth.EphemeralKeys("dev-" + time.Now().UTC().Format("20060102T150405"))
	} else {
		keys, err = auth.LoadKeys(*keyDir)
	}
	if err != nil {
		return err
	}

	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-auth")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	dir := &auth.Directory{JS: js, Project: *project, Env: *env, Source: "//auth/" + *project + "/" + *env}
	if err := dir.Ensure(ctx, *replicas); err != nil {
		return fmt.Errorf("stream: %w", err)
	}
	svc := &auth.Service{
		Project: *project, Env: *env,
		Issuer: &auth.Issuer{
			URL: *issuer, Audience: "fb-" + *project + "-" + *env,
			Keys: keys, TTL: *ttl, RefreshTTL: *refreshTTL,
		},
		Upstream: &auth.Verifier{Upstreams: cfg.Upstreams},
		Dir:      dir,
		Hooks:    &auth.Hooks{URLs: cfg.Hooks, Timeout: *hookTimeout},
		Config:   cfg,
		Accounts: auth.NewAccountLimiter(*accountRate),
	}
	if cfg.Passwords != nil {
		if svc.Passwords, err = auth.NewPasswords(cfg.Passwords); err != nil {
			return err
		}
	}
	if cfg.EmailLinks != nil {
		if svc.EmailLinks, err = auth.NewEmailLinks(ctx, dir, *cfg.EmailLinks, *replicas); err != nil {
			return err
		}
		// The mails that people were promised, once no more requests come.
		defer svc.EmailLinks.Close(grace)
	}
	if cfg.Phones != nil {
		if svc.Phones, err = auth.NewPhones(ctx, dir, *cfg.Phones, *replicas); err != nil {
			return err
		}
		defer svc.Phones.Close(grace)
	}
	if *functionRevisions {
		rc, err := rest.InClusterConfig()
		if err != nil {
			return fmt.Errorf("-function-revisions: %w", err)
		}
		kc, err := kubernetes.NewForConfig(rc)
		if err != nil {
			return err
		}
		svc.Pods = &auth.KubePods{Client: kc}
	}
	if *selfErasure {
		svc.EraseSelf = erasure.Ledger{JS: js, Project: *project, Env: *env}.RequestSelf
		svc.RecentSignIn = *recentSignIn
	}
	if len(cfg.EventStreams) > 0 {
		svc.Events = auth.JetStreamEvents{JS: js, Streams: cfg.EventStreams}
	}

	srv := &http.Server{Addr: *addr, Handler: auth.CORS(splitList(*corsOrigins), svc.Handler()), ReadHeaderTimeout: 10 * time.Second}
	slog.InfoContext(ctx, "flyerbase-auth listening", "addr", *addr, "issuer", *issuer, "project", *project, "env", *env)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
