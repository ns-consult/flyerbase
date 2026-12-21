package rollout

import (
	"context"
	"errors"
	"testing"
	"time"
)

func releaseSpec() Spec {
	return Spec{ID: "rel-1", Kind: KindRelease, Members: []Member{
		{Kind: KindFunction, Target: "fns/publisher", Stable: "p-1", Candidate: "p-2"},
		{Kind: KindRuleSet, Target: "default", Stable: "rs-a", Candidate: "rs-b"},
	}, Strategy: Strategy{Steps: []Step{{Weight: 10, Hold: time.Minute}, {Weight: 50, Hold: time.Minute}},
		Checks: []Check{{Name: "e", Query: `err{rev="{{candidate.fns/publisher}}",rs="{{candidate.default}}"}`, Max: ptr(0.1)}}}}
}

func TestReleaseMovesMembersTogether(t *testing.T) {
	c, fnRouter, m, _, ck := newRig(t)
	rules := &fakeRouter{}
	c.Routers[KindRuleSet] = rules
	r := &Rollout{Spec: releaseSpec()}
	ctx := context.Background()
	_, _ = c.Reconcile(ctx, r)
	if fnRouter.last().Weight != 10 || rules.last().Weight != 10 || rules.last().Candidate != "rs-b" {
		t.Fatalf("fn %+v rules %+v", fnRouter.last(), rules.last())
	}
	ck.add(time.Second)
	m.vals[`err{rev="p-2",rs="rs-b"}`] = 0.5
	_, _ = c.Reconcile(ctx, r)
	if r.Status.Phase != RolledBack || fnRouter.last().Weight != 0 || rules.last().Weight != 0 {
		t.Fatalf("a breach must roll back every member: %+v", r.Status)
	}
}

func TestReleaseRouteErrorStillMovesOthers(t *testing.T) {
	c, fnRouter, _, _, _ := newRig(t)
	rules := &fakeRouter{fail: errors.New("down")}
	c.Routers[KindRuleSet] = rules
	r := &Rollout{Spec: releaseSpec()}
	if _, err := c.Reconcile(context.Background(), r); err == nil {
		t.Fatal("want error")
	}
	if len(fnRouter.calls) != 1 || r.Status.Phase != Pending {
		t.Fatalf("other members are still attempted, and the step is retried: %v %+v", fnRouter.calls, r.Status)
	}
}

func TestReleaseValidationAndBusy(t *testing.T) {
	s := releaseSpec()
	s.Members = append(s.Members, s.Members[0])
	if err := s.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate member: %v", err)
	}
	s = releaseSpec()
	s.Members = nil
	if err := s.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatal("release without members")
	}
	plain := spec(Canary(time.Minute))
	plain.Members = releaseSpec().Members
	if err := plain.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatal("members on a non-release")
	}

	c, _, _, _, _ := newRig(t)
	c.Routers[KindRuleSet] = &fakeRouter{}
	m := NewManager(c)
	if _, err := m.Start(context.Background(), releaseSpec()); err != nil {
		t.Fatal(err)
	}
	solo := Spec{ID: "solo", Kind: KindRuleSet, Target: "default", Stable: "rs-a", Candidate: "rs-c",
		Strategy: Strategy{Steps: []Step{{Weight: 5}}}}
	if _, err := m.Start(context.Background(), solo); !errors.Is(err, ErrBusy) {
		t.Fatalf("a member in a release is busy: %v", err)
	}
}
