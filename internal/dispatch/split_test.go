package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

func TestKeyedSplitKeepsDocumentsTogether(t *testing.T) {
	f := setup(t)
	stable, cand := newFn(t), newFn(t)
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", stable.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	spec := rollout.Spec{ID: "ro-fn", Kind: rollout.KindFunction, Target: "fns/publisher", Stable: "p-1", Candidate: "p-2"}
	rt := Router{D: f.d, Resolve: func(rollout.Spec) ([]string, string, string, error) {
		return []string{"on-post"}, stable.srv.URL, cand.srv.URL, nil
	}}
	if err := rt.Route(context.Background(), spec, rollout.Traffic{Stable: "p-1", Candidate: "p-2", Weight: 50}); err != nil {
		t.Fatal(err)
	}
	const docs, each = 20, 3
	for i := range docs {
		for j := range each {
			f.write(t, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": j})
		}
	}
	eventually(t, "all deliveries", func() bool { return len(stable.got())+len(cand.got()) == docs*each })
	seen := map[string]string{}
	count := func(fn *fn, name string) {
		for _, r := range fn.got() {
			doc := r.h.Get("Ce-Subject")
			if prev, ok := seen[doc]; ok && prev != name {
				t.Errorf("%s went to both revisions", doc)
			}
			seen[doc] = name
			if r.h.Get(DryRunHeader) != "" {
				t.Error("canary deliveries are real, not dry runs")
			}
		}
	}
	count(stable, "stable")
	count(cand, "candidate")
	if len(stable.got()) == 0 || len(cand.got()) == 0 {
		t.Errorf("a 50%% split should use both: stable %d, candidate %d", len(stable.got()), len(cand.got()))
	}

	// Promotion removes the split; the trigger's own URL serves again.
	if err := rt.Route(context.Background(), spec, rollout.Traffic{Weight: 100}); err != nil {
		t.Fatal(err)
	}
	if f.d.split("on-post") != nil {
		t.Fatal("split should be cleared")
	}
}

func TestMirrorSendsDryRuns(t *testing.T) {
	f := setup(t)
	stable, cand := newFn(t), newFn(t, 500, 500, 500) // a failing candidate must not affect delivery
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", stable.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.d.SetSplit("on-post", &Split{Rollout: "ro", Traffic: rollout.Traffic{Stable: "a", Candidate: "b", Mirror: true},
		StableURL: stable.srv.URL, CandidateURL: cand.srv.URL})
	for i := range 3 {
		f.write(t, fmt.Sprintf("posts/m%d", i), 0, map[string]any{})
	}
	eventually(t, "mirrored deliveries", func() bool { return len(stable.got()) == 3 && len(cand.got()) == 3 })
	for _, r := range cand.got() {
		if r.h.Get(DryRunHeader) != "true" {
			t.Error("mirrored delivery lacks the dry-run marker")
		}
	}
	for _, r := range stable.got() {
		if r.h.Get(DryRunHeader) != "" {
			t.Error("real delivery marked as dry run")
		}
	}
	if dl := f.deadLetters(t, "on-post"); len(dl) != 0 {
		t.Errorf("shadow failures must not dead-letter: %d", len(dl))
	}
}

func TestKnativeResolver(t *testing.T) {
	f := setup(t)
	trs := []Trigger{
		f.trigger(t, "a", "posts/{id}", "http://publisher.fns.svc.cluster.local/events", nil),
		f.trigger(t, "b", "posts/{id}/comments/{c}", "http://publisher.fns.svc.cluster.local/events", nil),
		f.trigger(t, "c", "users/{id}", "http://other.fns.svc.cluster.local", nil),
	}
	if err := f.d.Apply(context.Background(), trs); err != nil {
		t.Fatal(err)
	}
	res := KnativeResolver(f.d, "current", "candidate")
	names, su, cu, err := res(rollout.Spec{Target: "fns/publisher"})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || !strings.HasPrefix(su, "http://current-publisher.fns.svc.cluster.local/events") ||
		cu != "http://candidate-publisher.fns.svc.cluster.local/events" {
		t.Fatalf("%v %s %s", names, su, cu)
	}
	if names, _, _, _ := res(rollout.Spec{Target: "fns/none"}); len(names) != 0 {
		t.Fatal(names)
	}
}
