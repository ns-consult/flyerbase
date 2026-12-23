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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/share"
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
	candWeight := flag.Int("candidate-weight", -1, "percent of subjects the candidate enforces for, without a rollout (0 = shadow only; -1 = wait for a release pointer)")
	bucket := flag.String("rollouts-bucket", "", "KV bucket of release pointers (FB_{PROJECT}_{ENV}_ROLLOUTS); empty disables")
	name := flag.String("ruleset-name", "default", "this ruleset's rollout target name")
	pgURL := flag.String("pg", "", "Postgres URL of the projection, so rules can read related documents (resource.event.owner); empty: they fail closed")
	entities := flag.String("entities", "", "entity type=collection pairs the projection serves, e.g. Event=events,Approval=approvals")
	sharesFile := flag.String("shares", "", "JSON file of the collections this environment shares with other project environments (ADR-0019): adds the SharedPrincipal type and one permit per share to the ruleset, reloaded with it")
	flag.Parse()

	rs, err := rules.LoadDir(*dir, sharesOption(*sharesFile))
	if err != nil {
		return fmt.Errorf("load ruleset: %w", err)
	}
	eng := rules.New(rs)
	slog.Info("ruleset loaded", "revision", rs.Revision, "dir", *dir)

	var js jetstream.JetStream
	if *natsURL != "" {
		nc, err := nats.Connect(*natsURL, nats.MaxReconnects(-1))
		if err != nil {
			return fmt.Errorf("nats: %w", err)
		}
		js, err = jetstream.New(nc)
		if err != nil {
			nc.Close()
			return fmt.Errorf("jetstream: %w", err)
		}
		defer func() { _ = nc.Drain() }()
		eng.Sink = rules.LogSink{Pub: asyncPublisher{js}, Subject: *subj, Source: *source}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if *pgURL != "" {
		cols := map[string]string{}
		for _, kv := range strings.Split(*entities, ",") {
			if typ, coll, ok := strings.Cut(strings.TrimSpace(kv), "="); ok {
				cols[typ] = coll
			}
		}
		pool, err := pgxpool.New(ctx, *pgURL)
		if err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
		defer pool.Close()
		eng.Loader = projection.RulesLoader{Store: &projection.Store{Pool: pool}, Collections: cols}
		slog.Info("reading related documents from the projection", "entities", *entities)
	}
	shutdown, err := telemetry.Setup(ctx, "flyerbase-rules")
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	defer func() { _ = shutdown(context.Background()) }()
	lib := &library{sets: map[string]*rules.RuleSet{rs.Revision: rs}}
	w := &watcher{eng: eng, lib: lib, dir: *dir, candDir: *candDir, shares: *sharesFile, live: rs.Revision}
	w.reload()
	if *candWeight >= 0 && w.cand != nil && w.cand.Revision != rs.Revision {
		eng.Stage("flag", w.cand, rollout.Traffic{Stable: rs.Revision, Weight: *candWeight, Mirror: true})
		slog.Info("candidate ruleset staged", "revision", w.cand.Revision, "weight", *candWeight)
	}
	if *bucket != "" {
		if js == nil {
			return errors.New("-rollouts-bucket needs -nats")
		}
		kv, err := js.KeyValue(ctx, *bucket)
		if err != nil {
			return fmt.Errorf("rollouts bucket: %w", err)
		}
		w.pointer = func() {
			p, err := rollout.ReadPointer(ctx, kv, rollout.KindRuleSet, *name)
			if err != nil || p == nil {
				return
			}
			if err := w.router().Route(ctx, p.Spec(), p.Traffic()); err != nil {
				slog.Warn("apply release pointer", "err", err)
			}
		}
		go func() {
			if err := rollout.WatchPointers(ctx, kv, rollout.KindRuleSet, rollout.RouterFunc(
				func(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
					if spec.Target != *name {
						return nil
					}
					slog.Info("release pointer", "rollout", spec.ID, "candidate", spec.Candidate, "weight", t.Weight, "mirror", t.Mirror)
					return w.router().Route(ctx, spec, t)
				})); err != nil {
				slog.Error("release pointer watch", "err", err)
			}
		}()
	}
	go w.run(ctx, *poll)

	srv := &http.Server{Addr: *addr, Handler: telemetry.WithMetrics(rules.Handler(eng)), ReadHeaderTimeout: 5 * time.Second}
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

// library holds every ruleset this process has loaded, by revision, so a
// release pointer can name any of them.
type library struct {
	mu   sync.Mutex
	sets map[string]*rules.RuleSet
}

func (l *library) add(rs *rules.RuleSet) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets[rs.Revision] = rs
}

func (l *library) lookup(_ context.Context, rev string) (*rules.RuleSet, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rs, ok := l.sets[rev]; ok {
		return rs, nil
	}
	return nil, fmt.Errorf("ruleset %s is not loaded here; mount it as -rules or -candidate-rules", rev)
}

// watcher reloads the ruleset directories when their files change, and on
// SIGHUP. A ruleset that fails validation is reported and the live one keeps
// serving. A changed live directory is released at once only when no
// release pointer is in use; otherwise the rollout decides.
type watcher struct {
	eng     *rules.Engine
	lib     *library
	dir     string
	candDir string
	shares  string // -shares file, read again on every reload
	live    string // revision last loaded from dir
	cand    *rules.RuleSet
	pointer func() // re-applies the release pointer, if there is one
}

func (w *watcher) router() rules.Router { return rules.Router{Engine: w.eng, Lookup: w.lib.lookup} }

func (w *watcher) reload() {
	changed := false
	if rs, err := rules.LoadDir(w.dir, sharesOption(w.shares)); err != nil {
		slog.Warn("ruleset rejected, keeping the live one", "err", err)
	} else if rs.Revision != w.live {
		w.lib.add(rs)
		w.live = rs.Revision
		changed = true
		if w.pointer == nil {
			old := w.eng.Use(rs)
			slog.Info("ruleset released", "from", old.Revision, "to", rs.Revision)
		}
	}
	if w.candDir != "" {
		if rs, err := rules.LoadDir(w.candDir, sharesOption(w.shares)); err != nil {
			slog.Warn("candidate ruleset rejected", "err", err)
		} else if w.cand == nil || rs.Revision != w.cand.Revision {
			w.lib.add(rs)
			w.cand = rs
			changed = true
			slog.Info("candidate ruleset loaded", "revision", rs.Revision)
		}
	}
	// A newly loaded ruleset may be the one a pointer was waiting for.
	if changed && w.pointer != nil {
		w.pointer()
	}
}

func (w *watcher) run(ctx context.Context, every time.Duration) {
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
		w.reload()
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

// sharesOption reads the shares file for a ruleset load. A file that fails
// to parse fails the load, so the live ruleset keeps serving with the
// shares it was loaded with. A missing file shares nothing, as in the Data
// API, so deleting it revokes every share.
func sharesOption(path string) rules.LoadOption {
	if path == "" {
		return func(*rules.LoadOptions) {}
	}
	return func(o *rules.LoadOptions) {
		set, err := share.Load(path)
		if errors.Is(err, os.ErrNotExist) {
			set, err = &share.Set{}, nil
		}
		if err != nil {
			o.Err = fmt.Errorf("shares: %w", err)
			return
		}
		rules.WithShares(set)(o)
	}
}
