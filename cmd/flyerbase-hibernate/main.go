// Command flyerbase-hibernate stops an env's projection database after it
// has been idle and starts it again on demand (internal/hibernate, #184).
//
// It runs one replica per env, beside a CloudNativePG Cluster it may get and
// patch. The data and realtime services, run with -hibernate, stamp
// activity; this command hibernates the Cluster after -idle without any and
// wakes it on the next.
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
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ns-consult/flyerbase/internal/hibernate"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	telemetry.Logs("flyerbase-hibernate")
	if err := run(); err != nil {
		slog.Error("flyerbase-hibernate", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "health and metrics address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	replicas := flag.Int("replicas", 1, "replicas of the hibernation bucket")
	namespace := flag.String("namespace", "", "namespace of the CloudNativePG Cluster (default: this pod's)")
	cluster := flag.String("cluster", "", "name of the CloudNativePG Cluster")
	idle := flag.Duration("idle", 30*time.Minute, "hibernate after this long without activity")
	interval := flag.Duration("interval", 15*time.Second, "time between checks")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig file (default: in-cluster)")
	flag.Parse()

	if *cluster == "" {
		return errors.New("-cluster is required")
	}
	if *namespace == "" {
		raw, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return errors.New("-namespace is required outside a pod")
		}
		*namespace = string(raw)
	}
	if *idle < time.Minute {
		return fmt.Errorf("-idle %s is too short: waking takes about as long", *idle)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-hibernate")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	var cfg *rest.Config
	if *kubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return fmt.Errorf("kubernetes config: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	nc, err := natsconn.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	kv, err := hibernate.Ensure(ctx, js, *project, *env, *replicas)
	if err != nil {
		return fmt.Errorf("hibernate bucket: %w", err)
	}
	c := &hibernate.Controller{KV: kv, Idle: *idle, Interval: *interval,
		Cluster: hibernate.CNPGCluster{Client: dyn, Namespace: *namespace, Name: *cluster}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.ErrorContext(ctx, "http", "err", err)
			stop()
		}
	}()
	slog.InfoContext(ctx, "watching", "cluster", *namespace+"/"+*cluster, "idle", *idle, "bucket", kv.Bucket())
	err = c.Run(ctx)
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
