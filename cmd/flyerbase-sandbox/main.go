// Command flyerbase-sandbox runs code that agents write, away from the
// agents (ADR-0012). It is an MCP server with one tool, run_code, served
// at /mcp. Agents reach it only through flyerbase-tools, which checks
// their token and asks the rules engine before forwarding a call, so the
// broker holds no credentials and trusts the network to keep others out.
//
// In a cluster, -warm-pool names an Agent Sandbox SandboxWarmPool in
// -namespace: every run claims a fresh pod from it and deletes the claim
// afterwards. -executor instead sends every program to one executor URL,
// which is not isolated: use it for local development only.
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
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ns-consult/flyerbase/internal/sandbox"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/version"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		slog.Error("flyerbase-sandbox", "err", err)
		os.Exit(1)
	}
}

type config struct {
	addr, executor               string
	warmPool, namespace, kubecfg string
	readyTimeout                 time.Duration
	limits                       sandbox.Limits
}

func parse(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("flyerbase-sandbox", flag.ContinueOnError)
	fs.StringVar(&c.addr, "addr", ":8080", "listen address")
	fs.StringVar(&c.warmPool, "warm-pool", "", "SandboxWarmPool to claim a fresh sandbox from for every run")
	fs.StringVar(&c.namespace, "namespace", "", "namespace of the warm pool and its claims (default: this pod's)")
	fs.StringVar(&c.kubecfg, "kubeconfig", "", "kubeconfig file (default: in-cluster config)")
	fs.DurationVar(&c.readyTimeout, "ready-timeout", time.Minute, "how long to wait for a claimed sandbox")
	fs.StringVar(&c.executor, "executor", "", "run every program on this executor URL instead; it is NOT isolated (local development only)")
	fs.DurationVar(&c.limits.MaxTimeout, "max-timeout", sandbox.Defaults.MaxTimeout, "longest run a call may ask for")
	fs.DurationVar(&c.limits.DefaultTimeout, "default-timeout", sandbox.Defaults.DefaultTimeout, "run time when a call names none")
	fs.IntVar(&c.limits.MaxOutput, "max-output", sandbox.Defaults.MaxOutput, "cap on stdout and stderr, each, in bytes")
	fs.IntVar(&c.limits.MaxCode, "max-code", sandbox.Defaults.MaxCode, "largest program, in bytes")
	fs.IntVar(&c.limits.MaxConcurrent, "max-concurrent", sandbox.Defaults.MaxConcurrent, "runs in flight at once; more wait")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch {
	case c.warmPool != "" && c.executor != "":
		return c, errors.New("set -warm-pool or -executor, not both")
	case c.warmPool != "":
		return c, nil
	case c.executor == "":
		return c, errors.New("set -warm-pool (or -executor for local development): there is no backend to run programs on")
	}
	if u, err := url.Parse(c.executor); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return c, fmt.Errorf("-executor %q is not an http(s) URL", c.executor)
	}
	return c, nil
}

func run(args []string) error {
	c, err := parse(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-sandbox")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	backend, err := c.backend()
	if err != nil {
		return err
	}
	s := &sandbox.Server{Backend: backend, Limits: c.limits, Version: version.Version}
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	srv := &http.Server{Addr: c.addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", c.addr)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

func (c config) backend() (sandbox.Backend, error) {
	if c.executor != "" {
		slog.Warn("programs run on an executor that is not isolated; use this for local development only", "executor", c.executor)
		return sandbox.Executor{URL: c.executor}, nil
	}
	var cfg *rest.Config
	var err error
	if c.kubecfg != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", c.kubecfg)
	} else {
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	ns := c.namespace
	if ns == "" {
		b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return nil, errors.New("set -namespace: not running in a pod")
		}
		ns = strings.TrimSpace(string(b))
	}
	slog.Info("claiming sandboxes", "namespace", ns, "warmPool", c.warmPool)
	return &sandbox.Claims{Client: dyn, Namespace: ns, WarmPool: c.warmPool, ReadyTimeout: c.readyTimeout}, nil
}
