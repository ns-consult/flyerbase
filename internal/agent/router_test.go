package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/rollout"
)

// twoRevisions is a stable writer and a candidate with a new prompt. The
// scripted model writes "hi" for the stable prompt and "hello" for the
// candidate's, so every write says which revision made it.
func twoRevisions(t *testing.T, fail func() error) (stable, candidate *Runtime, writes func() []recorded) {
	t.Helper()
	stable, _, writes = setup(t, fail)
	stable.Model.(direct).g.Providers["fake"] = &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		text := "hi"
		if strings.Contains(r.System, "warmly") {
			text = "hello"
		}
		if len(r.Messages) == 1 {
			return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 10, OutputTokens: 5},
				Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: "call-1", Name: "data_create",
					Input: json.RawMessage(`{"collection":"notes","data":{"text":"` + text + `"}}`)}}}, nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn, Usage: modelgw.Usage{InputTokens: 20, OutputTokens: 5},
			Content: []modelgw.Part{{Type: modelgw.Text, Text: "done"}}}, nil
	}}
	c := *stable
	a := *stable.Agent
	a.Spec.Prompt.Text = "Write a note for each event, warmly."
	c.Agent = &a
	if c.revision() == stable.revision() {
		t.Fatal("a new prompt must be a new revision")
	}
	return stable, &c, writes
}

func texts(rs []recorded) map[string]string {
	out := map[string]string{}
	for _, r := range rs {
		text, _ := r.Body["text"].(string)
		out[r.Cause] = text
	}
	return out
}

func spec(st, ca *Runtime) rollout.Spec {
	return rollout.Spec{ID: "writer-2", Kind: rollout.KindAgent, Target: "writer", Stable: st.revision(), Candidate: ca.revision()}
}

func TestRouterSplitsSessionsByPointer(t *testing.T) {
	st, ca, writes := twoRevisions(t, nil)
	r, err := NewRouter(st, ca)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sp := spec(st, ca)
	tr := rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 50}
	if err := r.Route(ctx, sp, tr); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for i := 0; i < 20; i++ {
		trg := trigger(t, 0)
		if _, err := r.Handle(ctx, trg); err != nil {
			t.Fatal(err)
		}
		want[trg.ID] = "hi"
		if tr.Pick(sp.ID, trg.ID) == sp.Candidate {
			want[trg.ID] = "hello"
		}
	}
	got := texts(writes())
	n := 0
	for id, w := range want {
		if got[id] != w {
			t.Errorf("session %s wrote %q, want %q", id, got[id], w)
		}
		if w == "hello" {
			n++
		}
	}
	if n == 0 || n == 20 {
		t.Fatalf("a 50%% split sent %d of 20 sessions to the candidate", n)
	}

	// Promotion: every new session runs the candidate.
	if err := r.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 100}); err != nil {
		t.Fatal(err)
	}
	trg := trigger(t, 0)
	if _, err := r.Handle(ctx, trg); err != nil {
		t.Fatal(err)
	}
	if texts(writes())[trg.ID] != "hello" {
		t.Fatal("after promotion the candidate is live")
	}
	if live, tr := r.current(); live != sp.Candidate || tr != nil {
		t.Fatalf("live %s, split %+v", live, tr)
	}
}

func TestRouterRefusesUnknownRevision(t *testing.T) {
	st, ca, _ := twoRevisions(t, nil)
	r, _ := NewRouter(st)
	sp := spec(st, ca)
	if err := r.Route(context.Background(), sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 10}); err == nil {
		t.Fatal("a replica without the candidate must refuse the pointer")
	}
	other := sp
	other.Target = "someone-else"
	if err := r.Route(context.Background(), other, rollout.Traffic{Stable: "x", Candidate: "y", Weight: 10}); err != nil {
		t.Fatalf("another agent's pointer is ignored: %v", err)
	}
}

func TestSessionStaysOnItsRevision(t *testing.T) {
	failing := true
	n := 0
	st, ca, writes := twoRevisions(t, func() error {
		n++
		if failing && n == 2 {
			return errors.New("provider down")
		}
		return nil
	})
	r, _ := NewRouter(st, ca)
	ctx := context.Background()
	sp := spec(st, ca)
	// Everything on the candidate; its session crashes after turn 0.
	_ = r.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 99})
	var trg *event.Event
	for trg == nil || (rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 99}).Pick(sp.ID, trg.ID) != sp.Candidate {
		trg = trigger(t, 0)
	}
	if _, err := r.Handle(ctx, trg); !errors.Is(err, ErrRetry) {
		t.Fatalf("want a retry, got %v", err)
	}
	// The rollout is set back to 1 percent, which would pick stable for
	// almost every session, and the trigger is redelivered.
	_ = r.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 1})
	failing = false
	ended, err := r.Handle(ctx, trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	if got := writes(); len(got) != 1 || texts(got)[trg.ID] != "hello" {
		t.Fatalf("the session must finish on the candidate, once: %+v", got)
	}
}

func TestMirrorShadowsTheCandidate(t *testing.T) {
	st, ca, writes := twoRevisions(t, nil)
	r, _ := NewRouter(st, ca)
	ctx := context.Background()
	sp := spec(st, ca)
	_ = r.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Mirror: true})
	trg := trigger(t, 0)
	ended, err := r.Handle(ctx, trg)
	if err != nil || ended.Outcome != Done {
		t.Fatalf("%+v %v", ended, err)
	}
	if got := writes(); len(got) != 1 || texts(got)[trg.ID] != "hi" {
		t.Fatalf("only the stable revision writes: %+v", got)
	}
	shadow := *ca
	shadow.Shadow = true
	s, err := shadow.load(ctx, trg)
	if err != nil || len(s.Steps) != 2 || s.Ended == nil || !s.Ended.Shadow {
		t.Fatalf("candidate shadow session: %+v %v", s, err)
	}
	// The live session of the same revision is unaffected by the shadow's end.
	live, _ := ca.load(ctx, trg)
	if live.Ended != nil || len(live.Steps) != 0 {
		t.Fatalf("shadow leaked into the live session: %+v", live)
	}
}

// In mirror mode each stable session is compared with the candidate's
// shadow as it happens, so a rollout can gate on the divergence rate.
func TestMirrorComparesShadowWrites(t *testing.T) {
	st, ca, _ := twoRevisions(t, nil)
	ctx := context.Background()
	var got []Comparison
	mirror := func(stable, candidate *Runtime) *Router {
		r, err := NewRouter(stable, candidate)
		if err != nil {
			t.Fatal(err)
		}
		r.OnCompare = func(c Comparison) { got = append(got, c) }
		sp := spec(stable, candidate)
		if err := r.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Mirror: true}); err != nil {
			t.Fatal(err)
		}
		return r
	}

	// The candidate's prompt writes "hello" where the stable one writes "hi".
	trg := trigger(t, 0)
	if _, err := mirror(st, ca).Handle(ctx, trg); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Diverged || got[0].Error != "" || got[0].Trigger != trg.ID ||
		got[0].Stable != st.revision() || got[0].Candidate != ca.revision() ||
		len(got[0].Diff) != 1 || !strings.Contains(got[0].Diff[0], "data.text: \"hi\" -> \"hello\"") {
		t.Fatalf("diverging candidate: %+v", got)
	}

	// A candidate that differs only in a way that changes no write agrees.
	same := *st
	a := *st.Agent
	a.Spec.Prompt.Text += " Be brief."
	same.Agent = &a
	got = nil
	if _, err := mirror(st, &same).Handle(ctx, trigger(t, 0)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Diverged || len(got[0].Diff) != 0 {
		t.Fatalf("agreeing candidate: %+v", got)
	}
	// A shadow that fails is counted, not hidden; the live session still ends.
	broken := same
	broken.Model = direct{g: st.Model.(direct).g, fail: func() error { return errors.New("model down") }}
	got = nil
	if ended, err := mirror(st, &broken).Handle(ctx, trigger(t, 0)); err != nil || ended.Outcome != Done {
		t.Fatalf("live session with a failing shadow: %+v %v", ended, err)
	}
	if len(got) != 1 || !got[0].Diverged || got[0].Error == "" {
		t.Fatalf("failing shadow: %+v", got)
	}
}

func TestReplayDiffsRevisions(t *testing.T) {
	st, ca, writes := twoRevisions(t, nil)
	ctx := context.Background()
	trgs := []*event.Event{trigger(t, 0), trigger(t, 0)}
	rep, err := Replay(ctx, st, ca, trgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(writes()) != 0 {
		t.Fatal("a replay writes nothing")
	}
	if len(rep.Cases) != 2 || rep.Different != 2 || rep.Same != 0 || rep.Failed != 0 {
		t.Fatalf("%+v", rep)
	}
	if d := rep.Cases[0].Diff; len(d) != 1 || d[0] != `write 0 data.text: "hi" -> "hello"` {
		t.Fatalf("diff: %q", d)
	}
	if rep.StableTokens != 80 || rep.CandidateTokens != 80 {
		t.Fatalf("tokens: %d %d", rep.StableTokens, rep.CandidateTokens)
	}
	md := rep.Markdown()
	if !strings.Contains(md, "2 triggers: 0 same, 2 different") {
		t.Fatal(md)
	}

	// Replaying a revision against itself finds no difference, and reads
	// the recorded shadow sessions back instead of calling the model.
	model := st.Model.(direct).g.Providers["fake"].(*modelgw.Script)
	calls := len(model.Calls)
	same, err := Replay(ctx, st, st, trgs)
	if err != nil || same.Same != 2 {
		t.Fatalf("%+v %v", same, err)
	}
	if len(model.Calls) != calls {
		t.Fatal("a repeated replay must not call the model")
	}
}

func TestFollowAppliesPointers(t *testing.T) {
	st, ca, _ := twoRevisions(t, nil)
	r, _ := NewRouter(st, ca)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kv, err := st.JS.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "ROLLOUTS"})
	if err != nil {
		t.Fatal(err)
	}
	sp := spec(st, ca)
	pr := rollout.PointerRouter{KV: kv}
	if err := pr.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 25}); err != nil {
		t.Fatal(err)
	}
	if err := follow(ctx, st.JS, "ROLLOUTS", r); err != nil {
		t.Fatal(err)
	}
	if _, tr := r.current(); tr == nil || tr.Weight != 25 {
		t.Fatalf("current pointer not applied: %+v", tr)
	}
	if err := pr.Route(ctx, sp, rollout.Traffic{Stable: sp.Stable, Candidate: sp.Candidate, Weight: 100}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if live, tr := r.current(); tr == nil && live == sp.Candidate {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("promotion pointer not applied")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
