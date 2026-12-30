package projection

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/query"
)

// IndexBuilder keeps the indexes of every generation as the index file and the queries
// want them. A Supervisor has one. A service that doesn't materialize runs its own.
type IndexBuilder struct {
	Store *Store
	// Indexes is the index file as it is now, as in Supervisor.
	Indexes func() *query.IndexConfig
	// Poll is how often to look. Default 2 s.
	Poll time.Duration
	// Grace replaces removedIndexGrace.
	Grace  time.Duration
	Logger *slog.Logger
}

// indexMetricsEvery is how often the states of the indexes are read for the metric.
const indexMetricsEvery = 15 * time.Second

// Run builds until ctx is done.
func (b *IndexBuilder) Run(ctx context.Context) {
	log := cmp.Or(b.Logger, slog.Default())
	stop := b.observe(ctx, log)
	defer stop()
	var declared *query.IndexConfig
	var exempt func(query.Index) bool
	done, idle, retry := make(chan error, 1), true, time.Time{}
	defer func() {
		if !idle {
			if err := <-done; err != nil {
				log.DebugContext(ctx, "projection indexes", "err", err)
			}
		}
	}()
	for {
		select {
		case err := <-done:
			idle = true
			if err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "projection indexes", "err", err)
				retry = time.Now().Add(30 * time.Second)
			}
		default:
		}
		// Written down only when the file has changed here, so that a replica that hasn't
		// read the new one yet doesn't take it back.
		if b.Indexes != nil {
			if now := b.Indexes(); now != nil && now != declared {
				if err := b.Store.DeclareIndexes(ctx, now.Indexes); err != nil {
					if ctx.Err() == nil {
						log.WarnContext(ctx, "projection indexes: declare", "err", err)
					}
				} else {
					declared, exempt = now, now.Exempt
				}
			}
		}
		if idle && time.Now().After(retry) {
			idle = false
			go func(exempt func(query.Index) bool) {
				err := b.Store.BuildDeclaredIndexes(ctx, cmp.Or(b.Grace, removedIndexGrace), log)
				if err == nil {
					err = b.Store.BuildSingleIndexes(ctx, exempt, log)
				}
				done <- err
			}(exempt)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(cmp.Or(b.Poll, 2*time.Second)):
		}
	}
}

// observe reports the state of every declared index of the live generation as a metric.
func (b *IndexBuilder) observe(ctx context.Context, log *slog.Logger) func() {
	gauge, err := meter.Int64ObservableGauge("flyerbase.projection.index",
		metric.WithDescription("1 for each declared composite index of the live generation, with its state"))
	if err != nil {
		return func() {}
	}
	var mu sync.Mutex
	var at time.Time
	var states []IndexState
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) > indexMetricsEvery {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			gen, err := b.Store.Live(cctx)
			if err == nil {
				states, err = b.Store.IndexStates(cctx, gen)
			}
			if err != nil {
				return err
			}
			at = time.Now()
		}
		for _, st := range states {
			o.ObserveInt64(gauge, 1, metric.WithAttributes(attribute.String("index", st.Index), attribute.String("state", st.State)))
		}
		return nil
	}, gauge)
	if err != nil {
		log.DebugContext(ctx, "projection indexes: metric", "err", err)
		return func() {}
	}
	return func() { _ = reg.Unregister() }
}
