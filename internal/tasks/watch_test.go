package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestWatchTellsHowLongTasksWait(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	_, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev"}
	ctx := t.Context()
	if err := e.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateConsumer(ctx, e.Stream(), jetstream.ConsumerConfig{Durable: "fn-mail", FilterSubject: e.QueueSubject("mail"), AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"mail", "mail", "nobody"} {
		if _, err := e.Enqueue(ctx, q, Task{Data: map[string]any{}}, origin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Enqueue(ctx, "later", Task{Data: map[string]any{}, Delay: time.Hour}, origin); err != nil {
		t.Fatal(err)
	}
	first, err := cons.Next()
	if err != nil {
		t.Fatal(err)
	}
	go e.Watch(ctx, 50*time.Millisecond)
	time.Sleep(1200 * time.Millisecond) // so that they have waited a second

	see := func() (waiting, busy, age map[string]float64) {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		got := map[string]map[string]float64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				got[m.Name] = map[string]float64{}
				switch g := m.Data.(type) {
				case metricdata.Gauge[int64]:
					for _, p := range g.DataPoints {
						q, _ := p.Attributes.Value("queue")
						got[m.Name][q.AsString()] = float64(p.Value)
					}
				case metricdata.Gauge[float64]:
					for _, p := range g.DataPoints {
						q, _ := p.Attributes.Value("queue")
						got[m.Name][q.AsString()] = p.Value
					}
				}
			}
		}
		return got["flyerbase.tasks.waiting"], got["flyerbase.tasks.in_progress"], got["flyerbase.tasks.waiting.age"]
	}
	waiting, busy, age := see()
	if len(waiting) != 2 || waiting["mail"] != 1 || waiting["nobody"] != 1 || busy["mail"] != 1 {
		t.Errorf("waiting %v, in progress %v", waiting, busy)
	}
	if age["mail"] < 1 || age["nobody"] < 1 || age["mail"] > 30 {
		t.Errorf("ages %v", age)
	}
	second, err := cons.Next()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = first.DoubleAck(ctx), second.DoubleAck(ctx)
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		waiting, _, _ = see()
		if _, there := waiting["mail"]; !there && waiting["nobody"] == 1 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("after all of mail's tasks are done: %v", waiting)
		}
	}
}
