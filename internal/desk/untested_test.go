package desk

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// A service sets a board up for a team, and its items go out as soon as they are added:
// no tests, no locks, no repository on GitHub.
func TestUntested(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	service := caller.Claims{Sub: "boards", Kind: "workload", Roles: []string{"desk", "checker", "boards"}}
	w.desk.Data.Auth = as(w.url, service).Auth
	setup := Setup{Problem: "app", Title: "Shop", Owner: "olivia", People: []string{"olivia", "alice"}}
	for range 2 {
		if err := w.desk.SetUp(ctx, setup); err != nil {
			t.Fatal(err)
		}
	}
	checkSchema(t, "problems", w.get("problems/app"))
	agent := func(name, person string) (Client, Caller) {
		id := "client:" + name + ":" + person
		return as(w.url, caller.Claims{Sub: id, Kind: "agent", AgentRev: "undeclared", ActOnBehalf: person, Scope: "desk problems:plan", Hops: 1}), Caller{Person: person, Agent: id, Model: "undeclared"}
	}
	heronAs, heron := agent("claude-1", "olivia")
	wrenAs, wren := agent("claude-2", "olivia")
	add := func(title, wants string) string {
		t.Helper()
		w.advance(time.Second) // the older one goes out first
		a, err := w.desk.Add(ctx, heronAs, heron, "app", "", problems.Item{Title: title, Wants: wants})
		if err != nil {
			t.Fatal(err)
		}
		return a.Task
	}
	one, two := add("Sell shoes", "A page with shoes."), add("Sell hats", "A page with hats.")
	st := func() Status {
		t.Helper()
		s, err := w.desk.Status(ctx, heronAs, heron, "app")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := st(); !s.Untested || s.Counts[StateOpen] != 2 || s.NeedYou != 0 || len(s.Tasks[0].Attention) != 0 {
		t.Fatalf("the board: %s", mustJSON(t, s))
	}

	// Two agents of one person work at once, each on its own.
	next := func(c Caller) Lease {
		t.Helper()
		l, err := w.desk.Next(ctx, c, "app")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l1, l2 := next(heron), next(wren)
	if l1.Task != one || l2.Task != two || l1.SpecHash != sum("A page with shoes.") {
		t.Fatalf("%+v, %+v", l1, l2)
	}
	b, err := w.desk.Brief(ctx, heronAs, "app", one)
	if err != nil || !strings.Contains(b.Render(), "A page with shoes.") || strings.Contains(b.Render(), "Locked test") {
		t.Fatalf("%v: %s", err, b.Render())
	}
	// Nobody writes tests for it.
	if _, err := w.desk.WriteNext(ctx, Caller{Person: "alice"}, "app", ""); !errors.Is(err, ErrNoItem) {
		t.Fatalf("an item to write tests for: %v", err)
	}

	// One is done. Another one's item isn't an agent's to finish.
	land := Landing{Task: one, Base: strings.Repeat("a", 40), Commit: strings.Repeat("b", 40), Diff: "--- a\n+++ b\n", Note: "There it is.", Tokens: 500}
	if err := w.desk.Land(ctx, wrenAs, wren, land); !errors.Is(err, ErrNotHolder) {
		t.Fatalf("somebody else's item: %v", err)
	}
	if err := w.desk.Land(ctx, heronAs, heron, land); err != nil {
		t.Fatal(err)
	}
	ts := taskIn(t, st(), one)
	if ts.State != StateMerged || len(ts.Attempts) != 1 || !ts.Attempts[0].Verified || ts.Attempts[0].Note != "There it is." || ts.Tokens != 500 || len(ts.Attention) != 0 {
		t.Fatalf("done: %s", mustJSON(t, ts))
	}
	checkSchema(t, "handins", w.get("handins/"+ts.Attempts[0].Handin))
	checkSchema(t, "verdicts", w.get("verdicts/"+ts.Attempts[0].Handin))
	// The other one goes back, and says why.
	if _, err := w.desk.Release(ctx, wren, two, WhySpecSeemsWrong, "Which hats?", 0); err != nil {
		t.Fatal(err)
	}
	if ts := taskIn(t, st(), two); len(ts.Attention) != 1 || ts.Attention[0].Turn != "" || strings.Contains(ts.Attention[0].Fix, "lock") {
		t.Fatalf("given back: %s", mustJSON(t, ts))
	}

	// Who left sees nothing, and a problem with tests isn't finished this way.
	aliceAs, alices := agent("claude-1", "alice")
	if _, err := w.desk.Status(ctx, aliceAs, alices, "app"); err != nil {
		t.Fatal(err)
	}
	setup.People = []string{"olivia"}
	if err := w.desk.SetUp(ctx, setup); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.Status(ctx, aliceAs, alices, "app"); err == nil {
		t.Fatal("somebody who left the team still reads its board")
	}
	l, err := w.desk.Next(ctx, bob, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.desk.Land(ctx, as(w.url, asBob), bob, Landing{Task: l.Task}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("without its tests: %v", err)
	}
}

// Once a service has the work collect on a branch, the board says what waits for a
// release, what is out, and what came back.
func TestUntestedReleases(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.desk.Data.Auth = as(w.url, caller.Claims{Sub: "boards", Kind: "workload", Roles: []string{"desk", "checker", "boards"}}).Auth
	if err := w.desk.SetUp(ctx, Setup{Problem: "app", Title: "Shop", Owner: "olivia", People: []string{"olivia"}}); err != nil {
		t.Fatal(err)
	}
	id := "client:claude-1:olivia"
	mine, me := as(w.url, caller.Claims{Sub: id, Kind: "agent", AgentRev: "undeclared", ActOnBehalf: "olivia", Scope: "desk problems:plan", Hops: 1}), Caller{Person: "olivia", Agent: id, Model: "undeclared"}
	owner, olivia := as(w.url, caller.Claims{Sub: "olivia", Kind: "user"}), Caller{Person: "olivia"}
	c := func(x string) string { return strings.Repeat(x, 40) }
	build := func(title, head string) string {
		t.Helper()
		w.advance(time.Second)
		a, err := w.desk.Add(ctx, mine, me, "app", "", problems.Item{Title: title, Wants: title})
		if err == nil {
			_, err = w.desk.Next(ctx, me, "app")
		}
		if err == nil {
			err = w.desk.Land(ctx, mine, me, Landing{Task: a.Task, Commit: head})
		}
		if err != nil {
			t.Fatal(err)
		}
		return a.Task
	}
	stand := func(beta, main string, has ...string) {
		t.Helper()
		w.advance(time.Second)
		for range 2 {
			if err := w.desk.Stand(ctx, "app", Stand{Beta: beta, Main: main, At: w.desk.now(), Has: func(context.Context, []string) (map[string]bool, error) {
				in := map[string]bool{}
				for _, h := range has {
					in[h] = true
				}
				return in, nil
			}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	changes := func(want ...string) Changes {
		t.Helper()
		ch, err := w.desk.Changes(ctx, owner, olivia, "app")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, x := range ch.Changes {
			if got = append(got, x.Task); !x.OnBranch {
				t.Errorf("%s isn't on the branch", x.Task)
			}
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("waiting are %v, not %v", got, want)
		}
		return ch
	}

	early, plain := build("Sell shoes", c("a")), build("Think about it", "")
	if err := w.desk.Stand(ctx, "app", Stand{}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("without a branch: %v", err)
	}
	for range 2 {
		if err := w.desk.Collect(ctx, "app", "beta"); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.desk.Collect(ctx, "p1", "beta"); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("a problem with tests: %v", err)
	}
	stand(c("a"), c("a"), c("a"))
	changes()

	hats, socks := build("Sell hats", c("b")), build("Sell socks", c("c"))
	stand(c("c"), c("a"), c("a"))
	changes(hats, socks)
	st, err := w.desk.Status(ctx, owner, olivia, "app")
	if err != nil {
		t.Fatal(err)
	}
	if ts := taskIn(t, st, hats); ts.State != StateMerged || ts.Released != nil || taskIn(t, st, plain).Released == nil {
		t.Fatalf("%s", mustJSON(t, st.Tasks))
	}
	if len(st.Attention) != 1 || st.Attention[0].Reason != NeedsRelease || strings.Contains(st.Attention[0].Fix, "flyerbase desk") || strings.Contains(st.Attention[0].Detail, "main branch") {
		t.Fatalf("%s", mustJSON(t, st.Attention))
	}

	// A release takes both, and an earlier one that is put back gives them back.
	stand(c("c"), c("d"), c("a"), c("b"), c("c"))
	if ch := changes(); ch.Last == nil || ch.Last.Commit != c("d") || len(ch.Last.Tasks) != 2 {
		t.Fatalf("%s", mustJSON(t, ch))
	}
	stand(c("c"), c("e"), c("a"), c("b"))
	if ch := changes(socks); ch.Changes[0].TakenBack == nil || ch.Changes[0].TakenBack.Commit != c("e") {
		t.Fatalf("%s", mustJSON(t, ch))
	}
	// Sent back by a person, it is an item to do again, and nothing waits.
	if _, err := w.desk.Reject(ctx, owner, "olivia", "app", changes(socks).Changes[0].Handin, "They are inside out."); err != nil {
		t.Fatal(err)
	}
	changes()
	if st, err = w.desk.Status(ctx, owner, olivia, "app"); err != nil || taskIn(t, st, socks).State != StateOpen || taskIn(t, st, early).Released == nil {
		t.Fatalf("%v %s", err, mustJSON(t, st.Tasks))
	}
	b, err := w.desk.Brief(ctx, mine, "app", socks)
	if err != nil || !strings.Contains(b.Render(), "They are inside out.") {
		t.Fatalf("%v: %s", err, b.Render())
	}
	if _, err := w.desk.Next(ctx, me, "app"); err != nil {
		t.Fatal(err)
	}
	if err := w.desk.Land(ctx, mine, me, Landing{Task: socks, Commit: c("f")}); err != nil {
		t.Fatal(err)
	}
	stand(c("f"), c("e"), c("a"), c("b"))
	changes(socks)
}

// Another agent reviews each change, also one of the same person's on a model that nobody
// named, and never its own.
func TestUntestedReviews(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.desk.Data.Auth = as(w.url, caller.Claims{Sub: "boards", Kind: "workload", Roles: []string{"desk", "checker", "boards"}}).Auth
	if err := w.desk.SetUp(ctx, Setup{Problem: "app", Title: "Shop", Owner: "olivia", People: []string{"olivia"}}); err != nil {
		t.Fatal(err)
	}
	if err := w.desk.Collect(ctx, "app", "beta"); err != nil {
		t.Fatal(err)
	}
	agent := func(name string) (Client, Assistant) {
		id := "client:" + name + ":olivia"
		return as(w.url, caller.Claims{Sub: id, Kind: "agent", AgentRev: "undeclared", ActOnBehalf: "olivia", Scope: "desk problems:plan", Hops: 1}), Assistant{Person: "olivia", Agent: id, Model: "undeclared"}
	}
	heronAs, heron := agent("claude-1")
	wrenAs, wren := agent("claude-2")
	owner, olivia := as(w.url, caller.Claims{Sub: "olivia", Kind: "user"}), Caller{Person: "olivia"}
	a, err := w.desk.Add(ctx, heronAs, heron.caller(), "app", "", problems.Item{Title: "Sell shoes", Wants: "A page with shoes."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.Next(ctx, heron.caller(), "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.ReadNext(ctx, wrenAs, wren, "app"); !errors.Is(err, ErrNoChange) {
		t.Fatalf("nothing is done yet: %v", err)
	}
	if err := w.desk.Land(ctx, heronAs, heron.caller(), Landing{Task: a.Task, Base: strings.Repeat("a", 40), Commit: strings.Repeat("b", 40), Diff: "--- a\n+++ b\n+shoes\n", Note: "Shoes are there.",
		Checks: []string{"code", "keys"}, Places: []problems.Place{{Kind: "rules", Path: "rules/app.cedar", Line: 3, Why: "A rule is new"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.desk.ReadNext(ctx, heronAs, heron, "app"); !errors.Is(err, ErrNoChange) {
		t.Fatalf("its own: %v", err)
	}
	r, err := w.desk.ReadNext(ctx, wrenAs, wren, "app")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"A page with shoes.", "Shoes are there.", "+shoes", "rules/app.cedar:3: A rule is new", r.Handin} {
		if !strings.Contains(r.Render(), want) {
			t.Errorf("no %q in\n%s", want, r.Render())
		}
	}
	if strings.Contains(r.Render(), "ocked test") {
		t.Errorf("it has no tests:\n%s", r.Render())
	}
	checkSchema(t, "verdicts", w.get("verdicts/"+r.Handin))
	if _, err := w.desk.Read(ctx, heron, "app", r.Handin, Found{Says: "I did well."}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("its own: %v", err)
	}
	if _, err := w.desk.Read(ctx, wren, "app", r.Handin, Found{Says: "No.", Objects: true, Spec: "x"}); err == nil {
		t.Fatal("a test where there are none")
	}
	if _, err := w.desk.Read(ctx, wren, "app", r.Handin, Found{Says: "An empty list says nothing.", Objects: true}); err != nil {
		t.Fatal(err)
	}
	for _, doc := range w.docs("readings", "app") {
		checkSchema(t, "readings", doc.Data)
	}
	ch, err := w.desk.Changes(ctx, owner, olivia, "app")
	if err != nil {
		t.Fatal(err)
	}
	if !ch.GetsRead || len(ch.Changes) != 1 {
		t.Fatalf("%s", mustJSON(t, ch))
	}
	if c := ch.Changes[0]; len(c.Checks) != 2 || len(c.ReadFirst) != 1 || len(c.Readings) != 1 || !c.Readings[0].Objects || c.By.Agent != heron.Agent {
		t.Fatalf("%s", mustJSON(t, c))
	}
	// Sent back and done again, it is a new change to review.
	if _, err := w.desk.Reject(ctx, owner, "olivia", "app", r.Handin, "Say that there is nothing yet."); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Minute) // an attempt is named by when it began
	if _, err := w.desk.Next(ctx, heron.caller(), "app"); err != nil {
		t.Fatal(err)
	}
	if err := w.desk.Land(ctx, heronAs, heron.caller(), Landing{Task: a.Task, Note: "It says so now."}); err != nil {
		t.Fatal(err)
	}
	again, err := w.desk.ReadNext(ctx, wrenAs, wren, "app")
	if err != nil || again.Handin == r.Handin || !strings.Contains(again.Render(), "Say that there is nothing yet.") || !strings.Contains(again.Render(), "changed no file") {
		t.Fatalf("%v: %s", err, again.Render())
	}
}
