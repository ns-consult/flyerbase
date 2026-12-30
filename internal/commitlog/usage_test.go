package commitlog

import (
	"context"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
)

// metrics reads the package's gauges. Its meter takes one provider only.
var metrics = sync.OnceValue(func() *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	return reader
})

func TestUsageReportsStreamAndStorage(t *testing.T) {
	reader := metrics()
	l := newLog(t)
	ctx := context.Background()
	if _, err := l.Append(ctx, "posts/p1", 0, ev(t, event.DocumentCreated)); err != nil {
		t.Fatal(err)
	}
	for name, from := range map[string]uint64{"projection-g1": 1, "projection-g2": 2, "archiver": 1} {
		if _, err := l.JS.CreateConsumer(ctx, scope.Stream(), jetstream.ConsumerConfig{Durable: name, AckPolicy: jetstream.AckAllPolicy,
			DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Append(ctx, "posts/p2", 0, ev(t, event.DocumentCreated)); err != nil {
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
	if got["flyerbase.commitlog.stream.messages"] != 2 || got["flyerbase.commitlog.last_sequence"] != 2 || got["flyerbase.projection.pending"] != 1 || got["flyerbase.commitlog.stream.size"] <= 0 {
		t.Errorf("stream gauges: %v", got)
	}
	if got["flyerbase.jetstream.storage.used"] < got["flyerbase.commitlog.stream.size"] || got["flyerbase.jetstream.storage.limit"] != 10<<30 {
		t.Errorf("storage gauges: %v", got)
	}
}

// gauges are the values of an int64 gauge by stream.
func gauges(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == name {
				for _, p := range g.DataPoints {
					if s, _ := p.Attributes.Value("stream"); s.AsString() != scope.Stream() { // the other test's
						out[s.AsString()] = p.Value
					}
				}
			}
		}
	}
	return out
}

func TestUsageTellsWhichStreamsLackCopiesOrALeader(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a cluster")
	}
	reader := metrics()
	c := faults.NewCluster(t, 3)
	_, js := c.Connect(t)
	ctx := t.Context()
	for name, replicas := range map[string]int{"FB_A_DEV_DB_MAIN": 3, "FB_A_DEV_AUTH": 1, "FB_B_DEV_AUTH": 1} {
		if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: []string{name + ".>"}, Replicas: replicas}); err != nil {
			t.Fatal(err)
		}
	}
	c.WaitHealthy(js, "FB_A_DEV_DB_MAIN", 20*time.Second)
	u := &Usage{JS: js, Streams: []string{"FB_A_DEV_DB_MAIN", "FB_A_DEV_DB_LATER"}, Env: "FB_A_DEV"}
	want := func(when string, leader, current map[string]int64) {
		t.Helper()
		var l, n map[string]int64
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			u.Report(ctx)
			l, n = gauges(t, reader, "flyerbase.stream.leader"), gauges(t, reader, "flyerbase.stream.replicas.current")
			if maps.Equal(l, leader) && maps.Equal(n, current) {
				return
			}
		}
		t.Fatalf("%s: leaders %v, want %v; copies %v, want %v", when, l, leader, n, current)
	}
	want("all is well", map[string]int64{"FB_A_DEV_DB_MAIN": 1, "FB_A_DEV_AUTH": 1}, map[string]int64{"FB_A_DEV_DB_MAIN": 3, "FB_A_DEV_AUTH": 1})
	if got := gauges(t, reader, "flyerbase.stream.replicas"); got["FB_A_DEV_DB_MAIN"] != 3 || got["FB_A_DEV_AUTH"] != 1 {
		t.Errorf("copies to have: %v", got)
	}

	one := c.StreamLeader(ctx, js, "FB_A_DEV_AUTH")
	c.Kill(one)
	want("a server is down", map[string]int64{"FB_A_DEV_DB_MAIN": 1, "FB_A_DEV_AUTH": 0}, map[string]int64{"FB_A_DEV_DB_MAIN": 2, "FB_A_DEV_AUTH": 0})
	c.Kill((one + 1) % 3)
	want("two are down", map[string]int64{"FB_A_DEV_DB_MAIN": 0, "FB_A_DEV_AUTH": 0}, map[string]int64{"FB_A_DEV_DB_MAIN": 0, "FB_A_DEV_AUTH": 0})
	c.Restart(one)
	c.Restart((one + 1) % 3)
	want("both are back", map[string]int64{"FB_A_DEV_DB_MAIN": 1, "FB_A_DEV_AUTH": 1}, map[string]int64{"FB_A_DEV_DB_MAIN": 3, "FB_A_DEV_AUTH": 1})
}
