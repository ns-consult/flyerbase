package rollout

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
)

type fakeRouter struct {
	mu    sync.Mutex
	calls []Traffic
	fail  error
}

func (f *fakeRouter) Route(_ context.Context, _ Spec, t Traffic) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.calls = append(f.calls, t)
	return nil
}

func (f *fakeRouter) last() Traffic { return f.calls[len(f.calls)-1] }

type fakeMetrics struct {
	vals map[string]float64
	err  error
	seen []string
}

func (f *fakeMetrics) Value(_ context.Context, q string) (float64, bool, error) {
	f.seen = append(f.seen, q)
	if f.err != nil {
		return 0, false, f.err
	}
	v, ok := f.vals[q]
	return v, ok, nil
}

type events []*event.Event

func (e *events) Emit(_ context.Context, ev *event.Event) error { *e = append(*e, ev); return nil }

// checked validates every event against its schema before recording it.
type checked struct {
	t  testing.TB
	ev *events
}

func (c checked) Emit(ctx context.Context, ev *event.Event) error {
	c.t.Helper()
	eventtest.Check(c.t, ev)
	return c.ev.Emit(ctx, ev)
}

func (e events) types() []string {
	var out []string
	for _, ev := range e {
		out = append(out, strings.TrimPrefix(ev.Type, event.TypePrefix))
	}
	return out
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func ptr(f float64) *float64         { return &f }
func newRig(t testing.TB) (*Controller, *fakeRouter, *fakeMetrics, *events, *clock) {
	rt := &fakeRouter{}
	m := &fakeMetrics{vals: map[string]float64{}}
	ev := &events{}
	ck := &clock{t: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	c := &Controller{Routers: map[Kind]Router{KindFunction: rt}, Metrics: m, Emitter: checked{t, ev}, Source: "//test", Now: ck.now}
	return c, rt, m, ev, ck
}

func spec(st Strategy) Spec {
	return Spec{ID: "ro-1", Kind: KindFunction, Target: "publisher", Stable: "publisher-00001", Candidate: "publisher-00002", Strategy: st}
}

func TestValidate(t *testing.T) {
	ok := spec(Canary(time.Minute))
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []func(*Spec){
		func(s *Spec) { s.ID = "" },
		func(s *Spec) { s.Candidate = s.Stable },
		func(s *Spec) { s.Strategy.Steps = nil },
		func(s *Spec) { s.Strategy.Steps[0].Weight = 101 },
		func(s *Spec) { s.Strategy.Checks = []Check{{Name: "x", Query: "q"}} },
		func(s *Spec) {
			s.Strategy.Checks = []Check{{Name: "x", Query: "q", Max: ptr(1)}, {Name: "x", Query: "q", Max: ptr(1)}}
		},
	}
	for i, f := range bad {
		s := spec(Canary(time.Minute))
		f(&s)
		if err := s.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("case %d: got %v, want ErrInvalid", i, err)
		}
	}
}

func TestCanaryPromotes(t *testing.T) {
	c, rt, m, ev, ck := newRig(t)
	st := Canary(time.Minute, Check{Name: "errors", Query: `err{rev="{{candidate}}"}`, Max: ptr(0.01)})
	st.Interval = 20 * time.Second
	r := &Rollout{Spec: spec(st)}
	m.vals[`err{rev="publisher-00002"}`] = 0.001

	wantWeights := []int{0, 5, 25, 50, 100}
	for i := 0; i < 100 && !r.Status.Phase.Terminal(); i++ {
		next, err := c.Reconcile(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if next > st.Interval {
			t.Fatalf("next %v exceeds interval", next)
		}
		ck.add(next)
	}
	if r.Status.Phase != Promoted || r.Status.Weight != 100 {
		t.Fatalf("status %+v", r.Status)
	}
	var got []int
	for _, call := range rt.calls {
		got = append(got, call.Weight)
	}
	if fmt.Sprint(got) != fmt.Sprint(wantWeights) {
		t.Errorf("weights %v, want %v", got, wantWeights)
	}
	if !rt.calls[0].Mirror {
		t.Error("first step should mirror")
	}
	if len(m.seen) == 0 || m.seen[0] != `err{rev="publisher-00002"}` {
		t.Errorf("query not expanded: %v", m.seen)
	}
	tt := ev.types()
	if tt[len(tt)-1] != "revision.v1.promoted" || len(tt) != 5 {
		t.Errorf("events %v", tt)
	}
}

func TestBreachRollsBack(t *testing.T) {
	c, rt, m, ev, ck := newRig(t)
	st := Canary(time.Minute, Check{Name: "errors", Query: "err", Max: ptr(0.01), FailureLimit: 1})
	r := &Rollout{Spec: spec(st)}
	ctx := context.Background()
	if _, err := c.Reconcile(ctx, r); err != nil {
		t.Fatal(err)
	}
	m.vals["err"] = 0.5
	ck.add(10 * time.Second)
	if _, err := c.Reconcile(ctx, r); err != nil { // first breach tolerated
		t.Fatal(err)
	}
	if r.Status.Phase != Progressing || r.Status.Failures["errors"] != 1 {
		t.Fatalf("after one breach: %+v", r.Status)
	}
	ck.add(10 * time.Second)
	next, err := c.Reconcile(ctx, r)
	if err != nil || next != 0 {
		t.Fatal(next, err)
	}
	if r.Status.Phase != RolledBack || !strings.Contains(r.Status.Message, "errors") {
		t.Fatalf("status %+v", r.Status)
	}
	if l := rt.last(); l.Weight != 0 || l.Mirror {
		t.Errorf("rollback traffic %+v", l)
	}
	if tt := ev.types(); tt[len(tt)-1] != "revision.v1.rolledBack" {
		t.Errorf("events %v", tt)
	}
	if tr := r.Traffic(); tr.Weight != 0 {
		t.Errorf("Traffic after rollback %+v", tr)
	}
}

func TestBreachResetsOnPass(t *testing.T) {
	c, _, m, _, ck := newRig(t)
	r := &Rollout{Spec: spec(Canary(time.Hour, Check{Name: "e", Query: "q", Max: ptr(1), FailureLimit: 1}))}
	ctx := context.Background()
	_, _ = c.Reconcile(ctx, r)
	for _, v := range []float64{5, 0, 5, 0, 5} {
		m.vals["q"] = v
		ck.add(time.Second)
		if _, err := c.Reconcile(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if r.Status.Phase != Progressing {
		t.Fatalf("non-consecutive breaches should not roll back: %+v", r.Status)
	}
}

func TestMetricsOutageHolds(t *testing.T) {
	c, _, m, _, ck := newRig(t)
	r := &Rollout{Spec: spec(Strategy{Steps: []Step{{Weight: 10, Hold: time.Minute}}, Checks: []Check{{Name: "e", Query: "q", Max: ptr(1), RequireData: true}}})}
	ctx := context.Background()
	_, _ = c.Reconcile(ctx, r)
	m.err = errors.New("down")
	ck.add(2 * time.Minute)
	if _, err := c.Reconcile(ctx, r); err != nil {
		t.Fatal(err)
	}
	// An outage is not a breach; the step still completes after its hold.
	if r.Status.Phase != Promoted {
		t.Fatalf("%+v", r.Status)
	}
}

func TestRequireData(t *testing.T) {
	c, _, _, _, ck := newRig(t)
	r := &Rollout{Spec: spec(Strategy{Steps: []Step{{Weight: 10, Hold: time.Minute}}, Checks: []Check{{Name: "e", Query: "q", Max: ptr(1), RequireData: true}}})}
	_, _ = c.Reconcile(context.Background(), r)
	ck.add(time.Second)
	_, _ = c.Reconcile(context.Background(), r)
	if r.Status.Phase != RolledBack {
		t.Fatalf("%+v", r.Status)
	}
}

func TestBlueGreenPausesForResume(t *testing.T) {
	c, rt, _, _, ck := newRig(t)
	r := &Rollout{Spec: spec(BlueGreen())}
	ctx := context.Background()
	for range 3 {
		_, _ = c.Reconcile(ctx, r)
		ck.add(time.Hour)
	}
	if r.Status.Phase != Paused || rt.last().Weight != 0 {
		t.Fatalf("%+v", r.Status)
	}
	c.Resume(r)
	_, _ = c.Reconcile(ctx, r)
	if r.Status.Phase != Promoted || rt.last().Weight != 100 {
		t.Fatalf("%+v", r.Status)
	}
}

func TestAbort(t *testing.T) {
	c, rt, _, _, _ := newRig(t)
	r := &Rollout{Spec: spec(Canary(time.Minute))}
	_, _ = c.Reconcile(context.Background(), r)
	if err := c.Abort(context.Background(), r, "looks wrong"); err != nil {
		t.Fatal(err)
	}
	if r.Status.Phase != RolledBack || r.Status.Message != "looks wrong" || rt.last().Weight != 0 {
		t.Fatalf("%+v", r.Status)
	}
}

func TestRouterErrorRetries(t *testing.T) {
	c, rt, _, _, _ := newRig(t)
	r := &Rollout{Spec: spec(Canary(time.Minute))}
	rt.fail = errors.New("api down")
	if _, err := c.Reconcile(context.Background(), r); err == nil {
		t.Fatal("want error")
	}
	rt.fail = nil
	if _, err := c.Reconcile(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if r.Status.Step != 0 || len(rt.calls) != 1 {
		t.Fatalf("%+v %v", r.Status, rt.calls)
	}
}

func TestPickSticky(t *testing.T) {
	tr := Traffic{Stable: "a", Candidate: "b"}
	onB := map[string]bool{}
	for _, w := range []int{0, 5, 25, 50, 100} {
		tr.Weight = w
		n := 0
		for i := range 10000 {
			k := fmt.Sprintf("doc-%d", i)
			got := tr.Pick("ro-1", k)
			if onB[k] && got != "b" {
				t.Fatalf("key %s left the candidate at weight %d", k, w)
			}
			if got == "b" {
				onB[k] = true
				n++
			}
		}
		if d := n - w*100; d < -300 || d > 300 {
			t.Errorf("weight %d: %d of 10000 on candidate", w, n)
		}
	}
}

func TestManager(t *testing.T) {
	c, rt, _, _, ck := newRig(t)
	m := NewManager(c)
	ctx := context.Background()
	s := spec(Strategy{Steps: []Step{{Weight: 50, Hold: time.Minute}}})
	if _, err := m.Start(ctx, s); err != nil {
		t.Fatal(err)
	}
	s2 := s
	s2.ID = "ro-2"
	if _, err := m.Start(ctx, s2); !errors.Is(err, ErrBusy) {
		t.Fatalf("want ErrBusy, got %v", err)
	}
	ck.add(2 * time.Minute)
	if next := m.Tick(ctx); !next.IsZero() {
		t.Errorf("nothing should be due, got %v", next)
	}
	got, _ := m.Get("ro-1")
	if got.Status.Phase != Promoted || rt.last().Weight != 100 {
		t.Fatalf("%+v", got.Status)
	}
	if _, err := m.Start(ctx, s2); err != nil {
		t.Fatalf("target is free after promotion: %v", err)
	}
	if _, err := m.Abort(ctx, "ro-2", ""); err != nil {
		t.Fatal(err)
	}
	if l := m.List(); len(l) != 2 || l[1].Status.Phase != RolledBack {
		t.Fatalf("%+v", l)
	}
}

func TestPrometheus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("query") {
		case "one":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"0.25"]}]}}`))
		case "none":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		case "nan":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1,"NaN"]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"error","error":"parse error"}`))
		}
	}))
	defer srv.Close()
	p := Prometheus{URL: srv.URL}
	ctx := context.Background()
	if v, ok, err := p.Value(ctx, "one"); err != nil || !ok || v != 0.25 {
		t.Errorf("one: %v %v %v", v, ok, err)
	}
	if _, ok, err := p.Value(ctx, "none"); err != nil || ok {
		t.Errorf("none: %v %v", ok, err)
	}
	if _, ok, err := p.Value(ctx, "nan"); err != nil || ok {
		t.Errorf("nan: %v %v", ok, err)
	}
	if _, _, err := p.Value(ctx, "bad"); err == nil {
		t.Error("bad: want error")
	}
}
