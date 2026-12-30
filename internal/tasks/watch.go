package tasks

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	meter        = otel.Meter("github.com/ns-consult/flyerbase/tasks")
	waitingGauge = must(meter.Int64ObservableGauge("flyerbase.tasks.waiting", metric.WithDescription("Tasks that are due and that no function has been given")))
	waitingAge   = must(meter.Float64ObservableGauge("flyerbase.tasks.waiting.age", metric.WithUnit("s"), metric.WithDescription("How long the oldest of them has been in its queue")))
	inProgress   = must(meter.Int64ObservableGauge("flyerbase.tasks.in_progress", metric.WithDescription("Tasks that a function was given and hasn't finished")))
)

func must[T any](v T, _ error) T { return v }

// Watch keeps the gauges of the environment's queues until ctx is done. every is how often
// it looks, 30 seconds if 0.
func (e Env) Watch(ctx context.Context, every time.Duration) {
	if every == 0 {
		every = 30 * time.Second
	}
	var mu sync.Mutex
	var queues []Queue
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mu.Lock()
		defer mu.Unlock()
		for _, q := range queues {
			attrs := metric.WithAttributes(attribute.String("queue", q.Name))
			age := 0.0
			if !q.Oldest.IsZero() {
				age = max(time.Since(q.Oldest).Seconds(), 0)
			}
			o.ObserveInt64(waitingGauge, int64(q.Waiting), attrs)
			o.ObserveInt64(inProgress, int64(q.InProgress), attrs)
			o.ObserveFloat64(waitingAge, age, attrs)
		}
		return nil
	}, waitingGauge, waitingAge, inProgress)
	if err != nil {
		slog.ErrorContext(ctx, "task queues: metrics", "err", err)
		return
	}
	defer func() { _ = reg.Unregister() }()
	for {
		l, err := e.Look(ctx)
		if err == nil {
			var now []Queue
			if now, err = l.due(ctx); err == nil {
				mu.Lock()
				queues = now
				mu.Unlock()
			}
		}
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "task queues: look", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
