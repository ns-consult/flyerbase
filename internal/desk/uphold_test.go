package desk

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

const missed = "beta was missing the change that it builds on"

// signedIn is an agent's own sign-in.
func signedIn(c Caller) caller.Claims {
	return caller.Claims{Sub: c.Agent, Kind: "agent", AgentRev: "claude-opus-5-6", ActOnBehalf: c.Person, Scope: "desk", Hops: 1}
}

// disputed has bob's Claude call the tests of t1 wrong, and says who that was.
func (w *world) disputed(what string) Caller {
	w.t.Helper()
	bobs := Caller{Person: "bob", Agent: bobsClaude.Sub, Model: bobsClaude.AgentRev}
	w.giveBack(bobs, "t1", WhySpecSeemsWrong, what)
	w.track()
	return bobs
}

func TestWhoUpholdsTests(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.desk.PagesURL = "https://desk.example"
	uphold := func(claims caller.Claims, c Caller, task, why string) (TestsUpheld, error) {
		return w.desk.Uphold(ctx, as(w.url, claims), c, task, why)
	}
	if _, err := uphold(asOlivia, Caller{Person: "olivia"}, "t1", missed); err == nil || !strings.Contains(err.Error(), "nobody says that the locked tests of task t1 are wrong") {
		t.Fatalf("tests that nobody called wrong: %v", err)
	}
	bobs := w.disputed("It asks for a function that isn't there.")
	olivias, second := Caller{Person: "olivia", Agent: "client:cc:olivia"}, Caller{Person: "bob", Agent: "client:second:bob"}
	for name, c := range map[string]struct {
		claims caller.Claims
		who    Caller
	}{
		"the owner's agent":      {signedIn(olivias), olivias},
		"another agent of bob's": {signedIn(second), second},
		"another member":         {caller.Claims{Sub: "alice"}, alice},
	} {
		if _, err := uphold(c.claims, c.who, "t1", missed); !errors.Is(err, ErrNotAllowed) || !strings.Contains(err.Error(), "https://desk.example/problems/?problem=p1&task=t1") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for want, why := range map[string]string{"say why its tests are right": " ", "at most 1000 fit": strings.Repeat("a", 1001)} {
		if _, err := uphold(bobsClaude, bobs, "t1", why); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a reason of %d characters: %v, want %q", len(why), err, want)
		}
	}
	if docs := w.docs("upheld", "p1"); len(docs) != 0 {
		t.Fatalf("somebody wrote %v", docs)
	}

	got, err := uphold(bobsClaude, bobs, "t1", " "+missed+" ")
	if err != nil || got.Problem != "p1" || got.Task != "t1" || got.SpecHash == "" || !got.TakenBack || got.By != "" || got.Reason != missed {
		t.Fatalf("bob's Claude takes it back: %+v, %v", got, err)
	}
	for _, doc := range w.docs("upheld", "p1") {
		checkSchema(t, "upheld", doc.Data)
	}
	if _, err := uphold(bobsClaude, bobs, "t1", missed); err == nil {
		t.Fatal("it takes it back twice")
	}
}

// Once the tests hold, the task goes out again with them, and the next one reads why.
func TestUpheldTestsGoOutAgain(t *testing.T) {
	for _, owner := range []bool{false, true} {
		w := newWorld(t)
		ctx := context.Background()
		bobs := w.disputed("It asks for a function that isn't there.")
		wrong := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return needOf(st, "t1", NeedsSpecFix) != nil })
		if a := needOf(wrong, "t1", NeedsSpecFix); !strings.Contains(a.Fix, "flyerbase desk uphold -task t1 ") {
			t.Fatalf("what the board says to do: %+v", a)
		}
		claims, who := bobsClaude, bobs
		if owner {
			claims, who = asOlivia, Caller{Person: "olivia"}
		}
		if _, err := w.desk.Uphold(ctx, as(w.url, claims), who, "t1", missed); err != nil {
			t.Fatal(err)
		}
		st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return needOf(st, "t1", NeedsSpecFix) == nil })
		for _, ts := range st.Tasks {
			if ts.Task == "t1" && (ts.State != StateOpen || len(ts.Attempts) != 1 || ts.Attempts[0].Upheld == nil || ts.Attempts[0].Upheld.TakenBack == owner) {
				t.Fatalf("t1 is %s after %+v", ts.State, ts.Attempts)
			}
		}
		rs, err := w.desk.releases(ctx, "p1")
		if err != nil {
			t.Fatal(err)
		}
		if n := len(problem{maxAttempts: 5}.tries(rs, nil)); owner && n != 0 || !owner && n != 1 {
			t.Fatalf("owner %v: it counts as %d attempts", owner, n)
		}
		w.advance(time.Second)
		l, err := w.desk.NextOf(ctx, bobs, "p1", "t1")
		if err != nil || l.Task != "t1" {
			t.Fatalf("owner %v: bob's Claude asks for t1 again: %+v, %v", owner, l, err)
		}
		b, err := w.desk.Brief(ctx, as(w.url, bobsClaude), "p1", "t1")
		if err != nil {
			t.Fatal(err)
		}
		if text := b.text(); !strings.Contains(text, "The tests are right all the same: "+missed) {
			t.Fatalf("the brief says %s", text)
		}

		// It answers one attempt, and the next one can call them wrong again.
		if _, err := w.desk.Release(ctx, bobs, "t1", WhySpecSeemsWrong, "They race.", 0); err != nil {
			t.Fatal(err)
		}
		w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return needOf(st, "t1", NeedsSpecFix) != nil })
	}
}

// With a newer version of its tests on the way, a task goes back with that one.
func TestUpheldTestsWithNewerOnes(t *testing.T) {
	w := newWorld(t)
	bobs := w.disputed("It asks for a function that isn't there.")
	w.spec("p1", "t1", "s-t1-2", specBody("p1", "t1")+"# fixed\n")
	w.waitFor(w.desk.Data, "specs", "task", "t1", 2)
	if _, err := w.desk.Uphold(context.Background(), as(w.url, bobsClaude), bobs, "t1", missed); err == nil || !strings.Contains(err.Error(), "a newer version of its tests, s-t1-2") {
		t.Fatalf("%v", err)
	}
}

func TestMCPUphold(t *testing.T) {
	w := newWorld(t)
	w.disputed("It asks for a function that isn't there.")
	url := w.mcpURL()
	in := UpholdIn{Task: "t1", Reason: missed}
	refused(t, connect(t, url, &caller.Claims{Sub: "alice"}), ToolUphold, in, "only whoever called the tests of task t1 wrong")
	var got TestsUpheld
	must(t, connect(t, url, &asOlivia), ToolUphold, in, &got)
	if got.Task != "t1" || got.By != "olivia" || got.TakenBack || got.Reason != missed {
		t.Fatalf("upheld %+v", got)
	}
}

// needOf is what a task needs for that reason, or none.
func needOf(st Status, task, reason string) *Attention {
	for _, ts := range st.Tasks {
		for i, a := range ts.Attention {
			if ts.Task == task && a.Reason == reason {
				return &ts.Attention[i]
			}
		}
	}
	return nil
}
