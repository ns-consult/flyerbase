package rules

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

// candidateDir copies the test ruleset without the public-read rule, so the
// candidate denies what live allows for public posts.
func candidateRuleSet(t *testing.T) *RuleSet {
	t.Helper()
	dir := t.TempDir()
	files, _ := filepath.Glob("testdata/ruleset/*")
	for _, f := range files {
		if filepath.Base(f) == "06-public-read.cedar" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

type recSink struct {
	mu       sync.Mutex
	recorded []Decision
	diverged [][2]Decision
}

func (s *recSink) Record(_ context.Context, _ Request, d Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recorded = append(s.recorded, d)
}

func (s *recSink) Diverged(_ context.Context, _ Request, a, b Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.diverged = append(s.diverged, [2]Decision{a, b})
}

func publicGet(who string) Request {
	return Request{Subject: Ref{Type: "User", ID: who}, Action: "get", Resource: ref("Post::public")}
}

func TestShadowNeverChangesEnforcement(t *testing.T) {
	e := engine(t)
	sink := &recSink{}
	e.Sink = sink
	live := e.RuleSet()
	cand := candidateRuleSet(t)
	e.Stage("ro-rules", cand, rollout.Traffic{Stable: live.Revision, Mirror: true})

	d, err := e.Evaluate(context.Background(), publicGet("bob"))
	if err != nil {
		t.Fatal(err)
	}
	if !d.Allow || d.Revision != live.Revision {
		t.Fatalf("shadow must enforce live: %+v", d)
	}
	if len(sink.diverged) != 1 {
		t.Fatalf("want one divergence, got %d", len(sink.diverged))
	}
	got := sink.diverged[0]
	if got[0].ID != d.ID || got[1].Revision != cand.Revision || got[1].Allow {
		t.Fatalf("divergence %+v", got)
	}
	if len(sink.recorded) != 1 {
		t.Fatalf("only the enforced decision is recorded, got %d", len(sink.recorded))
	}

	// Agreement produces no divergence.
	if _, err := e.Evaluate(context.Background(), Request{Subject: ref("User::alice"), Action: "get", Resource: ref("Post::draft")}); err != nil {
		t.Fatal(err)
	}
	if len(sink.diverged) != 1 {
		t.Fatal("agreeing decisions must not diverge")
	}
}

func TestCanaryCohortIsSticky(t *testing.T) {
	e := engine(t)
	sink := &recSink{}
	e.Sink = sink
	live := e.RuleSet()
	cand := candidateRuleSet(t)
	tr := rollout.Traffic{Stable: live.Revision, Weight: 30}
	e.Stage("ro-rules", cand, tr)

	onCand := 0
	for i := range 200 {
		who := fmt.Sprintf("user-%d", i)
		d, err := e.Evaluate(context.Background(), publicGet(who))
		if err != nil {
			t.Fatal(err)
		}
		tr.Candidate = cand.Revision
		want := tr.Pick("ro-rules", "User::"+who)
		if d.Revision != want {
			t.Fatalf("%s enforced by %s, cohort says %s", who, d.Revision, want)
		}
		if d.Revision == cand.Revision {
			onCand++
			if d.Allow {
				t.Fatal("candidate denies public reads")
			}
		}
	}
	if onCand < 30 || onCand > 90 {
		t.Errorf("%d of 200 on a 30%% canary", onCand)
	}
	// Every request shadows the other side, and all of them disagree here.
	if len(sink.diverged) != 200 {
		t.Errorf("divergences %d, want 200", len(sink.diverged))
	}
}

func TestRouterLifecycle(t *testing.T) {
	e := engine(t)
	live := e.RuleSet()
	cand := candidateRuleSet(t)
	lib := map[string]*RuleSet{live.Revision: live, cand.Revision: cand}
	rt := Router{Engine: e, Lookup: func(_ context.Context, rev string) (*RuleSet, error) {
		if rs, ok := lib[rev]; ok {
			return rs, nil
		}
		return nil, fmt.Errorf("unknown %s", rev)
	}}
	spec := rollout.Spec{ID: "ro", Kind: rollout.KindRuleSet, Stable: live.Revision, Candidate: cand.Revision}
	ctx := context.Background()

	if err := rt.Route(ctx, spec, rollout.Traffic{Mirror: true}); err != nil {
		t.Fatal(err)
	}
	if rs, tr := e.Candidate(); rs != cand || !tr.Mirror {
		t.Fatal("candidate not staged")
	}
	if err := rt.Route(ctx, spec, rollout.Traffic{Weight: 100}); err != nil {
		t.Fatal(err)
	}
	if e.RuleSet() != cand {
		t.Fatal("promotion must make the candidate live")
	}
	if rs, _ := e.Candidate(); rs != nil {
		t.Fatal("promotion clears the candidate")
	}
	// Rolling back after promotion restores the stable ruleset.
	if err := rt.Route(ctx, spec, rollout.Traffic{}); err != nil {
		t.Fatal(err)
	}
	if e.RuleSet() != live {
		t.Fatal("rollback must restore stable")
	}
	bad := spec
	bad.Candidate = "rs-missing"
	if err := rt.Route(ctx, bad, rollout.Traffic{Weight: 5}); err == nil {
		t.Fatal("unknown candidate must fail")
	}
}

func TestEndToEndRulesRollout(t *testing.T) {
	e := engine(t)
	live := e.RuleSet()
	cand := candidateRuleSet(t)
	lib := map[string]*RuleSet{live.Revision: live, cand.Revision: cand}
	c := &rollout.Controller{Routers: map[rollout.Kind]rollout.Router{rollout.KindRuleSet: Router{Engine: e,
		Lookup: func(_ context.Context, rev string) (*RuleSet, error) { return lib[rev], nil }}}}
	r := &rollout.Rollout{Spec: rollout.Spec{ID: "ro", Kind: rollout.KindRuleSet, Target: "default",
		Stable: live.Revision, Candidate: cand.Revision, Strategy: rollout.Strategy{Steps: []rollout.Step{{Mirror: true}, {Weight: 50}}}}}
	for !r.Status.Phase.Terminal() {
		if _, err := c.Reconcile(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	if e.RuleSet() != cand {
		t.Fatal("rollout should end with the candidate live")
	}
}

func TestCanaryChosenCohort(t *testing.T) {
	e := engine(t)
	live := e.RuleSet()
	cand := candidateRuleSet(t)
	e.Stage("ro-rules", cand, rollout.Traffic{Stable: live.Revision, Cohorts: []rollout.Cohort{
		{Name: "staff", Attribute: "subject.id", Values: []string{"user-staff"}},
		{Name: "beta", Attribute: "context.org", Values: []string{"org-beta"}},
	}})
	ctx := context.Background()
	if d, _ := e.Evaluate(ctx, publicGet("user-staff")); d.Revision != cand.Revision {
		t.Fatalf("chosen subject on %s", d.Revision)
	}
	r := publicGet("user-9")
	r.Context = map[string]any{"org": "org-beta"}
	if d, _ := e.Evaluate(ctx, r); d.Revision != cand.Revision {
		t.Fatalf("chosen org on %s", d.Revision)
	}
	if d, _ := e.Evaluate(ctx, publicGet("user-9")); d.Revision != live.Revision {
		t.Fatalf("everyone else stays on live: %s", d.Revision)
	}
}
