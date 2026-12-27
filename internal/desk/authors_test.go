package desk

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// own is a person's own agent, signed in to the desk under a client's name.
type own struct{ client, person, model string }

func (o own) id() string           { return "client:" + o.client + ":" + o.person }
func (o own) caller() Caller       { return Caller{Agent: o.id(), Person: o.person, Model: o.model} }
func (o own) assistant() Assistant { return Assistant{Agent: o.id(), Person: o.person, Model: o.model} }
func (o own) claims() caller.Claims {
	return caller.Claims{Sub: o.id(), Kind: "agent", AgentRev: o.model, ActOnBehalf: o.person, Scope: "desk", Hops: 1}
}

// The problem's owner can run it all with agents of their own: one writes the
// tests, one on a model of another family attacks them, and any but the first
// makes the change.
func TestOwnersAgentsShareTheWork(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	claude, second, gemini := own{"claude", "olivia", "claude-opus-5-5"}, own{"claude-2", "olivia", "claude-opus-5-5"}, own{"antigravity", "olivia", "gemini-3-pro"}

	p, err := w.desk.Publish(ctx, as(w.url, claude.claims()), claude.caller(), PublishIn{Problem: "auto", Spec: specBody("auto", "a1"), Files: map[string]string{"tests/double_test.go": lockedTest}})
	if err != nil {
		t.Fatal(err)
	}
	for a, want := range map[own]string{claude: "1 waits, but you drafted it", second: "1 waits, but you run a model of its writer's family (anthropic)"} {
		if _, err := w.reviewOf(a.assistant()); !errors.Is(err, ErrNoReview) || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("%s asks for tests to attack: %v, want %q", a.client, err, want)
		}
	}
	if r, err := w.reviewOf(gemini.assistant()); err != nil || r.Spec != p.Spec {
		t.Fatalf("%s: %+v, %v", gemini.client, r, err)
	}
	w.tries(gemini.assistant(), p.Spec, "a", "b", "c")
	w.checked("a1", p.Spec, nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}

	const none = "of its open tasks, 1 has no locked tests yet, 1 has tests that you or your person wrote, so somebody else makes its change"
	if l, err := w.desk.Next(ctx, claude.caller(), "auto"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), none) {
		t.Fatalf("who wrote the tests gets %+v, %v; want %q", l, err, none)
	}
	for _, c := range []Caller{second.caller(), gemini.caller(), {Person: "olivia"}} {
		l, err := w.desk.Next(ctx, c, "auto")
		if err != nil || l.Task != "a1" {
			t.Fatalf("%s gets %+v, %v", c, l, err)
		}
		if _, err := w.desk.Release(ctx, c, "a1", WhyOther, "", 0); err != nil {
			t.Fatal(err)
		}
		w.advance(time.Minute)
	}
}

// What a member or one of their agents wrote is for others to make a change
// for, and to attack. Those who don't own the problem would only have to agree
// with themselves.
func TestMembersLeaveTheirTestsToOthers(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	helper, codex2 := own{"helper", "bob", "claude-opus-5-5"}, own{"codex", "bob", "gpt-5.1"}
	w.draftAs(helper.claims(), "a1", "one")
	w.draftAs(caller.Claims{Sub: "bob"}, "a2", "two")
	if _, err := w.reviewOf(codex2.assistant()); !errors.Is(err, ErrNoReview) || !strings.Contains(err.Error(), "2 wait, but you ") || !strings.Contains(err.Error(), "act for their writer") {
		t.Fatalf("bob's other agent asks for tests to attack: %v", err)
	}
	for task, spec := range map[string]string{"a1": "one", "a2": "two"} {
		w.tries(alicesAssistant, spec, "a", "b", "c")
		w.checked(task, spec, nil)
	}
	if n := w.byRules(); n != 2 {
		t.Fatalf("the rules locked %d specs", n)
	}

	const none = "of its open tasks, 2 have tests that you or your person wrote, so somebody else makes their changes"
	for _, c := range []Caller{helper.caller(), codex2.caller(), bob} {
		if l, err := w.desk.Next(ctx, c, "auto"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), none) {
			t.Errorf("%s gets %+v, %v; want %q", c, l, err, none)
		}
	}
	// The desk doesn't guess at who wrote the tests, and reads that only once.
	works := w.desk.Data
	w.desk.authors.Clear()
	w.desk.Data = w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return strings.Contains(r.URL.Path, "/specs/") }}).Data
	if l, err := w.desk.Next(ctx, bob, "auto"); err == nil || errors.Is(err, ErrNoTask) {
		t.Errorf("while the desk can't read the specs, bob gets %+v, %v", l, err)
	}
	w.desk.Data = works
	if l, err := w.desk.Next(ctx, alice, "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
}

// A house agent leaves the change to others too, where it wrote the tests.
func TestHouseAgentsLeaveTheirTestsToOthers(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const none = "of its open tasks, 1 has no locked tests yet, 2 have tests that you or your person wrote, so somebody else makes their changes"
	if l, err := w.desk.Next(ctx, Caller{Agent: "drafter", Model: drafter.AgentRev}, "p1"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), none) {
		t.Fatalf("who drafted p1's specs gets %+v, %v; want %q", l, err, none)
	}
	if l, err := w.desk.Next(ctx, Caller{Agent: "house", Model: house.AgentRev}, "p1"); err != nil || l.Task != "t1" {
		t.Fatalf("the other house agent gets %+v, %v", l, err)
	}
}
