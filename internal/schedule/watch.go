package schedule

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
	meter        = otel.Meter("github.com/ns-consult/flyerbase/schedule")
	overdue, _   = meter.Float64ObservableGauge("flyerbase.schedule.overdue", metric.WithUnit("s"), metric.WithDescription("How long ago the schedule should have fired and didn't, and 0 if it is on time"))
	lastFired, _ = meter.Float64ObservableGauge("flyerbase.schedule.last_fired.timestamp", metric.WithUnit("s"), metric.WithDescription("When the schedule last fired, as a Unix time"))
)

// Watch keeps the gauges of the environment's schedules until ctx is done. every is how
// often it looks, a minute if 0. A schedule is known to be due only once it has fired: NATS
// says then when it is next.
func (e Env) Watch(ctx context.Context, every time.Duration) {
	if every == 0 {
		every = time.Minute
	}
	var mu sync.Mutex
	known := map[string]Status{}
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mu.Lock()
		defer mu.Unlock()
		for name, st := range known {
			attrs := metric.WithAttributes(attribute.String("schedule", name))
			late := 0.0
			if !st.Next.IsZero() {
				late = max(time.Since(st.Next).Seconds(), 0)
			}
			o.ObserveFloat64(overdue, late, attrs)
			if !st.LastFired.IsZero() {
				o.ObserveFloat64(lastFired, float64(st.LastFired.UnixMilli())/1000, attrs)
			}
		}
		return nil
	}, overdue, lastFired)
	if err != nil {
		slog.ErrorContext(ctx, "schedules: metrics", "err", err)
		return
	}
	defer func() { _ = reg.Unregister() }()
	for {
		// If NATS can't be asked, what is known stays: what comes due then is late.
		all, err := e.List(ctx)
		if err == nil {
			mu.Lock()
			known = update(known, all)
			mu.Unlock()
		} else if ctx.Err() == nil {
			slog.WarnContext(ctx, "schedules: look", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// update is all, with what was known of a schedule whose last event the stream no
// longer has: it keeps them for Retention, and a schedule may fire once a month.
func update(known map[string]Status, all []Status) map[string]Status {
	out := make(map[string]Status, len(all))
	for _, st := range all {
		if was, ok := known[st.Name]; ok && st.LastFired.IsZero() && was.Spec == st.Spec {
			st.LastFired, st.Next = was.LastFired, was.Next
		}
		out[st.Name] = st
	}
	return out
}
