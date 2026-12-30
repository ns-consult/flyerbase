package desk

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

const letsAGuestIn = "Lets in: a guest gets 14 for 7."

// lettingIn is a change of problem auto, whose work collects on beta, with a test
// brought by olivia's agent. It answers with the hand-in and the test's version, which
// the checker is yet to run.
func (w *world) lettingIn(says string) (handin, spec string) {
	w.t.Helper()
	w.write(olivia, update("problems/auto", map[string]any{"branch": "beta"}))
	w.closed("a0", "a2")
	w.locked("a1", "one")
	handin = w.finished(alicesOpus.claims(), alicesOpus.caller(), "a1", seventh)
	f := objecting("a1", "one", "TestSeven")
	f.Says = says
	return handin, w.founds(oliviasGemini.assistant(), handin, f).Test.Spec
}

func (w *world) autos(c caller.Claims, person string) Changes {
	w.t.Helper()
	is, err := w.desk.Changes(context.Background(), as(w.url, c), Caller{Person: person}, "auto")
	if err != nil {
		w.t.Fatal(err)
	}
	return is
}

// lists wants a1 among the changes that go on, or among those that wait.
func (w *world) lists(when string, on bool) Changes {
	w.t.Helper()
	is := w.autos(asOlivia, "olivia")
	if goes, waits := tasksOf(is.Changes) == "a1", tasksOf(is.Waiting) == "a1"; goes != on || waits == on {
		w.t.Fatalf("%s: %s go on and %s wait, want a1 to go on: %t", when, mustJSON(w.t, is.Changes), mustJSON(w.t, is.Waiting), on)
	}
	return is
}

func (w *world) letOnAuto(seen ...Seen) (Admissions, error) {
	w.t.Helper()
	return w.desk.Admit(context.Background(), as(w.url, asOlivia), "olivia", "auto", seen)
}

// A change that a test shows to let something through waits from the moment that the
// checker has seen it, and a second agent has the first word on it.
func TestFaultWaits(t *testing.T) {
	w := itemWorld(t)
	id, spec := w.lettingIn(letsAGuestIn)
	w.lists("before the checker has run the test", true)
	card := w.triedOn("a1", spec, nil)

	is := w.lists("once the test has shown it", false)
	c := is.Waiting[0]
	if h := c.Hold; h == nil || h.Maker != "" || h.Fault == nil || h.Fault.Handin != id || h.Fault.Card != card || h.Fault.Says != letsAGuestIn ||
		h.Fault.Agent != oliviasGemini.assistant().Agent || h.Fault.Detail == "" || !is.CanAdmit || !c.Readings[0].LetsIn {
		t.Fatalf("it waits as %s", mustJSON(t, c))
	}
	a1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1")
	if a1.State != StateVerified || reasons(a1) != NeedsFaultWeighed || a1.Attention[0].Turn != TurnJudge || a1.Attention[0].Pull != seventh ||
		!strings.Contains(a1.Attention[0].Detail, letsAGuestIn) || !strings.Contains(a1.Attention[0].Fix, "flyerbase desk admit -problem auto a1") {
		t.Fatalf("a1 needs %s", mustJSON(t, a1))
	}
	w.advance(FaultWithin + time.Minute)
	if a1 = taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1"); a1.Attention[0].Turn != "" {
		t.Fatalf("after an hour it is still the agents' turn: %s", mustJSON(t, a1.Attention))
	}
	// It doesn't pass for a newcomer's code that nobody has looked at.
	if text := w.toJudge(codex, spec, 1).Render(); strings.Contains(text, onlyRead) {
		t.Fatalf("whoever judges it is told\n%s", text)
	}
}

// It ends with a second agent's word, whichever that is.
func TestFaultWeighedByAnAgent(t *testing.T) {
	for name, agrees := range map[string]bool{"agrees": true, "doesn't": false} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			_, spec := w.lettingIn("lets IN: anybody.")
			w.triedOn("a1", spec, nil)
			w.lists("shown", false)
			w.advance(time.Minute)
			if out := w.judges(codex, spec, Judged{Agrees: agrees, Says: "By the task's words."}); out.SentBack != agrees {
				t.Fatalf("sent back: %t", out.SentBack)
			}
			if !agrees {
				w.lists("after a no", true)
			} else if is := w.autos(asOlivia, "olivia"); len(is.Changes)+len(is.Waiting) != 0 {
				t.Fatalf("after a yes the list is %s", mustJSON(t, is))
			}
		})
	}
}

// One that is on the branch already comes off its list, and one that is released stays.
func TestFaultOnTheBranch(t *testing.T) {
	w := itemWorld(t)
	id, spec := w.lettingIn(letsAGuestIn)
	w.write(checkerClaims, merged("a1"))
	w.holds(BranchChange{Task: "a1", Handin: id, Head: passedHead})
	w.lists("on the branch, before the test", true)
	w.triedOn("a1", spec, nil)
	w.lists("on the branch", false)
	if a1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1"); a1.State != StateMerged || reasons(a1) != NeedsFaultWeighed || a1.Hold == nil {
		t.Fatalf("a1 is %s", mustJSON(t, a1))
	}
	w.write(checkerClaims, released("a1", commitOf("c1"), w.now()))
	if a1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil), "a1"); a1.Hold != nil || len(a1.Attention) > 0 {
		t.Fatalf("released, a1 is %s", mustJSON(t, a1))
	}
}

// What an agent only says, or shows of another kind, stops nothing.
func TestOtherFaultsStopNothing(t *testing.T) {
	for name, says := range map[string]string{"another kind": "It is wrong for 7.", "the words come later": "A guest: this lets in: everybody."} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			_, spec := w.lettingIn(says)
			w.triedOn("a1", spec, nil)
			w.lists("shown", true)
		})
	}
	t.Run("no branch", func(t *testing.T) {
		w := itemWorld(t)
		_, spec := w.lettingIn(letsAGuestIn)
		w.write(olivia, update("problems/auto", map[string]any{"branch": ""}))
		w.triedOn("a1", spec, nil)
		w.lists("shown", true)
	})
}

// The owner's yes is for what was shown by then. No agent weighs that any more, and
// something new makes the change wait again.
func TestFaultLetOn(t *testing.T) {
	w := itemWorld(t)
	id, spec := w.lettingIn(letsAGuestIn)
	early := w.lists("before the checker", true)
	if _, err := w.letOnAuto(seenOf(early.Changes...)...); err == nil || !strings.Contains(err.Error(), "doesn't wait for your yes") {
		t.Fatalf("let on what doesn't wait: %v", err)
	}
	card := w.triedOn("a1", spec, nil)
	c := w.lists("shown", false).Waiting[0]
	if _, err := w.desk.Admit(context.Background(), as(w.url, asBob), "bob", "auto", seenOf(c)); err == nil {
		t.Fatal("bob let it on")
	}
	if _, err := w.letOnAuto(Seen{Handin: id, View: early.Changes[0].View}); err == nil || !strings.Contains(err.Error(), "something new to see") {
		t.Fatalf("let on without seeing the test's result: %v", err)
	}
	got, err := w.letOnAuto(seenOf(c)...)
	if err != nil || len(got.Changes) != 1 || got.Changes[0].Handin != id {
		t.Fatalf("let on %s, %v", mustJSON(t, got), err)
	}
	doc := w.get("admissions/" + id + "-" + card)
	checkSchema(t, "admissions", doc)
	is := w.lists("after the yes", true)
	if a := is.Changes[0].Admitted; a == nil || a.By != "olivia" {
		t.Fatalf("the list doesn't say who let it on: %s", mustJSON(t, is.Changes))
	}
	w.noObjection(codex, "no change that waits for a release fails tests that an agent brought against it")
}

// A member's change needs one yes for both, and an earlier yes doesn't cover a fault.
func TestFaultOfAMembersChange(t *testing.T) {
	for name, early := range map[string]bool{"one yes for both": false, "a yes from before": true} {
		t.Run(name, func(t *testing.T) {
			w := itemWorld(t)
			id, spec := w.lettingIn(letsAGuestIn)
			w.write(olivia, update("problems/auto", map[string]any{"holdMembers": true}))
			c := w.lists("alice's", false).Waiting[0]
			if c.Hold.Maker != "alice" || c.Hold.Fault != nil {
				t.Fatalf("it waits as %s", mustJSON(t, c.Hold))
			}
			if early {
				if _, err := w.letOnAuto(seenOf(c)...); err != nil {
					t.Fatal(err)
				}
				w.lists("after the first yes", true)
			}
			w.triedOn("a1", spec, nil)
			c = w.lists("shown", false).Waiting[0]
			if c.Hold.Fault == nil || (c.Hold.Maker == "") != early {
				t.Fatalf("it waits as %s", mustJSON(t, c.Hold))
			}
			if _, err := w.letOnAuto(seenOf(c)...); err != nil {
				t.Fatal(err)
			}
			w.lists("after the yes", true)
			if n := len(w.docs("admissions", "auto")); n != 2 {
				t.Fatalf("%d yeses for %s", n, id)
			}
		})
	}
}
