package erasure

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Sessions with any event on behalf of u1 lose every event; other
// sessions and usage events stay.
func TestEraseAgentSessions(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	e := &Eraser{JS: js, Scope: scope}
	if n, err := e.EraseAgentSessions(ctx, "u1"); err != nil || n != 0 {
		t.Fatalf("no agents stream: %d %v", n, err)
	}
	name := subject.EnvStream(scope.Project, scope.Env, "AGENTS")
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name,
		Subjects: []string{subject.Root + "." + scope.Project + "." + scope.Env + ".agent.>"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := e.EraseAgentSessions(ctx, "u1"); err != nil || n != 0 {
		t.Fatalf("empty stream: %d %v", n, err)
	}
	sess := func(agent, id string) string { return subject.AgentSession(scope.Project, scope.Env, agent, id) }
	pub := func(subj, obo, step string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"type": "step", "onbehalfof": obo, "data": map[string]string{"text": step}})
		if _, err := js.Publish(ctx, subj, b); err != nil {
			t.Fatal(err)
		}
	}
	pub(sess("triage", "s1"), "", "trigger for u1, before delegation")
	pub(sess("triage", "s1"), "u1", "u1's flyer")
	pub(sess("checker", "s2"), "u1", "u1's other flyer")
	pub(sess("triage", "s3"), "u2", "u2's flyer")
	pub(sess("triage", "s4"), "", "self mode")
	usage := subject.AgentUsage(scope.Project, scope.Env, "triage")
	pub(usage, "u1", "120 tokens")
	pub(sess("triage", "s3"), "u2", "u2 again")

	n, err := e.EraseAgentSessions(ctx, "u1")
	if err != nil || n != 2 {
		t.Fatalf("erased %d sessions, want 2: %v", n, err)
	}
	s, _ := js.Stream(ctx, name)
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(">"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]uint64{sess("triage", "s3"): 2, sess("triage", "s4"): 1, usage: 1}
	if len(info.State.Subjects) != len(want) {
		t.Errorf("left %v, want %v", info.State.Subjects, want)
	}
	for subj, c := range want {
		if info.State.Subjects[subj] != c {
			t.Errorf("%s: %d messages, want %d", subj, info.State.Subjects[subj], c)
		}
	}
	if n, err := e.EraseAgentSessions(ctx, "u1"); err != nil || n != 0 {
		t.Errorf("again: %d %v", n, err)
	}
}
