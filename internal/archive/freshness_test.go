package archive

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestFreshness(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	s, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	stored := func(seq uint64) time.Time {
		t.Helper()
		m, err := s.GetMsg(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		return m.Time
	}
	start := time.Now().Add(-time.Hour)
	f := &freshness{whole: start}
	look := func() {
		t.Helper()
		if err := f.look(ctx, js, scope.Stream()); err != nil {
			t.Fatal(err)
		}
	}

	writeN(t, l, 0, 3)
	look()
	if !f.whole.Equal(start) {
		t.Errorf("an archive nobody has read counts as whole until %s", f.whole)
	}
	f.reached(1)
	look()
	if !f.whole.Equal(stored(2)) || !f.newest.Equal(stored(1)) {
		t.Errorf("with 1 of 3 archived: whole until %s, newest %s", f.whole, f.newest)
	}
	// The first event that waits was erased: the next one counts.
	if err := s.SecureDeleteMsg(ctx, 2); err != nil {
		t.Fatal(err)
	}
	look()
	if !f.whole.Equal(stored(3)) {
		t.Errorf("behind since %s, want the event after the erased one, %s", f.whole, stored(3))
	}
	f.reached(3)
	before := time.Now()
	look()
	if f.whole.Before(before) || !f.newest.Equal(stored(3)) {
		t.Errorf("with everything archived: whole until %s, newest %s", f.whole, f.newest)
	}
	// All that waits was erased.
	writeN(t, l, 3, 1)
	if err := s.SecureDeleteMsg(ctx, 4); err != nil {
		t.Fatal(err)
	}
	before = time.Now()
	look()
	if f.whole.Before(before) {
		t.Errorf("nothing waits, and yet whole until %s", f.whole)
	}
	// The stream was lost and made again: the archive is no copy of it.
	was := f.whole
	f.reached(100)
	look()
	if !f.whole.Equal(was) {
		t.Error("a stream that ends before its archive counts as archived")
	}
}

// brokenStore can't be written to, or not even listed.
type brokenStore struct {
	memStore
	list bool
}

func (b *brokenStore) List(ctx context.Context, prefix string) ([]string, error) {
	if b.list {
		return nil, errors.New("no such bucket")
	}
	return b.memStore.List(ctx, prefix)
}

func (b *brokenStore) Put(context.Context, string, io.Reader, int64, string) error {
	return errors.New("the bucket is read-only")
}

// metrics is the package's metrics: they go to the first provider that is set.
var metrics = sync.OnceValue(func() *sdkmetric.ManualReader {
	r := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(r)))
	return r
})

// TestKeepReportsAge: the metrics are there, and grow, when the archive
// can't be written or read.
func TestKeepReportsAge(t *testing.T) {
	reader := metrics()
	for name, st := range map[string]Store{"works": &memStore{}, "no writes": &brokenStore{}, "no reads": &brokenStore{list: true}} {
		t.Run(name, func(t *testing.T) {
			_, js := testenv.NATS(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			l := &commitlog.Log{JS: js, Scope: scope}
			if err := l.Ensure(ctx, 1); err != nil {
				t.Fatal(err)
			}
			last := writeN(t, l, 0, 3)
			a := &Archiver{JS: js, Scope: scope, Store: st, Prefix: "archive", MaxAge: 10 * time.Millisecond}
			segs := make(chan Segment, 10)
			a.OnSegment = func(s Segment) { segs <- s }
			done := make(chan struct{})
			go func() { a.Keep(ctx); close(done) }()
			if name == "works" {
				waitSeg(t, segs, last)
				if err := a.fresh.look(ctx, js, scope.Stream()); err != nil {
					t.Fatal(err)
				}
			}
			var before map[string]float64
			for deadline := time.Now().Add(5 * time.Second); before["flyerbase.archive.age"] == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				before = gauges(t, reader)
			}
			time.Sleep(50 * time.Millisecond)
			after := gauges(t, reader)
			if after["flyerbase.archive.age"] <= before["flyerbase.archive.age"] {
				t.Errorf("age went from %v to %v", before, after)
			}
			m, err := js.Stream(ctx, scope.Stream())
			if err != nil {
				t.Fatal(err)
			}
			if name == "works" {
				var newest *jetstream.RawStreamMsg
				if newest, err = m.GetMsg(ctx, last); err != nil {
					t.Fatal(err)
				}
				if got, want := after["flyerbase.archive.newest_event.timestamp"], float64(newest.Time.UnixMilli())/1000; got != want {
					t.Errorf("newest event at %f, want %f", got, want)
				}
			}
			cancel()
			<-done
		})
	}
}

func gauges(t *testing.T, r *sdkmetric.ManualReader) map[string]float64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[float64]); ok && len(g.DataPoints) > 0 {
				got[m.Name] = g.DataPoints[len(g.DataPoints)-1].Value
			}
		}
	}
	return got
}
