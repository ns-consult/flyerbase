package rollout

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// byTarget records the last split routed to each target.
type byTarget struct {
	mu   sync.Mutex
	last map[string]Traffic
}

func (b *byTarget) Route(_ context.Context, s Spec, t Traffic) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.last == nil {
		b.last = map[string]Traffic{}
	}
	b.last[s.Target] = t
	return nil
}

func (b *byTarget) weights(targets ...string) []int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]int, len(targets))
	for i, t := range targets {
		out[i] = b.last[t].Weight
	}
	return out
}

func wavedRelease() Spec {
	return Spec{ID: "rel-w", Kind: KindRelease, Members: []Member{
		{Kind: KindFunction, Target: "billing", Stable: "b-1", Candidate: "b-2", Critical: true},
		{Kind: KindFunction, Target: "thumbs", Stable: "t-1", Candidate: "t-2", Wave: 0},
		{Kind: KindFunction, Target: "search", Stable: "s-1", Candidate: "s-2", Wave: 1},
		{Kind: KindFunction, Target: "mail", Stable: "m-1", Candidate: "m-2", Wave: 1},
	}, Strategy: Strategy{Steps: []Step{{Weight: 10, Hold: time.Minute}, {Weight: 50, Hold: time.Minute}},
		Checks: []Check{{Name: "e", Query: "err", Max: ptr(0.1)}}}}
}

func TestWavesOrderCriticalLast(t *testing.T) {
	s := wavedRelease()
	var got [][]string
	for _, w := range s.Waves() {
		var names []string
		for _, m := range w {
			names = append(names, m.Target)
		}
		got = append(got, names)
	}
	want := [][]string{{"thumbs"}, {"search", "mail"}, {"billing"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("waves %v, want %v", got, want)
	}
	plain := spec(Canary(time.Minute))
	if w := plain.Waves(); len(w) != 1 || w[0][0].Target != "publisher" {
		t.Fatalf("a plain rollout is one wave: %v", w)
	}
}

func TestReleaseWavesStartAfterPromotion(t *testing.T) {
	c, _, m, ev, ck := newRig(t)
	rt := &byTarget{}
	c.Routers[KindFunction] = rt
	r := &Rollout{Spec: wavedRelease()}
	ctx := context.Background()
	m.vals["err"] = 0
	order := []string{"thumbs", "search", "mail", "billing"}

	step := func() {
		t.Helper()
		if _, err := c.Reconcile(ctx, r); err != nil {
			t.Fatal(err)
		}
		ck.add(time.Minute)
	}
	want := [][]int{
		{10, 0, 0, 0}, {50, 0, 0, 0}, // wave 1: thumbs
		{100, 10, 10, 0}, {100, 50, 50, 0}, // wave 2: search and mail
		{100, 100, 100, 10}, {100, 100, 100, 50}, // critical: billing
		{100, 100, 100, 100},
	}
	for i, w := range want {
		step()
		if got := rt.weights(order...); !reflect.DeepEqual(got, w) {
			t.Fatalf("reconcile %d: weights %v, want %v (status %+v)", i, got, w, r.Status)
		}
	}
	if r.Status.Phase != Promoted || r.Status.Wave != 2 {
		t.Fatalf("status %+v", r.Status)
	}
	if r.Status.Message == "" || ev.types()[len(*ev)-1] != "revision.v1.promoted" {
		t.Fatalf("events %v", ev.types())
	}
}

func TestReleaseWaveBreachRollsBackEarlierWaves(t *testing.T) {
	c, _, m, _, ck := newRig(t)
	rt := &byTarget{}
	c.Routers[KindFunction] = rt
	r := &Rollout{Spec: wavedRelease()}
	ctx := context.Background()
	m.vals["err"] = 0
	for i := 0; i < 3; i++ { // wave 1 done, wave 2 at 10%
		_, _ = c.Reconcile(ctx, r)
		ck.add(time.Minute)
	}
	if r.Status.Wave != 1 || r.Status.Step != 0 {
		t.Fatalf("status %+v", r.Status)
	}
	m.vals["err"] = 0.5
	_, _ = c.Reconcile(ctx, r)
	if r.Status.Phase != RolledBack {
		t.Fatalf("status %+v", r.Status)
	}
	if got := rt.weights("thumbs", "search", "mail", "billing"); !reflect.DeepEqual(got, []int{0, 0, 0, 0}) {
		t.Fatalf("a breach rolls back every wave, promoted ones too: %v", got)
	}
}

func TestChecksRunWhileLaterWaveIsAtZero(t *testing.T) {
	c, _, m, _, ck := newRig(t)
	c.Routers[KindFunction] = &byTarget{}
	s := wavedRelease()
	s.Strategy.Steps = []Step{{Weight: 0, Pause: true}}
	r := &Rollout{Spec: s}
	ctx := context.Background()
	m.vals["err"] = 0
	_, _ = c.Reconcile(ctx, r)
	c.Resume(r)
	_, _ = c.Reconcile(ctx, r) // wave 2 at 0%, wave 1 promoted
	ck.add(time.Second)
	m.vals["err"] = 0.5
	_, _ = c.Reconcile(ctx, r)
	if r.Status.Phase != RolledBack {
		t.Fatalf("an earlier wave on its candidate is checked even at 0%%: %+v", r.Status)
	}
}

func TestCohortsPickBeforeWeight(t *testing.T) {
	tr := Traffic{Stable: "a", Candidate: "b", Cohorts: []Cohort{
		{Name: "internal", Attribute: "data.orgId", Values: []string{"org-internal"}},
		{Name: "keys", Values: []string{"doc-7"}},
	}}
	attrs := func(org string) Attrs {
		return func(n string) (string, bool) {
			if n == "data.orgId" && org != "" {
				return org, true
			}
			return "", false
		}
	}
	if got := tr.PickFor("ro", "doc-1", attrs("org-internal")); got != "b" {
		t.Fatalf("chosen tenant goes to candidate at 0%%: %s", got)
	}
	if got := tr.PickFor("ro", "doc-1", attrs("org-other")); got != "a" {
		t.Fatalf("other tenant stays: %s", got)
	}
	if got := tr.Pick("ro", "doc-7"); got != "b" {
		t.Fatalf("key cohort: %s", got)
	}
	if got := tr.Pick("ro", "doc-1"); got != "a" {
		t.Fatalf("no attrs: %s", got)
	}
	if tr.Idle() {
		t.Fatal("a split with cohorts is not idle")
	}
	tr.Weight = 100
	if got := tr.PickFor("ro", "doc-1", attrs("org-other")); got != "b" {
		t.Fatal("weight 100 serves everyone")
	}
}

func TestCohortStepsAddUp(t *testing.T) {
	c, rt, _, ev, ck := newRig(t)
	internal := Cohort{Name: "internal", Attribute: "data.orgId", Values: []string{"o1"}}
	early := Cohort{Name: "early", Attribute: "data.orgId", Values: []string{"o2", "o3"}}
	r := &Rollout{Spec: spec(Strategy{Steps: []Step{
		{Cohorts: []Cohort{internal}, Hold: time.Minute},
		{Cohorts: []Cohort{early}, Hold: time.Minute},
		{Weight: 25, Hold: time.Minute},
	}})}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := c.Reconcile(ctx, r); err != nil {
			t.Fatal(err)
		}
		ck.add(time.Minute)
	}
	var names [][]string
	for _, call := range rt.calls {
		var n []string
		for _, co := range call.Cohorts {
			n = append(n, co.Name)
		}
		names = append(names, n)
	}
	want := [][]string{{"internal"}, {"internal", "early"}, {"internal", "early"}}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("cohorts per step %v, want %v", names, want)
	}
	if got := r.Traffic(); len(got.Cohorts) != 2 || got.Weight != 25 {
		t.Fatalf("traffic %+v", got)
	}
	if r.Status.Message != "step 2: 25% + cohorts internal, early" {
		t.Fatalf("message %q", r.Status.Message)
	}
	_, _ = c.Reconcile(ctx, r)
	if r.Status.Phase != Promoted || len(rt.last().Cohorts) != 0 || len(r.Traffic().Cohorts) != 0 {
		t.Fatalf("promotion drops cohorts: %+v %+v", r.Status, rt.last())
	}
	_ = ev
}

func TestCohortValidation(t *testing.T) {
	s := spec(Strategy{Steps: []Step{{Cohorts: []Cohort{{Name: "x"}}}}})
	if err := s.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cohort without values: %v", err)
	}
	r := releaseSpec()
	r.Members[0].Wave = -1
	if err := r.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative wave: %v", err)
	}
}

func TestSpecJSONCohorts(t *testing.T) {
	var j SpecJSON
	j.ID, j.Kind, j.Target, j.Stable, j.Candidate = "x", KindRuleSet, "default", "a", "b"
	j.Strategy.Steps = append(j.Strategy.Steps, struct {
		Weight  int      `json:"weight"`
		Mirror  bool     `json:"mirror,omitempty"`
		Hold    string   `json:"hold,omitempty"`
		Pause   bool     `json:"pause,omitempty"`
		Cohorts []Cohort `json:"cohorts,omitempty"`
	}{Hold: "5m", Cohorts: []Cohort{{Attribute: "subject.id", Values: []string{"u1"}}}})
	s, err := j.Spec()
	if err != nil || len(s.Strategy.Steps[0].Cohorts) != 1 || s.Strategy.Steps[0].Hold != 5*time.Minute {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestEventAttribute(t *testing.T) {
	e := &event.Event{AuthID: "fn", Subject: "s", Data: []byte(`{"value":{"orgId":"o1","n":3,"ok":true}}`)}
	for name, want := range map[string]string{"authid": "fn", "subject": "s", "data.value.orgId": "o1",
		"data.value.n": "3", "data.value.ok": "true"} {
		if got, ok := e.Attribute(name); !ok || got != want {
			t.Errorf("%s: %q %v", name, got, ok)
		}
	}
	for _, name := range []string{"data.value", "data.missing", "nope", "partitionkey"} {
		if _, ok := e.Attribute(name); ok {
			t.Errorf("%s should be missing", name)
		}
	}
}
