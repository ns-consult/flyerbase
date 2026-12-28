package desk

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const seventh = "https://github.com/o/r/pull/7"

// finished has c make the change of a task of problem auto, whose tests are
// locked, and the checker pass it. It returns the hand-in's id.
func (w *world) finished(claims caller.Claims, c Caller, task, pull string, readFirst ...problems.Place) string {
	w.t.Helper()
	l, err := w.desk.Next(context.Background(), c, "auto")
	if err != nil || l.Task != task {
		w.t.Fatalf("%s gets %+v, %v; want %s", c, l, err, task)
	}
	w.written("leases/" + task)
	w.advance(time.Minute)
	id := w.handIn(claims, c, l, pull)
	w.advance(time.Minute)
	w.verdict(l, id, "pass", readFirst...)
	w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs(task, StateVerified))
	return id
}

// toRead has an agent take the change that it should read, as its endpoint does.
func (w *world) toRead(a Assistant, handin string, waiting int, skip ...string) ToRead {
	w.t.Helper()
	r, err := w.desk.ReadNext(context.Background(), as(w.url, bobsClaude), a, "auto", skip...)
	if err != nil || r.Handin != handin || r.Waiting != waiting {
		w.t.Fatalf("%s gets %s to read, %d waiting, %v; want %s of %d", a.Agent, r.Handin, r.Waiting, err, handin, waiting)
	}
	return r
}

// takes notes that an agent took a change to read, as the endpoint does.
func (w *world) takes(a Assistant, r ToRead) {
	w.t.Helper()
	w.desk.Visited(context.Background(), a.caller(), "auto", Visit{Did: DidTakeChange, Task: r.Task, Handin: r.Handin})
	w.agentIs("auto", a.caller(), func(s AgentStatus) bool { return s.Doing == DoingRead && s.Task == r.Task && s.Seen.Equal(w.now()) })
}

// noChange wants nothing on problem auto for an agent to read, and why.
func (w *world) noChange(a Assistant, why string, skip ...string) {
	w.t.Helper()
	r, err := w.desk.ReadNext(context.Background(), as(w.url, bobsClaude), a, "auto", skip...)
	if want := "no change waits for you to read it on problem auto: " + why; !errors.Is(err, ErrNoChange) || err.Error() != want {
		w.t.Fatalf("%s gets %+v, %v; want %q", a.Agent, r, err, want)
	}
}

// founds has an agent say what it found in a change.
func (w *world) founds(a Assistant, handin string, f Found) Reading {
	w.t.Helper()
	r, err := w.desk.Read(context.Background(), a, "auto", handin, f)
	if err != nil {
		w.t.Fatalf("%s reads %s: %v", a.Agent, handin, err)
	}
	doc := w.written("readings/" + handin + "-" + lockerID(a.Agent))
	checkSchema(w.t, "readings", doc.Data)
	if got := readingOf(doc); !sameJSON(got, r) {
		w.t.Fatalf("the reading is %s, and the desk answers %s", mustJSON(w.t, got), mustJSON(w.t, r))
	}
	return r
}

// readings are what everyone sees that agents found in a change: beside the
// attempt that it came from, and beside the change while no release has it.
func (w *world) readings(task, handin string) (attempt, change []Reading) {
	w.t.Helper()
	ctx := context.Background()
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	for _, a := range taskIn(w.t, st, task).Attempts {
		if a.Handin == handin {
			attempt = a.Readings
		}
	}
	cs, err := w.desk.Changes(ctx, as(w.url, asAlice), alice, "auto")
	if err != nil || !cs.GetsRead {
		w.t.Fatalf("the changes: %+v, %v", cs, err)
	}
	for _, c := range cs.Changes {
		if c.Handin == handin {
			change = c.Readings
		}
	}
	return attempt, change
}

// Each change that passed is read by an agent whose model is of another family
// than its maker's, with what was asked for and what the tests are known to
// miss. What it finds stands beside the change, and stops nothing.
func TestSecondReading(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	claude, gemini, opus := oliviasClaude.assistant(), oliviasGemini.assistant(), alicesOpus.assistant()
	w.noChange(gemini, "no change that passed waits for a release")

	// Its tests are locked although a wrong fix gets past them.
	w.draft("a1", "one")
	w.tries(codex, "one", "stub", "constant", "special")
	w.checked("a1", "one", map[string]string{"stub": "passes"})
	w.draft("a1", "two")
	w.tries(codex, "two", "x", "y", "z")
	w.checked("a1", "two", map[string]string{"stub": "passes", "y": "passes"})
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	w.wrote(Caller{Person: "olivia"}, Saying{Task: "a1", Text: "Negative numbers count too."})
	first := problems.Place{Kind: problems.PlaceFixedValue, Path: "calc/double.go", Line: 3, Why: "compares with 3", Code: "if n == 3 {"}
	w.others = []problems.TestResult{{Package: "./report", Test: "TestOld", Result: "fail"}, {Package: "./report", Test: "TestOlder", Result: "fail"}}
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh, first)

	w.noChange(claude, "of those that passed and wait for a release, 1 isn't for you: you made it")
	w.noChange(opus, "of those that passed and wait for a release, 1 isn't for you: you run a model of its maker's family (anthropic)")
	r := w.toRead(gemini, id, 1)
	if want := (ToRead{Problem: "auto", Task: "a1", Title: "Task a1", Handin: id, Pull: seventh, Head: passedHead, Base: passedBase, Waiting: 1}); !sameJSON(r, want) {
		t.Fatalf("it gets %s, want %s", mustJSON(t, r), mustJSON(t, want))
	}
	text := r.Render()
	said, _ := w.desk.saidOf(ctx, problem{id: "auto", owner: "olivia"}, "a1")
	for _, want := range []string{"\nProblem: Runs itself (auto)\nTask: Task a1 (a1)\nPull request: " + seventh + "\nHand-in: " + id +
		"\nCommit that passed: " + passedHead + "\nChecked on top of: " + passedBase + "\nIts tests: version " + short(sum(specBody("auto", "a1")+"# two\n")) +
		", locked by the problem's rules after 2 attacks\n" + saidText(said) + "Objective: Double returns twice its argument.\nDone when:\n- twice: Double(n) is 2n.\nIt could change only: calc/**\nIt passed: ./calc: TestDouble\nWhere to start, by what the checker saw:\n",
		"Negative numbers count too.",
		"\nWhere to start, by what the checker saw:\n- calc/double.go:3: compares with 3\n" +
			"Failed with it once: ./report TestOld, ./report TestOlder. They aren't this task's tests, and passed when all tests ran once more. So ask whether the change can make them fail now and then\n" +
			"Known gap: its tests let wrong fixes through: stub, y. Those that can be shown come after the tests\nWhy its tests were locked all the same: ",
		"\nSpec file (task.yaml):\n" + specBody("auto", "a1") + "# two\n\nLocked test tests/double_test.go, which is in the change as calc/double_test.go:\n" + lockedTest,
		"\nWrong fix stub (special-case), which passes the locked tests:\n" + patchOf("stub"),
		"\nWrong fix y (special-case), which passes the locked tests:\n" + patchOf("y") + "</change-brief nonce=",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("the brief doesn't say\n%s\nbut\n%s", want, text)
		}
	}
	if !strings.HasPrefix(text, "<change-brief nonce=") || strings.Contains(text, "Wrong fix x") {
		t.Fatalf("the brief is\n%s", text)
	}
	if r.lucky = nil; strings.Contains(r.Render(), "Failed with it once") {
		t.Fatalf("with no such test the brief is\n%s", r.Render())
	}
	for _, body := range []string{`{"others":[{"package":"./report","test":"TestOld","result":"fail"}]}`, `{"passed":true}`, "", "no"} {
		if got := (verdict{body: body}).lucky(); got != nil {
			t.Fatalf("the verdict %s has %q", body, got)
		}
	}

	// While one reads it, nobody else gets it, for half an hour.
	w.takes(gemini, r)
	w.noChange(codex, "of those that passed and wait for a release, 1 is with another agent, who reads it")
	w.toRead(gemini, id, 1) // until it has said what it found
	w.advance(30*time.Minute - time.Second)
	w.noChange(codex, "of those that passed and wait for a release, 1 is with another agent, who reads it")
	w.advance(time.Second)
	w.toRead(codex, id, 1)
	w.noChange(codex, "of those that passed and wait for a release, 1 is one that you skipped", id)

	if a, c := w.readings("a1", id); a != nil || c != nil {
		t.Fatalf("before anyone has read it: %+v, %+v", a, c)
	}
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	was, _ := w.live("auto")
	const says = "I tried 0, -3 and a very large number.\nIt is right for all but the last."
	one := w.founds(gemini, id, Found{Says: "  " + says + "\n", Objects: true, Tokens: 1200})
	if want := (Reading{Handin: id, Task: "a1", Holder: "olivia", Agent: gemini.Agent, Model: gemini.Model, Seat: SeatOwn, Objects: true, Says: says, Tokens: 1200, At: w.now()}); !sameJSON(one, want) {
		t.Fatalf("the reading is %+v, want %+v", one, want)
	}
	for _, a := range []Assistant{gemini, codex} {
		w.noChange(a, "of those that passed and wait for a release, 1 was read already")
	}
	// The rules go by whose models those are.
	kept := w.written("readings/" + id + "-" + lockerID(gemini.Agent)).Data
	checkSchema(t, "readings", kept)
	if of := []string{str(kept, "model"), str(kept, "family"), str(kept, "makerModel"), str(kept, "makerFamily")}; !slices.Equal(of, []string{gemini.Model, "google", oliviasClaude.model, "anthropic"}) {
		t.Fatalf("it is kept as a reading by and of %q", of)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
	if ts := taskIn(t, st, "a1"); ts.State != StateVerified || ts.Tokens != 1200 || st.Tokens != 1200 || st.NeedYou != 1 || reasons(ts) != NeedsMerge {
		t.Fatalf("with an objection, a1 is %s, and %d tokens are spent", mustJSON(t, ts), st.Tokens)
	}
	if err := w.desk.Track(ctx, "auto"); err != nil {
		t.Fatal(err)
	}
	now, _ := w.live("auto")
	want := was.Tasks["a1"]
	if want.Readings = 1; !reflect.DeepEqual(now.Tasks["a1"], want) || was.Tasks["a1"].Readings != 0 {
		t.Fatalf("the live feed says of a1 %+v, and before it was read %+v", now.Tasks["a1"], was.Tasks["a1"])
	}

	// The same again is a call whose answer was lost. Other words aren't.
	w.advance(time.Minute)
	if again := w.founds(gemini, id, Found{Says: says, Objects: true}); !sameJSON(again, one) {
		t.Fatalf("said again, it is %+v, not %+v", again, one)
	}
	for _, f := range []Found{{Says: says}, {Says: "All is well.", Objects: true}} {
		if _, err := w.desk.Read(ctx, gemini, "auto", id, f); !errors.Is(err, ErrRead) || err.Error() != "read already: you said what you found in "+id+", and that stays; say anything new in a note" {
			t.Fatalf("other words, %+v: %v", f, err)
		}
	}
	// Whoever reads it as well may still say what they found.
	two := w.founds(codex, id, Found{Says: "Fine."})
	if two.Objects || two.Tokens != 0 || two.Holder != "bob" || !two.At.Equal(w.now()) {
		t.Fatalf("another reading: %+v", two)
	}
	if a, c := w.readings("a1", id); !sameJSON(a, []Reading{one, two}) || !sameJSON(c, a) {
		t.Fatalf("everyone sees %s beside its attempt and %s beside the change", mustJSON(t, a), mustJSON(t, c))
	}
}

// The change that has waited longest comes first, and one that the agent can't
// read doesn't hold up the others. Whoever wrote a change's tests may read it, and
// that is said. After a release, what was found stays beside the attempt.
func TestReadingsOfSeveral(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0")
	gemini := oliviasGemini.assistant()
	w.locked("a1", "one")
	// gemini writes a2's tests, and codex attacks them.
	p, err := w.newVersion(oliviasGemini, "a2", "two", 0)
	if err != nil {
		t.Fatal(err)
	}
	w.tries(codex, p.Spec, "a", "b", "c")
	w.checked("a2", p.Spec, nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	opus := alicesOpus
	first := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	second := w.finished(opus.claims(), opus.caller(), "a2", "https://github.com/o/r/pull/8")

	w.toRead(gemini, first, 2)
	w.toRead(gemini, second, 2, first)
	w.noChange(gemini, "of those that passed and wait for a release, 2 are ones that you skipped", first, second)
	w.takes(gemini, w.toRead(gemini, first, 2))
	w.toRead(codex, second, 1) // the first one is with gemini
	w.noChange(codex, "of those that passed and wait for a release, 1 is one that you skipped, 1 is with another agent, who reads it", second)
	w.noChange(alicesOpus.assistant(), "of those that passed and wait for a release, 2 aren't for you: you made them or act for whoever did, or nothing says that your model is of another family")

	if r := w.founds(gemini, first, Found{Says: "Fine."}); r.WroteTests {
		t.Fatalf("who wrote none of a1's tests: %+v", r)
	}
	if r := w.founds(gemini, second, Found{Says: "Fine.", Tokens: 7}); !r.WroteTests {
		t.Fatalf("who wrote a2's tests: %+v", r)
	}
	w.advance(time.Minute)
	if r := w.founds(codex, second, Found{Says: "Fine too."}); r.WroteTests {
		t.Fatalf("who attacked a2's tests: %+v", r)
	}
	w.noChange(gemini, "of those that passed and wait for a release, 2 were read already")

	// Without a branch of its own, what is merged is on the main one.
	w.write(checkerClaims, merged("a2"))
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a2", StateMerged))
	if a, c := w.readings("a2", second); len(a) != 2 || c != nil || taskIn(t, st, "a2").Tokens != 7 || taskIn(t, st, "a1").Tokens != 0 {
		t.Fatalf("once a2 is merged, everyone sees %+v beside its attempt and %+v beside the change", a, c)
	}
	w.noChange(gemini, "of those that passed and wait for a release, 1 was read already")
	// An objection can still come: then it is about what is out.
	if r := w.founds(Assistant{Agent: "client:grok:olivia", Person: "olivia", Model: "grok-5"}, second, Found{Says: "Wrong for 0.", Objects: true}); !r.Objects {
		t.Fatalf("an objection after the merge: %+v", r)
	}
	// It is what a person has to weigh, so it comes before what was said earlier.
	var says []string
	a, _ := w.readings("a2", second)
	for _, r := range a {
		says = append(says, r.Says)
	}
	if want := []string{"Wrong for 0.", "Fine.", "Fine too."}; !slices.Equal(says, want) {
		t.Fatalf("a2's change has %q beside it; want %q", says, want)
	}
}

// Whoever wrote an earlier version of a task's tests hasn't written those that its
// change passed.
func TestReaderWroteEarlierTests(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a1")
	p, err := w.newVersion(oliviasGemini, "a2", "one", 0)
	if err != nil {
		t.Fatal(err)
	}
	w.tries(codex, p.Spec, "a", "b", "c")
	w.checked("a2", p.Spec, nil)
	if n := w.byRules(); n != 1 {
		t.Fatalf("the rules locked %d specs", n)
	}
	opus := alicesOpus
	if l, err := w.desk.Next(context.Background(), opus.caller(), "auto"); err != nil || l.Task != "a2" {
		t.Fatalf("%s gets %+v, %v", opus.caller(), l, err)
	}
	w.returns(opus.caller(), "a2", WhySpecSeemsWrong, "It asks for the wrong thing.")
	w.locked("a2", "two")
	id := w.finished(opus.claims(), opus.caller(), "a2", seventh)
	if r := w.founds(oliviasGemini.assistant(), id, Found{Says: "Fine."}); r.WroteTests {
		t.Fatalf("who wrote the version before: %+v", r)
	}
}

// An agent that takes the next change of the same task reads that one from then
// on.
func TestTakesTheNextChange(t *testing.T) {
	w := itemWorld(t)
	c := oliviasGemini.caller()
	for _, id := range []string{"a1-1", "a1-2"} {
		w.advance(time.Minute)
		w.desk.Visited(context.Background(), c, "auto", Visit{Did: DidTakeChange, Task: "a1", Handin: id})
		w.agentIs("auto", c, func(a AgentStatus) bool { return a.Doing == DoingRead && a.Since.Equal(w.now()) })
	}
}

// The live feed counts the readings of the change that a task is done with, not of
// one that was turned down before.
func TestReadingsOfWhatPassed(t *testing.T) {
	ts := TaskStatus{Attempts: []Attempt{{Handin: "a1-1", Readings: make([]Reading, 3)}, {Handin: "a1-2", Readings: make([]Reading, 1)}}}
	if n := len(ts.read()); n != 0 {
		t.Errorf("a task that isn't done has %d", n)
	}
	ts.passing = &dataapi.Doc{Path: "handins/a1-2"}
	if n := len(ts.read()); n != 1 {
		t.Errorf("a task whose second change passed has %d; want 1", n)
	}
}

// Who may read a change: nobody their own, or their person's, and nobody whose
// model may have the same blind spots as its maker's. The owner's agents may read
// each other's.
func TestWhoReads(t *testing.T) {
	p := problem{id: "auto", owner: "olivia", members: []string{"alice", "bob"}, houseAgents: []string{"writer", "house"}}
	made := func(o own) Maker { return Maker{Holder: o.person, Agent: o.id(), Model: o.model} }
	of := func(client, person, model string) Assistant {
		return Assistant{Agent: "client:" + client + ":" + person, Person: person, Model: model}
	}
	for _, c := range []struct {
		name string
		a    Assistant
		by   Maker
		why  string
	}{
		{"its maker", bobsHelper.assistant(), made(bobsHelper), "you made it"},
		{"its maker, on another model since", of("helper", "bob", "gpt-5"), made(bobsHelper), "you made it"},
		{"another agent of its maker's", codex, made(bobsHelper), "you act for whoever made it"},
		{"the agent of whoever made it by hand", codex, Maker{Holder: "bob"}, "you act for whoever made it"},
		{"another agent of the owner's", oliviasGemini.assistant(), made(oliviasClaude), ""},
		{"an agent of the owner's, who made it by hand", oliviasGemini.assistant(), Maker{Holder: "olivia"}, ""},
		{"the owner's other agent on a like model", oliviasClaude.assistant(), made(own{"other", "olivia", "claude-haiku-5"}), "you run a model of its maker's family (anthropic)"},
		{"somebody else's on a like model", alicesOpus.assistant(), made(bobsHelper), "you run a model of its maker's family (anthropic)"},
		{"somebody else's on another", codex, made(alicesOpus), ""},
		{"a house agent on another", Assistant{Agent: "house", Model: "gemini-3-pro"}, made(alicesOpus), ""},
		{"what a house agent made", codex, Maker{Holder: "agent:writer", Agent: "writer", Model: "writer-claude-2"}, ""},
		{"what the same house agent made", Assistant{Agent: "writer", Model: "gpt-5"}, Maker{Holder: "agent:writer", Agent: "writer", Model: "writer-claude-2"}, "you made it"},
		{"on a model of no known family", of("new", "alice", "mystery-1"), made(bobsHelper), "the desk doesn't know which family your model (mystery-1) is of"},
		{"on no model, what a person made", of("new", "alice", ""), Maker{Holder: "bob"}, "the desk doesn't know which family your model (none named) is of"},
		{"what a model of no known family made", codex, made(own{"new", "alice", "mystery-1"}), "the desk doesn't know which family its maker's model (mystery-1) is of"},
		{"what no named model made", codex, Maker{Holder: "alice", Agent: "client:new:alice"}, "the desk doesn't know which family its maker's model (none named) is of"},
		{"what nobody made", codex, Maker{}, "nothing says who made it"},
	} {
		if why := p.notItsReader(c.a, c.by); why != c.why {
			t.Errorf("%s: %q, want %q", c.name, why, c.why)
		}
	}
}

// A hand-in that somebody made without the desk names them, and no model. One by
// hand is for anyone's agent but theirs. Of an agent's, nothing says that the
// reader's model is of another family.
func TestReadWithoutALease(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0")
	w.locked("a1", "one")
	w.locked("a2", "two")
	hands := func(claims caller.Claims, l Lease, data map[string]any) string {
		t.Helper()
		id := l.Task + "-by-hand"
		for k, v := range map[string]any{"problem": "auto", "task": l.Task, "specHash": l.SpecHash, "patch": seventh, "createdAt": stamp(w.now())} {
			data[k] = v
		}
		w.write(claims, create("handins/"+id, data))
		w.verdict(l, id, "pass")
		w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs(l.Task, StateVerified))
		return id
	}
	one := hands(asBob, Lease{Problem: "auto", Task: "a1", SpecHash: sum(specBody("auto", "a1") + "# one\n")}, map[string]any{"author": "bob"})
	const yours = "of those that passed and wait for a release, 1 isn't for you: you act for whoever made it"
	w.noChange(codex, yours)
	if _, err := w.desk.Read(ctx, codex, "auto", one, Found{Says: "Fine."}); !errors.Is(err, ErrNotAllowed) || err.Error() != "not allowed: the change "+one+" isn't yours to read: you act for whoever made it" {
		t.Fatalf("bob's agent reads what bob made: %v", err)
	}
	w.toRead(alicesOpus.assistant(), one, 1)
	w.founds(alicesOpus.assistant(), one, Found{Says: "Fine."})

	two := hands(bobsHelper.claims(), Lease{Problem: "auto", Task: "a2", SpecHash: sum(specBody("auto", "a2") + "# two\n")},
		map[string]any{"author": "bob", "agent": bobsHelper.id()})
	const unknown = "the desk doesn't know which family its maker's model (none named) is of"
	w.noChange(oliviasGemini.assistant(), "of those that passed and wait for a release, 1 was read already, 1 isn't for you: "+unknown)
	if _, err := w.desk.Read(ctx, oliviasGemini.assistant(), "auto", two, Found{Says: "Fine."}); !errors.Is(err, ErrNotAllowed) || !strings.HasSuffix(err.Error(), unknown) {
		t.Fatalf("what an agent of no known model made: %v", err)
	}
}

// What the desk refuses, it doesn't write.
func TestReadRefusals(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	w.locked("a1", "one")
	gemini, person := oliviasGemini.assistant(), Assistant{Person: "olivia"}
	stranger := Assistant{Agent: "client:codex:mallory", Person: "mallory", Model: "gpt-5"}
	next := func(name string, a Assistant, problemID string, is error, want string) {
		t.Helper()
		if r, err := w.desk.ReadNext(ctx, as(w.url, bobsClaude), a, problemID); !errors.Is(err, is) || err.Error() != want || r.Handin != "" {
			t.Errorf("%s gets %+v, %v; want %q", name, r, err, want)
		}
	}
	next("a person", person, "auto", ErrNotAllowed, "not allowed: agents read changes for the people who decide about them; you can read one in its pull request")
	next("a stranger", stranger, "auto", ErrNotAllowed, "not allowed: "+stranger.caller().String()+" doesn't work on problem auto; its owner adds members")
	next("somebody where people lock", gemini, "p1", ErrNoChange, "no change waits for you to read it on problem p1: people lock its tests, and read its changes")

	l, err := w.desk.Next(ctx, oliviasClaude.caller(), "auto")
	if err != nil {
		t.Fatal(err)
	}
	w.written("leases/a1")
	id := w.handIn(oliviasClaude.claims(), oliviasClaude.caller(), l, seventh)
	w.noChange(gemini, "no change that passed waits for a release")
	read := func(name string, a Assistant, problemID, handin string, f Found, want string) {
		t.Helper()
		if r, err := w.desk.Read(ctx, a, problemID, handin, f); err == nil || err.Error() != want || !reflect.DeepEqual(r, Reading{}) {
			t.Errorf("%s: %+v, %v; want %q", name, r, err, want)
		}
	}
	fine := Found{Says: "Fine."}
	read("one that hasn't passed", gemini, "auto", id, fine, "problem auto has no change "+id+" that passed")
	w.verdict(l, id, "pass")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", stateIs("a1", StateVerified))
	read("another problem's", gemini, "p1", id, fine, "problem p1 has no change "+id+" that passed")
	read("none", gemini, "auto", "a1-7", fine, "problem auto has no change a1-7 that passed")
	read("one by another path", gemini, "auto", "x/../"+id, fine, "problem auto has no change x/../"+id+" that passed")
	read("a person", person, "auto", id, fine, "not allowed: agents read changes for the people who decide about them; turn one down with desk_reject")
	read("a stranger", stranger, "auto", id, fine, "not allowed: "+stranger.caller().String()+" doesn't work on problem auto; its owner adds members")
	read("its maker", oliviasClaude.assistant(), "auto", id, fine, "not allowed: the change "+id+" isn't yours to read: you made it")
	read("no words", gemini, "auto", id, Found{Says: " \n"}, mustFail(t, " \n"))
	read("too many", gemini, "auto", id, Found{Says: strings.Repeat("a", MaxNoteText+1)}, mustFail(t, strings.Repeat("a", MaxNoteText+1)))
	read("a key", gemini, "auto", id, Found{Says: "I used AKIA" + strings.Repeat("A", 16)}, mustFail(t, "I used AKIA"+strings.Repeat("A", 16)))
	read("fewer tokens than none", gemini, "auto", id, Found{Says: "Fine.", Tokens: -1}, checkTokens(-1).Error())
	if docs := w.docs("readings", "auto"); len(docs) != 0 {
		t.Fatalf("the desk wrote %+v", docs)
	}
	w.founds(gemini, id, Found{Says: strings.Repeat("a", MaxNoteText)})
}

// mustFail is why the desk doesn't take a text.
func mustFail(t *testing.T, text string) string {
	t.Helper()
	_, err := CheckNote(text)
	if err == nil {
		t.Fatalf("the desk takes %q", text)
	}
	return err.Error()
}

// What reading takes counts against the problem's budget as the rest does. Once
// that is spent, there is nothing more to read either.
func TestReadingsCostTokens(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0")
	w.locked("a1", "one")
	w.locked("a2", "two")
	opus, gemini := alicesOpus, oliviasGemini.assistant()
	first := w.finished(opus.claims(), opus.caller(), "a1", seventh)
	w.finished(opus.claims(), opus.caller(), "a2", "https://github.com/o/r/pull/8")
	w.write(olivia, update("problems/auto", map[string]any{"budget": 1000}))
	w.founds(gemini, first, Found{Says: "Fine.", Tokens: 999})
	w.toRead(gemini, w.toRead(codex, "a2"+w.idOf("a2"), 1).Handin, 1)
	if st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil); st.Tokens != 999 || st.Untold != 4 { // each change, and the attack on its tests
		t.Fatalf("it has spent %d, and %d didn't say", st.Tokens, st.Untold)
	}
	w.renews("auto", func() error { _, err := w.desk.ReadNext(ctx, as(w.url, asOlivia), gemini, "auto"); return err })

	w.founds(codex, first, Found{Says: "Fine.", Tokens: 1})
	const spent = "over budget: problem auto has spent 1000 of its 1000 tokens; its owner can raise its budget"
	if _, err := w.desk.ReadNext(ctx, as(w.url, bobsClaude), gemini, "auto"); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("a change to read: %v", err)
	}
	if _, err := w.desk.Next(ctx, bob, "auto"); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("a change to make: %v", err)
	}
	if _, err := w.desk.WriteNext(ctx, bobsHelper.caller(), "auto", ""); !errors.Is(err, ErrOverBudget) || err.Error() != spent {
		t.Errorf("tests to write: %v", err)
	}
	// What an agent found while there was enough is worth having all the same.
	w.founds(Assistant{Agent: "house", Model: "gpt-5"}, first, Found{Says: "Fine."})
}

// idOf is what follows a task's name in the id of its only hand-in.
func (w *world) idOf(task string) string {
	w.t.Helper()
	for _, h := range w.docs("handins", "auto") {
		if str(h.Data, "task") == task {
			return strings.TrimPrefix(lastSegment(h.Path), task)
		}
	}
	w.t.Fatalf("%s has no hand-in", task)
	return ""
}

// What the desk can't read or write now is an error, and no change that it says
// nothing about. What it wrote before that stays, so the same again is no other
// reading.
func TestReadWithTheDataAPIDown(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	w.locked("a1", "one")
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh)
	gemini, fine := oliviasGemini.assistant(), Found{Says: "Fine."}
	// each does something with each of the calls refused in turn that it makes.
	each := func(what string, do func(*Desk) error) {
		t.Helper()
		for i := 0; ; i++ {
			at := &tap{}
			n := 0
			at.refuse = func(*http.Request, []byte) bool { n++; return n == i+1 }
			err := do(w.through(at))
			if n <= i { // it makes no more
				if err != nil || i < 5 {
					t.Errorf("%s, %d calls: %v", what, i, err)
				}
				return
			}
			if status(err) != http.StatusServiceUnavailable {
				t.Errorf("%s without %s: %v", what, at.sent[i], err)
			}
		}
	}
	each("a change to read", func(d *Desk) error {
		r, err := d.ReadNext(ctx, as(w.url, bobsClaude), gemini, "auto")
		if (err == nil) != (r.Handin == id) {
			t.Errorf("it gets %q, %v", r.Handin, err)
		}
		return err
	})
	each("what it found", func(d *Desk) error {
		r, err := d.Read(ctx, gemini, "auto", id, fine)
		if (err == nil) != (r.Handin == id) {
			t.Errorf("it is %+v, %v", r, err)
		}
		return err
	})
	if docs := w.docs("readings", "auto"); len(docs) != 1 {
		t.Fatalf("%d readings of one", len(docs))
	}
	// A reading is news on the live board.
	told := 0
	d := w.through(&tap{})
	d.Moved = func(id string) {
		if id == "auto" {
			told++
		}
	}
	if _, err := d.Read(ctx, codex, "auto", id, fine); err != nil || told != 1 {
		t.Fatalf("%v, and the live feed is told %d times", err, told)
	}
}

// Over MCP, only an agent that may review gets a change to read, and the board
// says where it is.
func TestMCPRead(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0")
	w.locked("a1", "one")
	w.locked("a2", "two")
	url := w.mcpURL()
	claims := func(o own) *caller.Claims { c := o.claims(); return &c }
	gemini, claude := connect(t, url, claims(oliviasGemini)), connect(t, url, claims(oliviasClaude))
	refused(t, gemini, ToolReadNext, ReadNextIn{Problem: "auto"}, "no change waits for you to read it on problem auto: no change that passed waits for a release")
	w.agentIs("auto", oliviasGemini.caller(), func(a AgentStatus) bool { return a.Doing == "" && a.Last.Did == DidLook && a.Seen.Equal(w.now()) })
	w.advance(time.Minute)
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh)

	var got ReadOut
	must(t, gemini, ToolReadNext, ReadNextIn{Problem: "auto"}, &got)
	if got.Change.Handin != id || got.Then != ReadThen || !strings.Contains(got.Brief, "\nHand-in: "+id+"\n") || got.Files != nil || got.Fakes != nil {
		t.Fatalf("it gets %s", mustJSON(t, got))
	}
	took := w.now()
	reads := AgentStatus{ID: presenceID("auto", "olivia", oliviasGemini.id()), Holder: "olivia", Agent: oliviasGemini.id(), Model: oliviasGemini.model, Seat: SeatOwn,
		Doing: DoingRead, Task: "a1", Since: took, Last: LastVisit{Did: DidTakeChange, Task: "a1", At: took}, Seen: took}
	is := func(want AgentStatus) {
		t.Helper()
		if a := w.agentIs("auto", oliviasGemini.caller(), func(a AgentStatus) bool { return a.Seen.Equal(want.Seen) && a.Last.Did == want.Last.Did }); !sameJSON(a, want) {
			t.Fatalf("the board says %s, want %s", mustJSON(t, a), mustJSON(t, want))
		}
		doc := w.written("presence/" + want.ID)
		checkSchema(t, "presence", doc.Data)
		if str(doc.Data, "handin") != id {
			t.Fatalf("the desk noted %+v", doc.Data)
		}
	}
	is(reads)
	// It reads the same one until it is through, for as long as that takes it.
	w.advance(40 * time.Minute)
	must(t, gemini, ToolReadNext, ReadNextIn{Problem: "auto", Files: true}, &got)
	if got.Change.Handin != id || got.Files[SpecFile] != specBody("auto", "a1")+"# one\n" || got.Files["tests/double_test.go"] != lockedTest || got.Fakes != nil {
		t.Fatalf("with its files, it gets %s", mustJSON(t, got))
	}
	reads.Seen = w.now()
	is(reads)
	w.track()
	if err := w.desk.Track(context.Background(), "auto"); err != nil {
		t.Fatal(err)
	}
	if f, _ := w.live("auto"); f.Agents[reads.ID].Doing != DoingRead || f.Agents[reads.ID].Task != "a1" {
		t.Fatalf("the live feed says %+v", f.Agents)
	}

	refused(t, gemini, ToolReadNext, ReadNextIn{Problem: "auto", Skip: []string{id}}, "1 is one that you skipped")
	refused(t, claude, ToolRead, ReadIn{Problem: "auto", Handin: id, Says: "Fine."}, "you made it")
	w.advance(time.Minute)
	var r Reading
	must(t, gemini, ToolRead, ReadIn{Problem: "auto", Handin: id, Says: "Wrong for -3: Double(-3) is 6.", Objects: true, Tokens: 40}, &r)
	if want := (Reading{Handin: id, Task: "a1", Holder: "olivia", Agent: oliviasGemini.id(), Model: oliviasGemini.model, Seat: SeatOwn, Objects: true,
		Says: "Wrong for -3: Double(-3) is 6.", Tokens: 40, At: w.now()}); !sameJSON(r, want) {
		t.Fatalf("the reading is %+v, want %+v", r, want)
	}
	is(AgentStatus{ID: reads.ID, Holder: "olivia", Agent: oliviasGemini.id(), Model: oliviasGemini.model, Seat: SeatOwn,
		Last: LastVisit{Did: DidRead, Task: "a1", At: w.now()}, Seen: w.now()})
	var cs Changes
	must(t, connect(t, url, &asBob), ToolChanges, ProblemIn{Problem: "auto"}, &cs)
	if !cs.GetsRead || len(cs.Changes) != 1 || !sameJSON(cs.Changes[0].Readings, []Reading{r}) {
		t.Fatalf("bob sees %s", mustJSON(t, cs))
	}

	refused(t, connect(t, url, nil), ToolReadNext, ReadNextIn{Problem: "auto"}, ErrSignIn.Error())
	refused(t, connect(t, url, nil), ToolRead, ReadIn{Problem: "auto", Handin: id, Says: "Fine."}, ErrSignIn.Error())
	refused(t, connect(t, url, &readOnlyCC), ToolReadNext, ReadNextIn{Problem: "auto"}, "agent cc2 needs the desk scope, or problems:read and problems:review, to attack tests or read changes")
	tools, err := connect(t, url, &asOlivia).ListTools(context.Background(), nil)
	if err != nil || slices.ContainsFunc(tools.Tools, func(tl *mcp.Tool) bool { return tl.Name == ToolReadNext || tl.Name == ToolRead }) {
		t.Fatalf("a person has the tools of an agent that reads changes, %v", err)
	}
}

// Whoever asks for any kind of work gets a change to read before one to make,
// and after tests to attack, but only if it says that it knows how to read one.
func TestWorkNextReads(t *testing.T) {
	w := itemWorld(t)
	w.locked("a1", "one")
	w.locked("a2", "two")
	url := w.mcpURL()
	id := w.finished(oliviasClaude.claims(), oliviasClaude.caller(), "a1", seventh)
	p, err := w.newVersion(bobsHelper, "a0", "three", 0)
	if err != nil {
		t.Fatal(err)
	}
	claims := oliviasGemini.claims()
	gemini := connect(t, url, &claims)
	gets := func(in WorkIn, kind, task string) WorkOut {
		t.Helper()
		in.Problem = "auto"
		var out WorkOut
		must(t, gemini, ToolWorkNext, in, &out)
		if got := out.about(t); out.Kind != kind || got != task {
			t.Fatalf("for %+v it gets %s of %s, want %s of %s", in, out.Kind, got, kind, task)
		}
		return out
	}
	all := []string{WorkTests, WorkChange, WorkRead, WorkAttack}
	gets(WorkIn{Kinds: all}, WorkAttack, "a0")
	out := gets(WorkIn{Kinds: all, Skip: []string{p.Spec}, Files: true}, WorkRead, "a1").Read
	if out.Change.Handin != id || out.Then != ReadThen || out.Files[SpecFile] == "" {
		t.Fatalf("what it gets to read: %s", mustJSON(t, out))
	}
	w.agentIs("auto", oliviasGemini.caller(), func(a AgentStatus) bool { return a.Doing == DoingRead && a.Task == "a1" })
	noWork(t, gemini, WorkIn{Problem: "auto", Kinds: []string{WorkRead}, Skip: []string{id}},
		"no work for you on problem auto now: no change waits for you to read it: of those that passed and wait for a release, 1 is one that you skipped")
	gets(WorkIn{Skip: []string{p.Spec}}, WorkChange, "a2") // one from before there was any to read
	gets(WorkIn{Kinds: all, Skip: []string{p.Spec}}, WorkChange, "a2")

	const unknown = `the desk has no work of kind "nap": want any of judge, attack, split, read, change, tests, idea`
	if text, no := call(t, gemini, ToolWorkNext, WorkIn{Problem: "auto", Kinds: []string{WorkRead, "nap"}}, nil); !no || text != unknown {
		t.Fatalf("a kind that there isn't: %v, %q", no, text)
	}
	// A person gets neither tests to attack nor a change to read.
	person := connect(t, url, &asBob)
	if text, no := call(t, person, ToolWorkNext, WorkIn{Problem: "auto", Kinds: []string{WorkRead, WorkAttack}}, nil); !no || text != "not allowed: attacking tests, reading changes, judging objections and parts, and drafting ideas is for agents" {
		t.Fatalf("a person who asks for an agent's work: %v, %q", no, text)
	}
	noWork(t, person, WorkIn{Problem: "auto", Kinds: all}, "no work for you on problem auto now: "+
		"no task is ready: of its open tasks, 1 has no locked tests yet, 1 is being worked on, 1 passed and waits for its merge; "+
		"no task needs tests: of its open tasks, 1 has tests that wait to be attacked, checked or locked, 2 have their tests")
}
