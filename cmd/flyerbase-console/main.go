// Command flyerbase-console serves the Flyerbase console (internal/console):
// a read-only web page for people that shows an env's swarms of agents and
// the health of its services. See docs/console.md.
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
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/console"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-console", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address for the page, /healthz and /metrics")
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
	flag.Parse()

	if *namespace == "" {
		if raw, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
			*namespace = string(raw)
		} else {
			*namespace = "fb-" + *project + "-" + *env
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-console")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	s := &console.Server{Project: *project, Env: *env, Database: *database, Shards: *shards, Namespace: *namespace, History: *history}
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
	nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	if s.JS, err = jetstream.New(nc); err != nil {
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

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	mux.Handle("/", s.Handler())
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("serving", "addr", *addr, "namespace", *namespace, "swarms", len(s.Swarms), "runs", *runs)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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
