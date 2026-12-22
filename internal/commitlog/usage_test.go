package commitlog

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/event"
)

func TestUsageReportsStreamAndStorage(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	l := newLog(t)
	ctx := context.Background()
	if _, err := l.Append(ctx, "posts/p1", 0, ev(t, event.DocumentCreated)); err != nil {
		t.Fatal(err)
	}
	(&Usage{JS: l.JS, Streams: []string{scope.Stream()}, Limit: 10 << 30}).Report(ctx)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && len(g.DataPoints) > 0 {
				got[m.Name] = g.DataPoints[0].Value
			}
		}
	}
	if got["flyerbase.commitlog.stream.messages"] != 1 || got["flyerbase.commitlog.stream.size"] <= 0 {
		t.Errorf("stream gauges: %v", got)
	}
	if got["flyerbase.jetstream.storage.used"] < got["flyerbase.commitlog.stream.size"] || got["flyerbase.jetstream.storage.limit"] != 10<<30 {
		t.Errorf("storage gauges: %v", got)
	}
}
