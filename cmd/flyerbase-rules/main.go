// Command flyerbase-rules is the rules engine service: the one place in
// Flyerbase that makes access decisions. See docs/rules.md.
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

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "diff" {
		if err := diff(os.Args[2:]); err != nil {
			slog.Error("flyerbase-rules diff", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		slog.Error("flyerbase-rules", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8181", "listen address")
	dir := flag.String("rules", "/etc/flyerbase/rules", "ruleset directory (one .cedarschema plus .cedar files)")
	poll := flag.Duration("poll", 5*time.Second, "how often to check the ruleset for changes; 0 disables")
	natsURL := flag.String("nats", "", "NATS URL for the decision log; empty disables it")
	subj := flag.String("decision-subject", "fb.system.dev.decisions", "decision log subject")
	source := flag.String("source", "//flyerbase/rules", "CloudEvents source for decision events")
	candDir := flag.String("candidate-rules", "", "candidate ruleset directory to shadow or canary; empty disables")
	candWeight := flag.Int("candidate-weight", 0, "percent of subjects the candidate enforces for (0 = shadow only)")
	flag.Parse()

	rs, err := rules.LoadDir(*dir)
	if err != nil {
		return fmt.Errorf("load ruleset: %w", err)
	}
	eng := rules.New(rs)
	slog.Info("ruleset loaded", "revision", rs.Revision, "dir", *dir)

	if *natsURL != "" {
		nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		js, err := jetstream.New(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("jetstream: %w", err)
		}
		defer func() { _ = nc.Drain() }()
		eng.Sink = rules.LogSink{Pub: asyncPublisher{js}, Subject: *subj, Source: *source}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-rules")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	go watch(ctx, eng, *dir, *poll)
	if *candDir != "" {
		cand, err := rules.LoadDir(*candDir)
		if err != nil {
			return fmt.Errorf("load candidate ruleset: %w", err)
		}
		if cand.Revision != rs.Revision {
			eng.Stage("flag", cand, rollout.Traffic{Stable: rs.Revision, Weight: *candWeight, Mirror: true})
			slog.Info("candidate ruleset staged", "revision", cand.Revision, "weight", *candWeight)
		}
	}

	srv := &http.Server{Addr: *addr, Handler: rules.Handler(eng), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	slog.Info("listening", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// watch reloads the ruleset when its files change, and on SIGHUP. A ruleset
// that fails validation is reported and the live one keeps serving.
func watch(ctx context.Context, eng *rules.Engine, dir string, every time.Duration) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	var tick <-chan time.Time
	if every > 0 {
		t := time.NewTicker(every)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
		case <-tick:
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			slog.Warn("ruleset rejected, keeping the live one", "err", err)
			continue
		}
		if rs.Revision != eng.RuleSet().Revision {
			old := eng.Use(rs)
			slog.Info("ruleset released", "from", old.Revision, "to", rs.Revision)
		}
	}
}

// asyncPublisher does not wait for the JetStream ack, so the decision log
// never adds latency to a decision.
type asyncPublisher struct{ js jetstream.JetStream }

func (p asyncPublisher) Publish(_ context.Context, subject string, ev *event.Event) error {
	b, err := rules.MarshalEvent(ev)
	if err != nil {
		return err
	}
	_, err = p.js.PublishAsync(subject, b, jetstream.WithMsgID(ev.ID))
	return err
}
