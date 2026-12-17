// Command flyerbase-agent runs one agent revision: it serves the
// CloudEvents the trigger dispatcher delivers and runs a session for each.
// See docs/agents.md.
//
//	flyerbase-agent -agent /etc/flyerbase/agent/agent.yaml ...
//	flyerbase-agent revision agent.yaml   prints the agent's revision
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
	"strings"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "revision" {
		a, err := v1alpha1.LoadAgent(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(a.Revision())
		return
	}
	if err := run(); err != nil {
		slog.Error("flyerbase-agent", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "listen address")
	file := flag.String("agent", "/etc/flyerbase/agent/agent.yaml", "Agent manifest")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	dataURL := flag.String("data", "http://flyerbase-data", "Data API base URL")
	storageURL := flag.String("storage", "http://flyerbase-storage", "Storage API base URL")
	gatewayURL := flag.String("gateway", "http://flyerbase-modelgw", "model gateway base URL")
	authURL := flag.String("auth", "http://flyerbase-auth", "Auth API base URL")
	saToken := flag.String("sa-token", "/var/run/secrets/flyerbase/token", "projected service account token (audience: the Auth API)")
	shadow := flag.Bool("shadow", false, "run as a shadow revision: no writes, steps recorded as agent.v1.shadowStep")
	replicas := flag.Int("replicas", 1, "agents stream replicas")
	flag.Parse()

	a, err := v1alpha1.LoadAgent(*file)
	if err != nil {
		return err
	}
	tools, err := agent.BuildTools(a, nil)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-agent-"+a.Metadata.Name)
	if err != nil {
		return err
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	rt := &agent.Runtime{
		Agent: a, Tools: tools, JS: js, Project: *project, Env: *env, Shadow: *shadow,
		Source:  fmt.Sprintf("//flyerbase/projects/%s/envs/%s/agents/%s", *project, *env, a.Metadata.Name),
		DataURL: *dataURL, StorageURL: *storageURL,
		Model:  agent.Gateway{URL: *gatewayURL},
		Tokens: &agent.AuthTokens{URL: *authURL, ServiceAccountTokenFile: *saToken},
	}
	if err := rt.Ensure(ctx, *replicas); err != nil {
		return err
	}
	srv := &http.Server{Addr: *addr, Handler: rt.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("agent listening", "agent", a.Metadata.Name, "revision", a.Revision(), "tools", len(tools),
		"triggers", strings.Join(triggerTypes(a), ","))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func triggerTypes(a *v1alpha1.Agent) []string {
	var out []string
	for _, t := range a.Spec.Triggers {
		out = append(out, t.Type)
	}
	return out
}
