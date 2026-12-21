// Command flyerbase-tools is the egress point for agents' MCP tools: it
// authenticates the caller, asks the rules engine (action callTool on a
// Tool entity), and only then forwards the call to an allowed MCP server.
// With -data it also serves the platform data tools over MCP at /mcp.
// See docs/agents.md, "MCP tools".
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/datamcp"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/toolproxy"
	"github.com/ns-consult/flyerbase/internal/version"
)

func main() {
	if err := run(); err != nil {
		slog.Error("flyerbase-tools", "err", err)
		os.Exit(1)
	}
}

func run() error {
	fs := newFlags()
	if err := fs.parse(os.Args[1:]); err != nil {
		return err
	}
	servers, err := allowlist(*fs.servers)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-tools")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	p := &toolproxy.Proxy{Servers: servers, Rules: &rules.Client{BaseURL: *fs.rulesURL}, TrustPayloadHeader: *fs.trustHeader}
	if *fs.issuer != "" {
		p.Verifier = &authn.Verifier{Issuer: *fs.issuer, Audience: *fs.audience, JWKSURL: *fs.jwksURL}
	}
	mux := http.NewServeMux()
	mux.Handle("/", p.Handler())
	if *fs.dataURL != "" {
		// The platform data tools as an MCP server, for agents that are not
		// built on the Flyerbase runtime. The Data API decides every call.
		mux.Handle("/mcp", (&datamcp.Server{DataURL: *fs.dataURL, Version: version.Version}).Handler())
	}
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	srv := &http.Server{Addr: *fs.addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	slog.Info("listening", "addr", *fs.addr, "servers", len(servers), "data", *fs.dataURL)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	for _, s := range servers {
		s.Close()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

// allowlist reads -servers: comma-separated MCP endpoint URLs.
func allowlist(s string) (map[string]*mcpclient.Server, error) {
	out := map[string]*mcpclient.Server{}
	for _, raw := range strings.Split(s, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, fmt.Errorf("-servers: %q is not an http(s) URL", raw)
		}
		out[raw] = &mcpclient.Server{Endpoint: raw, Client: "flyerbase-tools"}
	}
	return out, nil
}
