// Command flyerbase-console serves the Flyerbase console (internal/console):
// a read-only web page for people that shows an env's swarms of agents and
// the health of its services. See docs/console.md.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/console"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// grace is how long requests in flight have to finish at shutdown.
const grace = 10 * time.Second

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-console", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address for the page and /healthz")
	metricsAddr := flag.String("metrics-addr", ":9090", "listen address for /metrics, apart from the page so a public host never serves it")
	authURL := flag.String("auth", "", "the Auth API's URL; signing in then also gives the owner's browser a short-lived Flyerbase token, for the desk's pages (with -public-url)")
	deskURL := flag.String("desk", "", "flyerbase-desk's URL; the console then serves its pages, join.txt and MCP endpoint under /desk/")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	database := flag.String("database", "default", "database the swarm boards are in")
	shards := flag.Int("shards", 1, "commit log shards of the database")
	namespace := flag.String("namespace", "", "namespace of the env's services and Functions (default: this pod's)")
	swarms := flag.String("swarms", "", "directory of Swarm manifests (*.yaml), the same files the model gateway loads")
	runs := flag.Bool("runs", false, "run the SwarmRun controller and let people launch and stop runs (ADR-0015)")
	replicas := flag.Int("replicas", 1, "replicas of the swarm runs bucket")
	history := flag.Int("history", 2000, "latest agent events a swarm page reads for its session list")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig file (default: in-cluster; \"-\" for no Kubernetes)")
	publicURL := flag.String("public-url", "", "where people reach the console on the internet, such as https://console.flyer-base.com; turns on sign-in, owner-only changes and the visitors' view")
	oidcIssuer := flag.String("oidc-issuer", "", "OpenID Connect issuer for sign-in (with -public-url)")
	oidcClient := flag.String("oidc-client", "flyerbase-console", "public client id at the issuer (with -public-url)")
	ownersFile := flag.String("owners-file", "", "file of owner emails, one per line (with -public-url; mount it from a Secret)")
	sessionKeyFile := flag.String("session-key-file", "", "file with at least 32 random bytes that sign session cookies (with -public-url)")
	visitsURL := flag.String("visits", "", "GoatCounter's URL inside the cluster; the console then takes the counted website's page views at /count and shows its owners the numbers (with -visits-site and -visits-token-file)")
	visitsSite := flag.String("visits-site", "", "host of the website whose visitors are counted, such as flyer-base.com")
	visitsTokenFile := flag.String("visits-token-file", "", "file with a GoatCounter API token that may read statistics")
	visitsCities := flag.String("visits-cities", "", "directory for DB-IP's free city database, some 130 MB, which the console then downloads each month to show the visitors' rough cities (with -visits)")
	flag.Parse()

	if *namespace == "" {
		if raw, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
			*namespace = string(raw)
		} else {
			*namespace = "fb-" + *project + "-" + *env
		}
	}
	told, stop := drain.Signals()
	defer stop()
	// What the requests need goes on until the last of them is answered.
	ctx, cancel := drain.Context(told, drain.Linger+grace)
	defer cancel()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-console")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	s := &console.Server{Project: *project, Env: *env, Database: *database, Shards: *shards, Namespace: *namespace, History: *history}
	if *deskURL != "" {
		if s.Desk, err = url.Parse(*deskURL); err != nil || s.Desk.Host == "" {
			return fmt.Errorf("-desk %q is not a URL", *deskURL)
		}
	}
	if *visitsURL != "" {
		u, err := url.Parse(*visitsURL)
		if err != nil || u.Host == "" || *visitsSite == "" {
			return fmt.Errorf("-visits %q needs a URL and -visits-site", *visitsURL)
		}
		token, err := os.ReadFile(*visitsTokenFile)
		if err != nil {
			return fmt.Errorf("-visits-token-file: %w", err)
		}
		s.Visits = &console.Visits{URL: u, Site: *visitsSite, Token: string(bytes.TrimSpace(token))}
		if *visitsCities != "" {
			s.Visits.Cities = &console.Cities{Dir: *visitsCities}
			go s.Visits.Cities.Run(ctx)
		}
	}
	if *publicURL != "" {
		owners, err := siteauth.ReadOwners(*ownersFile)
		if err != nil {
			return fmt.Errorf("-owners-file: %w", err)
		}
		key, err := os.ReadFile(*sessionKeyFile)
		if err != nil {
			return fmt.Errorf("-session-key-file: %w", err)
		}
		if s.Site, err = siteauth.New(siteauth.Config{Issuer: *oidcIssuer, ClientID: *oidcClient, PublicURL: *publicURL, AuthURL: *authURL, Owners: owners, Key: bytes.TrimSpace(key)}); err != nil {
			return err
		}
		slog.Info("sign-in on", "url", *publicURL, "issuer", *oidcIssuer, "owners", len(owners))
	}
	if *swarms != "" {
		files, _ := filepath.Glob(filepath.Join(*swarms, "*.yaml"))
		for _, f := range files {
			sw, err := v1alpha1.LoadSwarm(f)
			if err != nil {
				return err
			}
			s.Swarms = append(s.Swarms, sw)
		}
	}
	if *kubeconfig != "-" {
		var cfg *rest.Config
		if *kubeconfig != "" {
			cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
		} else {
			cfg, err = rest.InClusterConfig()
		}
		if err != nil {
			return fmt.Errorf("kubernetes config: %w", err)
		}
		if s.Kube, err = dynamic.NewForConfig(cfg); err != nil {
			return err
		}
	}
	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	if s.JS, err = natsconn.JetStream(nc); err != nil {
		return err
	}
	// The model gateway creates the budget bucket; the console only reads
	// it, and finds it whenever it appears.
	s.Budget = &lazyBudget{js: s.JS, bucket: fmt.Sprintf("FB_%s_%s_BUDGETS", *project, *env)}
	if *runs {
		if s.Kube == nil {
			return errors.New("-runs needs Kubernetes")
		}
		kv, err := s.JS.CreateOrUpdateKeyValue(ctx, modelgw.RunsBucket(*project, *env, *replicas))
		if err != nil {
			return fmt.Errorf("runs bucket: %w", err)
		}
		log, err := commitlog.NewSharded(s.JS, subject.Scope{Project: *project, Env: *env, Database: *database}, *shards, 5*time.Second, 3)
		if err != nil {
			return err
		}
		s.Launch, s.BoardLog = true, log
		ctrl := &console.Runs{Server: s, Log: log, Store: modelgw.KVRuns{KV: kv}}
		go func() { _ = ctrl.Loop(ctx) }()
	}

	metrics := http.NewServeMux()
	metrics.Handle("GET /metrics", telemetry.MetricsHandler())
	stopping := make(chan struct{})
	s.Stopping = stopping
	msrv := &http.Server{Addr: *metricsAddr, Handler: metrics, ReadHeaderTimeout: 5 * time.Second}
	srv := &http.Server{Addr: *addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := msrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("metrics", "err", err)
		}
	}()
	srv.RegisterOnShutdown(func() { close(stopping) })
	slog.Info("serving", "addr", *addr, "namespace", *namespace, "swarms", len(s.Swarms), "runs", *runs)
	defer cancel() // first of the defers, so that nothing holds up the others
	return drain.Serve(told, srv, grace)
}

// lazyBudget reads the model gateway's budget bucket once it exists.
type lazyBudget struct {
	js     jetstream.JetStream
	bucket string
	mu     sync.Mutex
	kv     jetstream.KeyValue
}

func (b *lazyBudget) store(ctx context.Context) (modelgw.BudgetStore, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.kv == nil {
		kv, err := b.js.KeyValue(ctx, b.bucket)
		if err != nil {
			return nil, err
		}
		b.kv = kv
	}
	return modelgw.KVBudget{KV: b.kv}, nil
}

func (b *lazyBudget) Used(ctx context.Context, key string) (int, error) {
	st, err := b.store(ctx)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return st.Used(ctx, key)
}

func (b *lazyBudget) Add(context.Context, string, int) (int, error) {
	return 0, errors.New("the console does not spend budget")
}
