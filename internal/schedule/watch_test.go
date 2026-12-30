package schedule

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestWatchTellsWhichSchedulesAreLate(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	nc, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev"}
	ctx := t.Context()
	if err := e.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.Apply(ctx, []Spec{{Name: "often", Every: "1s"}, {Name: "yearly", Cron: "0 0 0 1 1 *"}}); err != nil {
		t.Fatal(err)
	}
	go e.Watch(ctx, 50*time.Millisecond)
	late := func() map[string]float64 {
		var rm metricdata.ResourceMetrics
		if err := reader.Collect(context.Background(), &rm); err != nil {
			t.Fatal(err)
		}
		out := map[string]float64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if g, ok := m.Data.(metricdata.Gauge[float64]); ok && m.Name == "flyerbase.schedule.overdue" {
					for _, p := range g.DataPoints {
						s, _ := p.Attributes.Value("schedule")
						out[s.AsString()] = p.Value
					}
				}
			}
		}
		return out
	}
	time.Sleep(3 * time.Second)
	if got := late(); len(got) != 2 || got["often"] > 1 || got["yearly"] != 0 {
		t.Fatalf("all on time: %v", got)
	}
	nc.Close() // nothing is heard of NATS any more
	time.Sleep(3 * time.Second)
	if got := late(); got["often"] < 1.5 || got["yearly"] != 0 {
		t.Errorf("NATS is gone: %v", got)
	}
}

func TestWhatIsKnownOfAScheduleOutlivesItsEvents(t *testing.T) {
	monthly := Spec{Name: "bill", Cron: "0 0 0 1 * *"}
	next := time.Now().Add(-time.Hour)
	known := map[string]Status{"bill": {Spec: monthly, LastFired: next.Add(-30 * 24 * time.Hour), Next: next}, "gone": {Spec: Spec{Name: "gone"}}}
	if got := update(known, []Status{{Spec: monthly}}); len(got) != 1 || !got["bill"].Next.Equal(next) {
		t.Errorf("its last event is no longer kept: %+v", got)
	}
	monthly.Cron = "0 0 0 2 * *"
	if got := update(known, []Status{{Spec: monthly}}); !got["bill"].Next.IsZero() {
		t.Errorf("a new timetable: %+v", got)
	}
}
