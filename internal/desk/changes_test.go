package desk

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// commitOf makes up a commit's id.
func commitOf(two string) string { return strings.Repeat(two, 20) }

// collects has olivia name a branch that work on p1 collects on.
func (w *world) collects() {
	w.t.Helper()
	w.write(olivia, update("problems/p1", map[string]any{"branch": "beta"}))
}

// onBeta has the checker write down what p1's branch holds, and what else it
// changes for that.
func (w *world) onBeta(commit string, changes []BranchChange, also ...dataapi.BatchWrite) {
	w.t.Helper()
	ctx, d := context.Background(), &Desk{Data: as(w.url, checkerClaims)}
	was, err := d.LastBranch(ctx, "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	if err := d.WriteBranch(ctx, was, Branch{Problem: "p1", Branch: "beta", Commit: commit, Into: commitOf("e0"),
		Changes: append([]BranchChange{}, changes...), Releases: w.releases, At: w.now()}); err != nil {
		w.t.Fatal(err)
	}
	if len(also) > 0 {
		w.write(checkerClaims, also...)
	}
	docs, err := d.Data.QueryLatest(ctx, query.Query{Collection: "branches", Where: []query.Filter{{Field: "problem", Op: "==", Value: "p1"}}})
	if err != nil || len(docs) != 1 || docs[0].Path != "branches/p1" {
		w.t.Fatalf("what the checker wrote down: %+v, %v", docs, err)
	}
	checkSchema(w.t, "branches", docs[0].Data)
}

func (w *world) changes(c caller.Claims, person string) Changes {
	w.t.Helper()
	got, err := w.desk.Changes(context.Background(), as(w.url, c), Caller{Person: person}, "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

func merged(task string) dataapi.BatchWrite {
	return update("tasks/"+task, map[string]any{"status": "done"})
}

func released(task, commit string, at time.Time) dataapi.BatchWrite {
	return update("tasks/"+task, map[string]any{"released": commit, "releasedAt": stamp(at)})
}

// Where a problem names a branch, what passes collects there, and nobody is
// asked to merge it. The board says what a release would bring, what goes with
// what, and what each release has brought.
func TestWorkCollectsOnABranch(t *testing.T) {
	w := newWorld(t)
	w.collects()
	const seven, eight = "https://github.com/o/r/pull/7", "https://github.com/o/r/pull/8"
	id1 := w.passed(w.next(alice), seven)
	theirs := Caller{Person: "bob", Agent: bobsClaude.Sub, Model: bobsClaude.AgentRev}
	l3 := w.next(theirs)
	atChecker := func(when string, want int) {
		t.Helper()
		if got := w.changes(asBob, "bob"); got.Checking != want || len(got.Changes) != 1 {
			t.Fatalf("%s: %s", when, mustJSON(t, got))
		}
	}
	atChecker("before t3 is handed in", 0)
	id3 := w.handIn(bobsClaude, theirs, l3, eight)
	atChecker("with t3 at the checker", 1)
	w.advance(time.Minute)
	first := problems.Place{Kind: problems.PlaceFixedValue, Path: "calc/double.go", Line: 3, Why: "compares with 3", Code: "if n == 3 {"}
	w.verdict(l3, id3, "pass", first)

	board := func(ok func(Status) bool) Status {
		t.Helper()
		return w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", ok)
	}
	st := board(stateIs("t3", StateVerified))
	w.track()
	if st.Branch != "beta" || st.NeedYou != 0 || len(st.Attention) != 0 || reasons(taskIn(t, st, "t1")) != "" || reasons(taskIn(t, st, "t3")) != "" {
		t.Fatalf("before anything is on it: %s", mustJSON(t, st))
	}
	doubles := []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDouble"}}}
	c1 := Change{Task: "t1", Title: "Task t1", Objective: "Double returns twice its argument.", DoneWhen: []string{"Double(n) is 2n."}, Handin: id1, Pull: seven,
		Head: passedHead, Base: passedBase, PassedAt: w.logged("verdicts/" + id1), By: Maker{Holder: "alice", Seat: SeatPerson}, Tests: doubles}
	c3 := Change{Task: "t3", Title: "Task t3", Objective: c1.Objective, DoneWhen: c1.DoneWhen, Handin: id3, Pull: eight,
		Head: passedHead, Base: passedBase, PassedAt: w.logged("verdicts/" + id3), By: Maker{Holder: "bob", Agent: bobsClaude.Sub, Model: "claude-opus-5-5", Seat: SeatOwn},
		Tests: doubles, ReadFirst: []Place{{Place: first, Link: inDiff(eight, first)}}}
	want := Changes{Problem: "p1", Title: "Pilot", Branch: "beta", Changes: []Change{c1, c3}, At: w.now()}
	says := func(when string) {
		t.Helper()
		for i, c := range want.Changes {
			want.Changes[i].View = c.view()
		}
		for person, c := range map[string]caller.Claims{"olivia": asOlivia, "bob": asBob} {
			want.CanAnswer, want.CanAdmit = person == "olivia", person == "olivia"
			if got := w.changes(c, person); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s, %s reads\n%s\nwant\n%s", when, person, mustJSON(t, got), mustJSON(t, want))
			}
		}
	}
	says("before anything is on it")
	if b, err := w.desk.Brief(context.Background(), as(w.url, asBob), "p1", "t1"); err != nil || b.Branch != "" || strings.Contains(b.Render(), "beta") {
		t.Fatalf("a brief, before there is such a branch: %v\n%s", err, b.Render())
	}

	// needs is what the board says that a person has to do about the branch.
	needs := func(detail string) {
		t.Helper()
		a := board(nil).Attention
		if detail == "" && len(a) == 0 {
			return
		}
		if len(a) != 1 || a[0].Reason != NeedsRelease || a[0].Detail != detail ||
			a[0].Fix != "Release what should be on the main branch. This says what each change does: flyerbase desk changes -problem p1" {
			t.Fatalf("the board asks for %s, want %q", mustJSON(t, a), detail)
		}
	}
	on1, on3 := BranchChange{Task: "t1", Handin: id1, Head: passedHead}, BranchChange{Task: "t3", Handin: id3, Head: passedHead, Needs: []string{"t1"}}
	w.onBeta(commitOf("b1"), []BranchChange{on1}, merged("t1"))
	if st = board(stateIs("t1", StateMerged)); st.NeedYou != 0 || taskIn(t, st, "t1").Released != nil {
		t.Fatalf("with t1 on it: %s", mustJSON(t, st))
	}
	needs("1 change passed every check and is on beta: t1. No release has taken it to the main branch yet.")
	want.Commit, want.ReadAt, want.Changes[0].OnBranch = commitOf("b1"), w.now(), true
	says("with t1 on it")
	f, _ := w.track()
	mergedAt := *w.written("tasks/t1").UpdateTime
	if f.Branch != commitOf("b1") || !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateMerged, From: StateVerified, At: mergedAt}) {
		t.Fatalf("the live feed with t1 on it: %s", mustJSON(t, f))
	}

	w.advance(time.Minute)
	w.onBeta(commitOf("b2"), []BranchChange{on1, on3}, merged("t3"))
	board(stateIs("t3", StateMerged))
	needs("2 changes passed every check and are on beta: t1, t3. No release has taken them to the main branch yet.")
	want.Commit, want.ReadAt, want.At = commitOf("b2"), w.now(), w.now()
	want.Changes[1].OnBranch, want.Changes[1].Needs = true, []string{"t1"}
	says("with both on it")

	// Built anew, with the same changes on it, it only has another commit.
	_, before := w.track()
	w.onBeta(commitOf("b3"), []BranchChange{on1, on3})
	if f, v := w.track(); f.Branch != commitOf("b3") || v == before {
		t.Fatalf("the live feed of a branch built anew, at version %d after %d: %s", v, before, mustJSON(t, f))
	}

	w.advance(time.Hour)
	main1, at1 := commitOf("a1"), w.now()
	w.onBeta(commitOf("b4"), []BranchChange{{Task: "t3", Handin: id3, Head: passedHead}}, released("t1", main1, at1))
	st = board(func(st Status) bool { return taskIn(t, st, "t1").Released != nil })
	if t1 := taskIn(t, st, "t1"); t1.State != StateMerged || !reflect.DeepEqual(t1.Released, &Released{Commit: main1, At: at1}) {
		t.Fatalf("t1 once it is released: %+v, %+v", t1, t1.Released)
	}
	needs("1 change passed every check and is on beta: t3. No release has taken it to the main branch yet.")
	c3.OnBranch = true
	want = Changes{Problem: "p1", Title: "Pilot", Branch: "beta", Commit: commitOf("b4"), ReadAt: w.now(), Changes: []Change{c3},
		Last: &LastRelease{Commit: main1, At: at1, Tasks: []string{"t1"}}, At: w.now()}
	says("with t1 released")
	f, _ = w.track()
	if got := f.Tasks["t1"]; !reflect.DeepEqual(got, FeedTask{Title: "Task t1", State: StateMerged, From: StateVerified, At: mergedAt, Released: true}) || f.Tasks["t3"].Released {
		t.Fatalf("the live feed once t1 is released: %s", mustJSON(t, f))
	}
	checkSchema(t, "tasks", w.written("tasks/t1").Data)

	w.advance(time.Hour)
	main2, at2 := commitOf("a2"), w.now()
	w.onBeta(commitOf("b5"), nil, released("t3", main2, at2))
	board(func(st Status) bool { return taskIn(t, st, "t3").Released != nil })
	needs("")
	want = Changes{Problem: "p1", Title: "Pilot", Branch: "beta", Commit: commitOf("b5"), ReadAt: w.now(), Changes: []Change{},
		Last: &LastRelease{Commit: main2, At: at2, Tasks: []string{"t3"}}, At: w.now()}
	says("with all of it released")
	if got := w.changes(asOlivia, "olivia"); strings.Contains(mustJSON(t, got), `"changes":null`) {
		t.Fatal("no changes are null, not an empty list")
	}
	// Who asks for them gets what that release brought, and not what an earlier one did.
	var over Changes
	must(t, connect(t, w.mcpURL(), &asOlivia), ToolChanges, ChangesIn{Problem: "p1", Released: true}, &over)
	if l := over.Last; l == nil || len(l.Changes) != 1 || l.Changes[0].Task != "t3" || l.Changes[0].Handin == "" || len(over.Changes) != 0 {
		t.Errorf("of the last release it says %s", mustJSON(t, over))
	}
}

// The checker writes down what is on a problem's branch and forgets it once there
// is no such branch, unless someone else wrote there since it read that.
func TestWriteBranch(t *testing.T) {
	w := newWorld(t)
	w.collects()
	ctx, d := context.Background(), &Desk{Data: as(w.url, checkerClaims)}
	if b, err := d.LastBranch(ctx, "p1"); err != nil || b != nil || b.Has("h1") {
		t.Fatalf("before any: %+v, %v", b, err)
	}
	if name, err := d.CollectsOn(ctx, "p1"); err != nil || name != "beta" {
		t.Fatalf("it collects on %q, %v", name, err)
	}
	if name, err := d.CollectsOn(ctx, "nope"); err != nil || name != "" {
		t.Fatalf("a problem that nobody has opened collects on %q, %v", name, err)
	}
	if name, err := (&Desk{Data: as(w.url, caller.Claims{Sub: "mallory"})}).CollectsOn(ctx, "p1"); err == nil {
		t.Fatalf("to someone who can't read the problem it collects on %q", name)
	}
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: "h1", Head: passedHead}})
	was, err := d.LastBranch(ctx, "p1")
	if err != nil || was.Branch != "beta" || was.Commit != commitOf("b1") || was.Into != commitOf("e0") || !was.At.Equal(w.now()) || !was.Has("h1") || was.Has("h3") {
		t.Fatalf("written down %+v, %v", was, err)
	}
	w.onBeta(commitOf("b2"), nil)
	for what, err := range map[string]error{"another state": d.WriteBranch(ctx, was, *was), "a first one": d.WriteBranch(ctx, nil, *was), "its end": d.ForgetBranch(ctx, was)} {
		if status(err) != http.StatusConflict {
			t.Errorf("%s, on top of what someone else wrote: %v", what, err)
		}
	}
	if was, err = d.LastBranch(ctx, "p1"); err != nil || was.Commit != commitOf("b2") || len(was.Changes) != 0 {
		t.Fatalf("written down %+v, %v", was, err)
	}
	if err := d.ForgetBranch(ctx, was); err != nil {
		t.Fatal(err)
	}
	w.waitFor(w.desk.Data, "branches", "problem", "p1", 0)
	w.onBeta(commitOf("b3"), nil)
	if was, err = d.LastBranch(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := (&Desk{Data: as(w.url, deskClaims)}).ForgetBranch(ctx, was); status(err) != http.StatusForbidden {
		t.Errorf("the desk itself: %v", err)
	}
}

// Without a branch, what passed waits for a person to merge its pull request,
// and what is merged is on the main branch.
func TestChangesWithoutABranch(t *testing.T) {
	w := newWorld(t)
	id := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	got := w.changes(asOlivia, "olivia")
	if len(got.Changes) != 1 || got.Changes[0].Handin != id || got.Changes[0].OnBranch || got.Branch != "" || got.Commit != "" || got.Last != nil {
		t.Fatalf("%s", mustJSON(t, got))
	}
	if s := mustJSON(t, got); strings.Contains(s, "readAt") || strings.Contains(s, "0001-01-01") {
		t.Fatalf("it says when it read a branch that there isn't: %s", s)
	}
	w.write(checkerClaims, merged("t1"))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateMerged))
	if got := w.changes(asOlivia, "olivia"); len(got.Changes) != 0 {
		t.Fatalf("once it is merged: %s", mustJSON(t, got))
	}
	if _, err := w.desk.Changes(context.Background(), as(w.url, caller.Claims{Sub: "mallory"}), Caller{Person: "mallory"}, "p1"); status(err) != http.StatusForbidden {
		t.Fatalf("someone who may not read the problem: %v", err)
	}
}

// It says where a person opens the pull request that releases what is on the branch, once
// there is something on it.
func TestChangesLinkToTheirRelease(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/pub", map[string]any{"branch": "beta"}))
	l, err := w.desk.Next(context.Background(), houseCaller, "pub")
	if err != nil {
		t.Fatal(err)
	}
	id := w.handIn(house, houseCaller, l, pubRepo+"/pull/7")
	w.verdict(l, id, "pass")
	is := func(when string, on bool, want string) {
		t.Helper()
		got, err := w.desk.Changes(context.Background(), Client{URL: w.url}, Caller{}, "pub")
		if err != nil || len(got.Changes) != 1 || got.Changes[0].OnBranch != on || got.Request != want {
			t.Fatalf("%s: %v, %s\nwant the link %q", when, err, mustJSON(t, got), want)
		}
	}
	w.feed(nil, Caller{}, "pub", stateIs("pt1", StateVerified))
	is("before it is on the branch", false, "")
	d := &Desk{Data: as(w.url, checkerClaims)}
	if err := d.WriteBranch(context.Background(), nil, Branch{Problem: "pub", Branch: "beta", Commit: commitOf("b1"), Into: commitOf("e0"),
		Changes: []BranchChange{{Task: "pt1", Handin: id, Head: passedHead}}, At: w.now()}); err != nil {
		t.Fatal(err)
	}
	w.write(checkerClaims, merged("pt1"))
	w.feed(nil, Caller{}, "pub", stateIs("pt1", StateMerged))
	is("on the branch", true, "https://github.com/acme/calc/compare/beta-release?"+
		"body=A+job+writes+here+what+this+brings%2C+within+a+few+minutes.+Merge+it+after+that.&quick_pull=1&title=Release+from+beta")
}

// Whoever approves a change gets what its locked spec has for them: a sentence, and what
// a test printed before the change and with it. They get told too where it changes
// something that a mistake does the most harm in, and so does the agent that reads it.
func TestChangesShowWhatTheyDo(t *testing.T) {
	w := newWorld(t)
	body := strings.Replace(specBody("p1", "t2"), "  brief:\n", `  says: Every number comes out twice as large.
  demo:
    watch: The 3 becomes a 6.
    package: ./calc
    test: TestDouble
  brief:
`, 1)
	body = strings.Replace(body, "metadata:\n", "metadata:\n  labels:\n    story: |\n      problem: [You double 3.]\n      before: [{line: \"3\", look: Still 3.}]\n      after: [{line: \"6\"}]\n", 1)
	w.spec("p1", "t2", "s-t2b", body)
	w.write(olivia, update("tasks/t1", map[string]any{"status": "closed"}), update("tasks/t3", map[string]any{"status": "closed"}))
	check := func(minutes int, demo *problems.Shown) (string, map[string]any) {
		t.Helper()
		c := testCard("p1", "t2", body, true, problems.RiskLow)
		c.Demo = demo
		return w.card(c, "s-t2b", w.clock.Add(time.Duration(minutes)*time.Minute))
	}
	check(1, &problems.Shown{Result: "fail", Printed: "an earlier check"})
	path, data := check(2, &problems.Shown{Result: "fail", Printed: "3"})
	check(3, nil) // by a checker that didn't keep it yet
	w.write(olivia, create("locks/l-t2b", map[string]any{"problem": "p1", "task": "t2", "spec": "s-t2b", "specHash": sum(body), "by": "olivia",
		"card": lastSegment(path), "cardHash": data["hash"], "createdAt": stamp(w.clock.Add(4 * time.Minute))}))

	w.advance(5 * time.Minute)
	l := w.next(alice)
	id := w.handIn(asAlice, alice, l, "https://github.com/o/r/pull/7")
	verdict := problems.Verdict{Task: "t2", Passed: true, Base: passedBase, Head: passedHead, Demo: &problems.Shown{Result: "pass", Printed: "6\n<b>", Cut: true},
		Gates: []problems.Gate{{Name: problems.GateDependencies, Passed: true, Detail: "go.mod adds example.org/a\nv1"}}}
	for _, p := range []string{"calc/calc.go", "calc/calc_test.go", "go.mod", "rules/a.cedar", "rules/b.cedar"} {
		verdict.Patch.Changed = append(verdict.Patch.Changed, problems.Change{Path: p, Status: "M"})
	}
	v, err := json.Marshal(verdict)
	if err != nil {
		t.Fatal(err)
	}
	w.write(checkerClaims, create("verdicts/"+id, map[string]any{"problem": "p1", "task": "t2", "handin": id, "specHash": sum(body), "outcome": "pass",
		"author": "alice", "body": string(v), "createdAt": stamp(w.now())}), update("handins/"+id, map[string]any{"verified": true}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t2", StateVerified))

	want := &Demo{Watch: "The 3 becomes a 6.", Before: &problems.Shown{Result: "fail", Printed: "3"}, After: &problems.Shown{Result: "pass", Printed: "6\n<b>", Cut: true},
		Story: &problems.Story{Problem: []string{"You double 3."}, Before: []problems.StoryLine{{Line: "3", Look: "Still 3."}}, After: []problems.StoryLine{{Line: "6"}}}}
	var over Changes
	must(t, connect(t, w.mcpURL(), &asOlivia), ToolChanges, ProblemIn{Problem: "p1"}, &over)
	for how, got := range map[string]Changes{"read directly": w.changes(asOlivia, "olivia"), "over MCP": over} {
		if len(got.Changes) != 1 || got.Changes[0].Handin != id || got.Changes[0].Says != "Every number comes out twice as large." || !reflect.DeepEqual(got.Changes[0].Demo, want) {
			t.Errorf("%s: %s", how, mustJSON(t, got))
		}
	}
	if s := mustJSON(t, over); !strings.Contains(s, `"before":{"result":"fail","printed":"3"}`) ||
		!strings.Contains(s, `"touches":[{"area":"rules","words":"access rules","files":["rules/a.cedar","rules/b.cedar"]},{"area":"dependencies","words":"dependencies","files":["go.mod"],"what":"go.mod adds example.org/a\nv1"}]`) {
		t.Errorf("as JSON it is %s", s)
	}

	b, err := w.desk.Brief(context.Background(), as(w.url, asOlivia), "p1", "t2")
	if err != nil {
		t.Fatal(err)
	}
	r := ToRead{brief: b, change: over.Changes[0]}
	if text, want := r.Render(), "\nWhere a mistake does the most harm, it changes:\n- access rules: rules/a.cedar, rules/b.cedar\n- dependencies: go.mod. go.mod adds example.org/a\n    v1\n"; !strings.Contains(text, want) {
		t.Errorf("the brief doesn't say\n%s\nbut\n%s", want, text)
	}
	r.change.Touches = nil
	if text := r.Render(); strings.Contains(text, "most harm") {
		t.Errorf("of a change that touches nothing of the kind the brief says\n%s", text)
	}
}

// Several tasks of one release came at the same time, and of two releases the
// newer counts.
func TestLastRelease(t *testing.T) {
	at := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	out := func(task, commit string, hours int) TaskStatus {
		return TaskStatus{Task: task, State: StateMerged, Released: &Released{Commit: commit, At: at.Add(time.Duration(hours) * time.Hour)}}
	}
	got := lastRelease([]TaskStatus{{Task: "t0", State: StateMerged}, out("t1", "a", 0), out("t2", "b", 2), out("t3", "a", 0), out("t4", "b", 2)})
	if want := (LastRelease{Commit: "b", At: at.Add(2 * time.Hour), Tasks: []string{"t2", "t4"}}); got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
	if got := lastRelease([]TaskStatus{{Task: "t0", State: StateMerged}}); got != nil {
		t.Fatalf("with nothing released: %+v", got)
	}
}

// Work on the problem's branch can be turned down until a release has taken
// it. Its task goes back on the desk, but nobody gets it while the branch still
// has the change: they would start from it.
func TestRejectOnTheBranch(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.collects()
	l := w.next(alice)
	id := w.passed(l, "https://github.com/o/r/pull/7")
	on := BranchChange{Task: "t1", Handin: id, Head: passedHead}
	w.onBeta(commitOf("b1"), []BranchChange{on}, merged("t1"))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateMerged))
	w.track()
	reject := func(d *Desk, c caller.Claims, handin string) (TurnedDown, error) {
		return d.Reject(ctx, as(w.url, c), c.Sub, "p1", handin, "it only suits the tests")
	}
	if _, err := reject(w.desk, asBob, id); err == nil || !strings.Contains(err.Error(), "only the owner of problem p1 and its lockers") {
		t.Fatalf("a member's no: %v", err)
	}
	if got, err := reject(w.desk, asOlivia, id); err != nil || got.Task != "t1" || got.Patch != "https://github.com/o/r/pull/7" || got.By != "olivia" {
		t.Fatalf("%+v, %v", got, err)
	}
	t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateOpen)), "t1")
	if t1.Status != "open" || len(t1.Attention) != 0 || !t1.DoneAt.IsZero() || t1.Attempts[0].Rejected == nil {
		t.Fatalf("t1 is %+v", t1)
	}
	if got := w.changes(asOlivia, "olivia"); len(got.Changes) != 0 || got.Commit != commitOf("b1") {
		t.Fatalf("a release would bring %s", mustJSON(t, got))
	}
	if f, _ := w.track(); !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateOpen, From: StateMerged, By: &Mover{Holder: "olivia", Seat: SeatPerson}, At: w.logged("rejections/" + id)}) {
		t.Fatalf("the live feed has t1 as %s", mustJSON(t, f.Tasks["t1"]))
	}

	// t3 is older work for everyone but t1, which waits.
	if l3 := w.next(alice); l3.Task != "t3" {
		t.Fatalf("alice got %s", l3.Task)
	}
	w.nothing(bob, "of its open tasks, 1 has no locked tests yet, 1 is being worked on, 1 waits until its last change, which doesn't count any more, is off the branch")
	w.onBeta(commitOf("b2"), nil)
	if l := w.next(bob); l.Task != "t1" {
		t.Fatalf("bob got %s", l.Task)
	}
	b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if text := b.Render(); err != nil || b.Branch != "beta" || !strings.Contains(text, "- https://github.com/o/r/pull/7: it only suits the tests\n") ||
		!strings.Contains(text, "\nBranch: beta. Start from its newest commit, and open the pull request against it: ") {
		t.Fatalf("t1's brief: %v\n%s", err, text)
	}
	if _, err := reject(w.desk, asOlivia, id); err == nil || !strings.Contains(err.Error(), "turned down already") {
		t.Fatalf("a second no: %v", err)
	}
}

// The no counts even if the desk can't put the task back at once: the change
// leaves the list, and the checker opens the task when it next looks. Once a
// release has taken a change, only a revert takes it back.
func TestRejectOnTheBranchTooLate(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.collects()
	id1 := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	id3 := w.passed(w.next(alice), "https://github.com/o/r/pull/8")
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id1, Head: passedHead}, {Task: "t3", Handin: id3, Head: passedHead}}, merged("t1"), merged("t3"))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t3", StateMerged))
	noWrites := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return r.URL.Path == "/v1/batch" }})
	if _, err := noWrites.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", id1, "no"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/" + id1)
	if got := w.changes(asOlivia, "olivia"); len(got.Changes) != 1 || got.Changes[0].Task != "t3" {
		t.Fatalf("a release would bring %s", mustJSON(t, got))
	}
	if t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil), "t1"); t1.State != StateMerged {
		t.Fatalf("t1 is %+v", t1)
	}

	w.write(checkerClaims, released("t3", commitOf("a1"), w.now()))
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", id3, "no"); err == nil || !strings.Contains(err.Error(), "task t3 is done, so its hand-ins stand") {
		t.Fatalf("a no to released work: %v", err)
	}
}

// Work that breaks something on the problem's branch goes back like work that
// stopped merging: whoever asks first gets it, and starts from it. It is
// neither a try too many nor a mark against its lock.
func TestBrokeSendsTheTaskBack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.collects()
	// Two tries at t1 and none at t3, so that t3 would be next.
	w.giveBack(alice, "t1", WhyOther, "")
	l := w.waitUntilNext(t, "t1")
	id := w.passed(l, "https://github.com/o/r/pull/7")
	w.track()
	w.advance(time.Minute)
	broke, reason := []string{"TestSignIn", "e2e"}, "With it on beta, TestSignIn and e2e fail."
	w.write(checkerClaims, create("rejections/"+id+"-broke", map[string]any{"problem": "p1", "task": "t1", "handin": id, "specHash": l.SpecHash,
		"broke": broke, "reason": reason, "createdAt": stamp(w.now())}))
	doc := w.written("rejections/" + id + "-broke")
	checkSchema(t, "rejections", doc.Data)
	no := &Rejected{Broke: broke, Reason: reason, At: *doc.CreateTime}
	t1 := taskIn(t, w.feed(&asBob, bob, "p1", stateIs("t1", StateOpen)), "t1")
	if a := t1.Attempts[len(t1.Attempts)-1]; t1.StartsFrom != id || len(t1.Attention) != 0 || !t1.DoneAt.IsZero() || !reflect.DeepEqual(a.Rejected, no) {
		t.Fatalf("t1 is %+v, turned down %+v", t1, a.Rejected)
	}
	if s := mustJSON(t, no); strings.Contains(s, `"by"`) || strings.Contains(s, `"commit"`) || strings.Contains(s, `"conflictsWith"`) {
		t.Fatalf("it names more than what broke: %s", s)
	}
	if f, _ := w.track(); !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateOpen, From: StateVerified, By: &Mover{Holder: MovedByChecker}, At: no.At}) {
		t.Fatalf("the live feed has t1 as %s", mustJSON(t, f.Tasks["t1"]))
	}
	if got := w.queue(asOlivia, "olivia").YourLocks; got == nil || *got != (Record{Specs: 2}) {
		t.Fatalf("olivia's locks: %+v", got)
	}
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 2}))
	two := func(s Status) bool { return s.MaxAttempts == 2 }
	if t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", two), "t1"); len(t1.Attention) != 0 {
		t.Fatalf("t1 needs %+v", t1.Attention)
	}
	if l := w.next(bob); l.Task != "t1" {
		t.Fatalf("bob got %s", l.Task)
	}
	b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if want := "\nFinished, but for what it breaks: https://github.com/o/r/pull/7 passed every check, and then something else on the branch failed with it. " +
		"With it on beta, TestSignIn and e2e fail.\nStart from it instead of from nothing: bring it up to date with the branch, get that to pass as well, and hand it in\nagain. "; err != nil ||
		!strings.Contains(b.Render(), want) || strings.Contains(b.Render(), "Turned down") {
		t.Fatalf("t1's brief: %v\n%s", err, b.Render())
	}
}

// What is on the branch waits for a release. What should be on it and isn't
// after hours, or the other way round, means that whatever keeps it up to date
// has stopped.
func TestBranchAttention(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	passed := func(task, state string, ago time.Duration) TaskStatus {
		return TaskStatus{Task: task, State: state, passing: &dataapi.Doc{Path: "handins/" + task + "-1"}, at: now.Add(-ago)}
	}
	without := func(ts TaskStatus) TaskStatus {
		ts.passing = nil
		return ts
	}
	on := func(tasks ...string) *Branch {
		b := &Branch{Branch: "beta"}
		for _, task := range tasks {
			b.Changes = append(b.Changes, BranchChange{Task: task, Handin: task + "-1"})
		}
		return b
	}
	out := passed("t9", StateMerged, 9*time.Hour)
	out.Released = &Released{Commit: "a"}
	const late = 5*time.Hour + 20*time.Minute
	approved := func(task string, ago time.Duration) TaskStatus {
		ts := passed(task, StateMerged, 9*time.Hour)
		ts.Approved = &Approved{By: "olivia", At: now.Add(-ago)}
		return ts
	}
	held := func(ts TaskStatus) TaskStatus {
		ts.Held = "It fails without t9."
		return ts
	}
	releases := func(b *Branch, lastNeeds ...string) *Branch {
		b.Releases, b.Changes[len(b.Changes)-1].Needs = true, lastNeeds
		return b
	}
	for _, c := range []struct {
		name   string
		branch *Branch
		tasks  []TaskStatus
		want   []string // reason: a part of its detail
	}{
		{"nothing yet", nil, []TaskStatus{passed("t1", StateVerified, time.Hour), without(passed("t2", StateOpen, 9*time.Hour))}, nil},
		{"nothing on it after hours", nil, []TaskStatus{passed("t1", StateVerified, late), passed("t2", StateVerified, BranchWithin)},
			[]string{"branch-late: The branch beta doesn't keep up: t1 passed 5 hours ago and isn't on it."}},
		{"two of three on it", on("t1", "t2"), []TaskStatus{passed("t1", StateMerged, time.Hour), passed("t2", StateVerified, late), passed("t3", StateVerified, time.Hour), out},
			[]string{"release-waiting: 2 changes passed every check and are on beta: t1, t2."}},
		{"another try is on it", &Branch{Branch: "beta", Changes: []BranchChange{{Task: "t1", Handin: "t1-0"}}}, []TaskStatus{passed("t1", StateVerified, late)},
			[]string{"branch-late: The branch beta doesn't keep up: t1 passed 5 hours ago and isn't on it."}},
		{"turned down a while ago", on("t1"), []TaskStatus{without(passed("t1", StateOpen, time.Hour))}, nil},
		{"turned down, late", on("t1", "t2"), []TaskStatus{without(passed("t1", StateOpen, late)), passed("t2", StateMerged, late), passed("t3", StateVerified, 30*time.Hour)},
			[]string{"release-waiting: 1 change passed every check and is on beta: t2.",
				"branch-late: The branch beta doesn't keep up: the change on it for t1 stopped counting more than 5 hours ago, and t3 passed 30 hours ago and isn't on it."}},
		{"released or closed", on("t8", "t9"), []TaskStatus{out, without(passed("t8", StateClosed, 9*time.Hour))}, nil},
		{"with no record of when", nil, []TaskStatus{{Task: "t1", State: StateVerified, passing: &dataapi.Doc{Path: "handins/t1-1"}}}, nil},
		{"approved, and another isn't", releases(on("t1", "t2")), []TaskStatus{approved("t1", BranchWithin), passed("t2", StateMerged, late)},
			[]string{"release-waiting: 1 change passed every check and is on beta: t2. It goes to the main branch once the problem's owner approves it."}},
		{"approved, late", releases(on("t1", "t2")), []TaskStatus{approved("t1", late), approved("t2", time.Hour)},
			[]string{"branch-late: The branch beta doesn't keep up: t1 was approved 5 hours ago and isn't on the main branch."}},
		{"approved, and waits for another", releases(on("t1", "t2"), "t1"), []TaskStatus{passed("t1", StateMerged, late), approved("t2", late)},
			[]string{"release-waiting: 1 change passed every check and is on beta: t1. It goes"}},
		{"approved, and held back", releases(on("t1", "t2")), []TaskStatus{held(approved("t1", late)), approved("t2", late)},
			[]string{"release-waiting: t1 is approved, but doesn't go to the main branch yet. It fails without t9.",
				"branch-late: The branch beta doesn't keep up: t2 was approved 5 hours ago and isn't on the main branch."}},
		{"approved, and waits for one that is held back", releases(on("t1", "t2"), "t1"), []TaskStatus{held(approved("t1", time.Minute)), approved("t2", late)},
			[]string{"release-waiting: t1 is approved, but doesn't go to the main branch yet. It fails without t9."}},
		{"held back, and waits for another", releases(on("t1", "t2"), "t1"), []TaskStatus{passed("t1", StateMerged, late), held(approved("t2", late))},
			[]string{"release-waiting: 1 change passed every check and is on beta: t1. It goes"}},
		{"held back, and nothing releases it any more", on("t1"), []TaskStatus{held(approved("t1", late))},
			[]string{"release-waiting: 1 change passed every check and is on beta: t1. No release has taken it to the main branch yet."}},
		{"approved, and nothing releases it any more", on("t1"), []TaskStatus{approved("t1", late)},
			[]string{"release-waiting: 1 change passed every check and is on beta: t1. No release has taken it to the main branch yet."}},
	} {
		got := (&board{branch: c.branch}).branchAttention(problem{id: "p1", branch: "beta"}, c.tasks, now)
		if len(got) != len(c.want) {
			t.Errorf("%s: %+v, want %q", c.name, got, c.want)
			continue
		}
		for i, a := range got {
			if reason, detail, _ := strings.Cut(c.want[i], ": "); a.Reason != reason || !strings.HasPrefix(a.Detail, detail) || a.Fix == "" {
				t.Errorf("%s: %+v, want %q", c.name, a, c.want[i])
			}
		}
		if got := (&board{branch: c.branch}).branchAttention(problem{id: "p1"}, c.tasks, now); got != nil {
			t.Errorf("%s, without a branch: %+v", c.name, got)
		}
	}
}

// The desk goes by what the checker read of the branch that the problem names
// now, and by nothing it can't read.
func TestOnBranch(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	p := problem{id: "p1", branch: "beta"}
	if b, err := w.desk.onBranch(ctx, p); b != nil || err != nil {
		t.Fatalf("before the checker read it: %+v, %v", b, err)
	}
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: "h1", Head: passedHead, Needs: []string{"t3"}}})
	b, err := w.desk.onBranch(ctx, p)
	if c, ok := b.of("t1"); err != nil || !ok || c.Handin != "h1" || !slices.Equal(c.Needs, []string{"t3"}) || b.Commit != commitOf("b1") || b.Into != commitOf("e0") || !b.At.Equal(w.now()) {
		t.Fatalf("%+v, %v", b, err)
	}
	if c, ok := b.of("t3"); ok {
		t.Fatalf("t3 is on it as %+v", c)
	}
	for name, p := range map[string]problem{"none any more": {id: "p1"}, "another": {id: "p1", branch: "next"}} {
		if b, err := w.desk.onBranch(ctx, p); b != nil || err != nil {
			t.Errorf("with %s: %+v, %v", name, b, err)
		}
	}
	down := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return strings.HasSuffix(r.URL.Path, "branches/p1") }})
	if _, err := down.onBranch(ctx, p); status(err) != http.StatusServiceUnavailable {
		t.Errorf("the branch can't be read: %v", err)
	}
	w.collects()
	if _, err := down.Next(ctx, alice, "p1"); status(err) != http.StatusServiceUnavailable {
		t.Errorf("a task, when nobody knows what is on the branch: %v", err)
	}
}

// Only a name that git takes counts, however the problem was written.
func TestBranchOf(t *testing.T) {
	for in, want := range map[any]string{"beta": "beta", "team/beta": "team/beta", "main": "", "beta; rm": "", "": "", nil: "", 3.0: ""} {
		if got := branchOf(map[string]any{"branch": in}); got != want {
			t.Errorf("branch %v: %q, want %q", in, got, want)
		}
	}
}
