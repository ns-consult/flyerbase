// Command flyerbase-dispatcher delivers log events to functions for one
// project env. Triggers come from a JSON file that is reloaded when it
// changes; the Function controller (#18) writes it. See docs/functions.md.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	flagsets "github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rollout/knative"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/telemetry"
	"github.com/ns-consult/flyerbase/internal/topics"
)

func main() {
	telemetry.Logs("flyerbase-dispatcher")
	if err := run(); err != nil {
		slog.Error("flyerbase-dispatcher", "err", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "health and metrics address")
	natsURL := flag.String("nats", nats.DefaultURL, "NATS URL")
	project := flag.String("project", "demo", "project")
	env := flag.String("env", "dev", "environment")
	config := flag.String("config", "/etc/flyerbase/triggers.json", "trigger config file, reloaded on change")
	poll := flag.Duration("poll", 5*time.Second, "how often to check the config file")
	replicas := flag.Int("replicas", 1, "dead letter stream replicas")
	shards := flag.Int("shards", 1, "commit log shards of each database (ADR-0013); document triggers get one consumer per shard")
	bucket := flag.String("rollouts-bucket", "", "KV bucket of release pointers (FB_{PROJECT}_{ENV}_ROLLOUTS); empty disables canary splits")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	shutdown, err := telemetry.Setup(ctx, "flyerbase-dispatcher")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	nc, err := natsconn.Connect(*natsURL, nats.Name("flyerbase-dispatcher"), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	dlqStream, dlqPrefix := dispatch.DeadLetterNames(*project, *env)
	if _, err := js.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig(dlqStream, dlqPrefix, *replicas)); err != nil {
		return fmt.Errorf("dead letter stream: %w", err)
	}
	schedules := schedule.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := schedules.Ensure(ctx); err != nil {
		return fmt.Errorf("schedules stream: %w", err)
	}
	queues := tasks.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}
	if err := queues.Ensure(ctx); err != nil {
		return fmt.Errorf("tasks stream: %w", err)
	}
	if err := (topics.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}).Ensure(ctx); err != nil {
		return fmt.Errorf("topics stream: %w", err)
	}
	// Config triggers read flag set revisions (docs/config.md).
	if err := (flagsets.Env{JS: js, Project: *project, Env: *env, Replicas: *replicas}).Ensure(ctx); err != nil {
		return fmt.Errorf("config stream: %w", err)
	}
	go queues.Watch(ctx, 0)
	go schedules.Watch(ctx, 0)
	d := &dispatch.Dispatcher{JS: js, DeadLetterStream: dlqStream, DeadLetterPrefix: dlqPrefix, Tasks: queues}
	defer d.Stop()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if nc.Status() != nats.CONNECTED {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.ErrorContext(ctx, "http", "err", err)
		}
	}()
	defer func() { _ = srv.Close() }()

	// Release pointers for functions become keyed splits on their triggers.
	// The last pointer per target is kept and applied again after every
	// trigger reload, since a reload can add triggers for a function that is
	// mid-rollout.
	var pmu sync.Mutex
	pointers := map[string]rollout.Pointer{}
	split := dispatch.Router{D: d, Resolve: dispatch.KnativeResolver(d, knative.TagCurrent, knative.TagCandidate)}
	if *bucket != "" {
		kv, err := js.KeyValue(ctx, *bucket)
		if err != nil {
			return fmt.Errorf("rollouts bucket: %w", err)
		}
		go func() {
			err := rollout.WatchPointers(ctx, kv, rollout.KindFunction, rollout.RouterFunc(
				func(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
					pmu.Lock()
					pointers[spec.Target] = rollout.NewPointer(spec, t)
					pmu.Unlock()
					return split.Route(ctx, spec, t)
				}))
			if err != nil {
				slog.ErrorContext(ctx, "release pointer watch", "err", err)
			}
		}()
	}
	reapply := func() {
		pmu.Lock()
		defer pmu.Unlock()
		for _, p := range pointers {
			if err := split.Route(ctx, p.Spec(), p.Traffic()); err != nil {
				slog.WarnContext(ctx, "apply release pointer", "target", p.Target, "err", err)
			}
		}
	}

	var last []byte
	load := func() {
		raw, err := os.ReadFile(*config)
		if errors.Is(err, fs.ErrNotExist) {
			raw = []byte(`{"triggers": []}`) // no Functions yet
		} else if err != nil {
			slog.ErrorContext(ctx, "read config", "err", err)
			return
		}
		if bytes.Equal(raw, last) {
			return
		}
		ts, err := dispatch.ParseConfig(raw)
		if err != nil {
			slog.ErrorContext(ctx, "parse config", "err", err)
			return
		}
		// Scheduled triggers read their schedule's fired events; every
		// replica applies the same definitions, which is a no-op when
		// nothing changed.
		ts, specs := dispatch.WithSchedules(schedules, ts)
		if ts, err = dispatch.WithQueues(queues, ts); err != nil {
			slog.ErrorContext(ctx, "task queues", "err", err)
			return
		}
		if ts, err = dispatch.WithShards(*project, *env, *shards, ts); err != nil {
			slog.ErrorContext(ctx, "document shards", "err", err)
			return
		}
		if err := schedules.Apply(ctx, specs); err != nil {
			slog.ErrorContext(ctx, "apply schedules", "err", err)
		}
		if err := d.Apply(ctx, ts); err != nil {
			slog.ErrorContext(ctx, "apply triggers", "err", err)
		}
		last = raw
		slog.InfoContext(ctx, "triggers applied", "count", len(ts))
		reapply()
	}
	load()
	tick := time.NewTicker(*poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			load()
		}
	}
}
