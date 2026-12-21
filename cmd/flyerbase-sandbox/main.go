// Command flyerbase-sandbox runs code that agents write, away from the
// agents (ADR-0012). It is an MCP server with one tool, run_code, served
// at /mcp. Agents reach it only through flyerbase-tools, which checks
// their token and asks the rules engine before forwarding a call, so the
// broker holds no credentials and trusts the network to keep others out.
//
// -executor sends every program to one executor URL. That executor is
// not isolated: use it for local development only. In a cluster the
// Agent Sandbox backend claims a fresh pod for every run.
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
	addr     string
	executor string
	limits   sandbox.Limits
}

func parse(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("flyerbase-sandbox", flag.ContinueOnError)
	fs.StringVar(&c.addr, "addr", ":8080", "listen address")
	fs.StringVar(&c.executor, "executor", "", "run every program on this executor URL; it is NOT isolated (local development only)")
	fs.DurationVar(&c.limits.MaxTimeout, "max-timeout", sandbox.Defaults.MaxTimeout, "longest run a call may ask for")
	fs.DurationVar(&c.limits.DefaultTimeout, "default-timeout", sandbox.Defaults.DefaultTimeout, "run time when a call names none")
	fs.IntVar(&c.limits.MaxOutput, "max-output", sandbox.Defaults.MaxOutput, "cap on stdout and stderr, each, in bytes")
	fs.IntVar(&c.limits.MaxCode, "max-code", sandbox.Defaults.MaxCode, "largest program, in bytes")
	fs.IntVar(&c.limits.MaxConcurrent, "max-concurrent", sandbox.Defaults.MaxConcurrent, "runs in flight at once; more wait")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if c.executor == "" {
		return c, errors.New("set -executor: there is no backend to run programs on")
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

	slog.Warn("programs run on an executor that is not isolated; use this for local development only", "executor", c.executor)
	s := &sandbox.Server{Backend: sandbox.Executor{URL: c.executor}, Limits: c.limits, Version: version.Version}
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
