package agent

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
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// Main is an agent program's main: flyerbase-agent calls it with no custom
// tools; a program that brings its own tools (the agent's code, in the
// agent's pod) passes them. It serves the CloudEvents the trigger
// dispatcher delivers and runs a session for each.
//
//	PROGRAM -agent /etc/flyerbase/agent/agent.yaml ...
//	PROGRAM revision agent.yaml   prints the agent's revision
func Main(custom Custom) {
	if len(os.Args) == 3 && os.Args[1] == "revision" {
		a, err := v1alpha1.LoadAgent(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(a.Revision())
		return
	}
	if err := run(custom); err != nil {
		slog.Error("agent", "err", err)
		os.Exit(1)
	}
}

func run(custom Custom) error {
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
	tools, err := BuildTools(a, custom)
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
	rt := &Runtime{
		Agent: a, Tools: tools, JS: js, Project: *project, Env: *env, Shadow: *shadow,
		Source:  fmt.Sprintf("//flyerbase/projects/%s/envs/%s/agents/%s", *project, *env, a.Metadata.Name),
		DataURL: *dataURL, StorageURL: *storageURL,
		Model:  Gateway{URL: *gatewayURL},
		Tokens: &AuthTokens{URL: *authURL, ServiceAccountTokenFile: *saToken},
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
