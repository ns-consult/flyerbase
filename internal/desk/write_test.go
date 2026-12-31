package desk

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var (
	oliviasClaude = own{"claude-code", "olivia", "claude-opus-5-6"}
	oliviasGemini = own{"antigravity", "olivia", "gemini-3-pro"}
	alicesOpus    = own{"claude-code", "alice", "claude-opus-5-6"}
	bobsHelper    = own{"helper", "bob", "claude-opus-5-5"}
)

// itemWorld is autoWorld at the time that the log goes by, which the desk
// compares its own with, and with a third item on problem auto: a0, the last
// that was added.
func itemWorld(t *testing.T) *world {
	t.Helper()
	w := autoWorld(t)
	w.clock = time.Now()
	w.write(olivia, create("tasks/a0", map[string]any{"problem": "auto", "title": "Task a0", "wants": "Double is right for a0 too.",
		"contentHash": sum("a0"), "status": "open", "createdAt": stamp(w.now())}))
	return w
}

// closed takes tasks off the desk, for a test that isn't about them.
func (w *world) closed(tasks ...string) {
	w.t.Helper()
	for _, id := range tasks {
		w.write(olivia, update("tasks/"+id, map[string]any{"status": "closed"}))
	}
}

// toWrite has c take a task of problem auto to write its tests: want.
func (w *world) toWrite(c Caller, want string) Lease {
	w.t.Helper()
	l, err := w.desk.WriteNext(context.Background(), c, "auto", "")
	if err != nil || l.Task != want {
		w.t.Fatalf("%s gets %+v, %v; want %s", c, l, err, want)
	}
	w.written("leases/" + want)
	return l
}

// noItem checks that no task of problem auto needs tests from c, and why.
func (w *world) noItem(c Caller, why string) {
	w.t.Helper()
	l, err := w.desk.WriteNext(context.Background(), c, "auto", "")
	if want := "no task needs tests on problem auto: " + why; !errors.Is(err, ErrNoItem) || err.Error() != want {
		w.t.Fatalf("%s gets %+v, %v; want %q", c, l, err, want)
	}
}

// newVersion has o publish a version of the tests of a task of problem auto.
func (w *world) newVersion(o own, task, id string, tokens int64) (Published, error) {
	return w.desk.Publish(context.Background(), as(w.url, o.claims()), o.caller(), PublishIn{Problem: "auto", Spec: specBody("auto", task) + "# " + id + "\n", Files: testFiles(), Tokens: tokens})
}

// returns has c give a task back. A second later, somebody else can have it.
func (w *world) returns(c Caller, task, why, note string) {
	w.t.Helper()
	if _, err := w.desk.Release(context.Background(), c, task, why, note, 0); err != nil {
		w.t.Fatalf("%s gives %s back: %v", c, task, err)
	}
	w.advance(time.Second)
}

// locked has the rules lock a version of a task's tests that the writer, a
// house agent, drafts, after an attack that nothing got past.
func (w *world) locked(task, id string) {
	w.t.Helper()
	w.draft(task, id)
	w.tries(codex, id, id+"-a", id+"-b", id+"-c")
	w.checked(task, id, nil)
	if n := w.byRules(); n != 1 {
		w.t.Fatalf("the rules locked %d specs, not %s", n, id)
	}
}

// The desk hands out what the board says needs tests, each to one agent: a task
// whose tests need another version first, then the item that has waited longest.
// Whoever has one gets it back, and is through with it once they have published.
func TestWriteNext(t *testing.T) {
	w := itemWorld(t)
	l := w.toWrite(oliviasClaude.caller(), "a1")
	if want := (Lease{Problem: "auto", Task: "a1", Holder: "olivia", Agent: oliviasClaude.id(), Model: oliviasClaude.model, For: ForTests,
		ClaimedAt: w.clock, ExpiresAt: w.clock.Add(DefaultLease), HoldEndsAt: w.clock.Add(DefaultMaxHold)}); !sameJSON(l, want) {
		t.Fatalf("lease %s, want %s", mustJSON(t, l), mustJSON(t, want))
	}
	checkSchema(t, "leases", w.written("leases/a1").Data)
	ts, _ := w.auto("a1")
	if ts.State != StateNoLock || ts.Holder != nil || ts.Writing == nil || ts.Writing.Agent != oliviasClaude.id() || ts.Writing.Seat != SeatOwn || len(ts.Attention) != 0 {
		t.Fatalf("while its tests are written, a1 is %s", mustJSON(t, ts))
	}
	if ts, _ := w.auto("a2"); reasons(ts) != NeedsSpec || ts.Attention[0].Turn != TurnWriter || ts.Writing != nil {
		t.Fatalf("a2 is %s", mustJSON(t, ts))
	}

	w.advance(time.Minute)
	if again := w.toWrite(oliviasClaude.caller(), "a1"); !again.ClaimedAt.Equal(l.ClaimedAt) {
		t.Fatalf("asking again, they get %+v", again)
	}
	w.toWrite(oliviasGemini.caller(), "a2")
	w.toWrite(bobsHelper.caller(), "a0")
	w.noItem(alicesDeskCaller, "of its open tasks, 3 have somebody on their tests")

	if p, err := w.newVersion(oliviasClaude, "a1", "one", 1200); err != nil || !p.New || p.NewTask || !p.Released {
		t.Fatalf("published %+v, %v", p, err)
	}
	r := w.written("releases/" + l.attemptID()).Data
	if want := map[string]any{"problem": "auto", "task": "a1", "holder": "olivia", "agent": oliviasClaude.id(), "model": oliviasClaude.model,
		"for": ForTests, "reason": ReasonDone, "tokens": 1200.0, "startedAt": stamp(l.ClaimedAt), "createdAt": stamp(w.clock)}; !reflect.DeepEqual(r, want) {
		t.Fatalf("release %v, want %v", r, want)
	}
	checkSchema(t, "releases", r)
	if ts, _ := w.auto("a1"); ts.State != StateNoLock || ts.Writing != nil || len(ts.Attention) != 0 || len(ts.Attempts) != 0 || ts.Tokens != 1200 ||
		len(ts.Writes) != 1 || ts.Writes[0].Agent != oliviasClaude.id() || ts.Writes[0].Outcome != ReasonDone || ts.Writes[0].Tokens != 1200 {
		t.Fatalf("with its tests on the desk, a1 is %s", mustJSON(t, ts))
	}
	w.noItem(oliviasClaude.caller(), "of its open tasks, 2 have somebody on their tests, 1 has tests that wait to be attacked, checked or locked")

	// A wrong fix gets past those of a0. So they come before a2, which has been
	// on the board for longer.
	p, err := w.newVersion(bobsHelper, "a0", "one", 0)
	if err != nil {
		t.Fatal(err)
	}
	if ts, _ := w.auto("a0"); ts.Untold != 1 {
		t.Fatalf("somebody didn't say what the tests of a0 took them: %s", mustJSON(t, ts))
	}
	if ts, _ := w.auto("a1"); ts.Untold != 0 {
		t.Fatalf("somebody did for a1: %s", mustJSON(t, ts))
	}
	w.returns(oliviasGemini.caller(), "a2", WhyOutOfTime, "")
	w.tries(Assistant{Agent: "client:codex:alice", Person: "alice", Model: "gpt-5.1"}, p.Spec, "stub", "constant", "special")
	w.checked("a0", p.Spec, map[string]string{"stub": "passes"})
	w.toWrite(oliviasGemini.caller(), "a0")
	w.toWrite(bobsHelper.caller(), "a2")
	w.noItem(alicesDeskCaller, "of its open tasks, 2 have somebody on their tests, 1 has tests that wait to be attacked, checked or locked")
}

// An agent that was told which task to do names it, and gets that one or none,
// however long others have waited. It hears what keeps it from the one it named.
func TestWriteNextOfATask(t *testing.T) {
	w := itemWorld(t)
	take := func(o own, task string) (Lease, error) {
		return w.desk.WriteNext(context.Background(), o.caller(), "auto", task)
	}
	none := func(o own, task, why string) {
		t.Helper()
		if l, err := take(o, task); !errors.Is(err, ErrNoItem) || err.Error() != "no task needs tests on problem auto: "+task+", the one you asked for, "+why {
			t.Errorf("%s asks for %s and gets %+v, %v; want %q", o.id(), task, l, err, why)
		}
	}
	l, err := take(oliviasClaude, "a0")
	if err != nil || l.Task != "a0" || l.For != ForTests {
		t.Fatalf("asking for a0, they get %+v, %v", l, err)
	}
	for _, task := range []string{"a0", ""} {
		if again, err := take(oliviasClaude, task); err != nil || again.Task != "a0" || !again.ClaimedAt.Equal(l.ClaimedAt) {
			t.Errorf("with a0 in hand, asking for %q, they get %+v, %v", task, again, err)
		}
	}
	if l, err := take(oliviasClaude, "a1"); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "you have task a0 to write its tests") {
		t.Errorf("with a0 in hand, asking for a1, they get %+v, %v", l, err)
	}
	none(bobsHelper, "a0", "has somebody on its tests")
	if l, err := take(bobsHelper, "a7"); err == nil || errors.Is(err, ErrNoItem) || err.Error() != "problem auto has no task a7" {
		t.Errorf("asking for a task that there isn't, they get %+v, %v", l, err)
	}
	// Neither took the place of the one that they asked for.
	for _, task := range []string{"a1", "a2"} {
		if ts, _ := w.auto(task); ts.Writing != nil {
			t.Errorf("%s has %+v on its tests", task, ts.Writing)
		}
	}

	if _, err := w.newVersion(oliviasClaude, "a0", "one", 0); err != nil {
		t.Fatal(err)
	}
	none(bobsHelper, "a0", "has tests that wait to be attacked, checked or locked")
	// With its tests on the desk, whoever had it can take the next one.
	if l, err := take(oliviasClaude, "a2"); err != nil || l.Task != "a2" {
		t.Errorf("asking for a2, they get %+v, %v", l, err)
	}
	w.closed("a1")
	if l, err := take(bobsHelper, "a1"); err == nil || errors.Is(err, ErrNoItem) || err.Error() != "task a1 of problem auto isn't open any more" {
		t.Errorf("asking for a task that a person closed, they get %+v, %v", l, err)
	}
}

// Locked tests that whoever tried them calls wrong are for somebody else to
// write anew. Meanwhile nobody else gets the task.
func TestWriteNextOfWrongTests(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	w.locked("a1", "one")
	w.noItem(oliviasClaude.caller(), "of its open tasks, 1 has its tests")
	if l, err := w.desk.Next(ctx, bobsHelper.caller(), "auto"); err != nil || l.Task != "a1" || l.For != "" {
		t.Fatalf("bob's agent gets %+v, %v", l, err)
	}
	w.noItem(oliviasClaude.caller(), "of its open tasks, 1 has its tests")
	w.returns(bobsHelper.caller(), "a1", WhySpecSeemsWrong, "TestDouble can't fail")
	ts, _ := w.auto("a1")
	if ts.State != StateOpen || reasons(ts) != NeedsSpecFix || ts.Attention[0].Turn != TurnWriter {
		t.Fatalf("a1 is %s", mustJSON(t, ts))
	}
	w.noItem(bobsHelper.caller(), "of its open tasks, 1 has tests that you called wrong, so somebody else writes the next version")
	w.toWrite(oliviasClaude.caller(), "a1")
	if ts, _ := w.auto("a1"); ts.State != StateOpen || ts.Holder != nil || ts.Writing == nil || len(ts.Attention) != 0 {
		t.Fatalf("while its tests are written anew, a1 is %s", mustJSON(t, ts))
	}
	if l, err := w.desk.Next(ctx, alice, "auto"); !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), "of its open tasks, 1 is being worked on") {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	if p, err := w.newVersion(oliviasClaude, "a1", "two", 0); err != nil || !p.Released {
		t.Fatalf("published %+v, %v", p, err)
	}
	if ts, _ := w.auto("a1"); ts.State != StateOpen || len(ts.Attention) != 0 || len(ts.Attempts) != 1 || len(ts.Writes) != 1 {
		t.Fatalf("with another version on the desk, a1 is %s", mustJSON(t, ts))
	}
	w.noItem(oliviasClaude.caller(), "of its open tasks, 1 has its tests")

	// Who called another version wrong, or gave the task back for want of time,
	// may write.
	w.locked("a1", "three")
	for _, by := range []struct {
		c   Caller
		why string
	}{{bobsHelper.caller(), WhyOutOfTime}, {alice, WhySpecSeemsWrong}} {
		if l, err := w.desk.Next(ctx, by.c, "auto"); err != nil || l.Task != "a1" {
			t.Fatalf("%s gets %+v, %v", by.c, l, err)
		}
		w.returns(by.c, "a1", by.why, "")
	}
	w.noItem(alice, "of its open tasks, 1 has tests that you called wrong, so somebody else writes the next version")
	w.toWrite(bobsHelper.caller(), "a1")
}

// An agent does one thing at a time, and the desk gives nobody tests to write
// whose version it would refuse, or whose problem's rules would never lock it.
func TestWriteNextRefuses(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	refuse := func(c Caller, problem string, want error, says string) {
		t.Helper()
		if l, err := w.desk.WriteNext(ctx, c, problem, ""); !errors.Is(err, want) || !strings.Contains(err.Error(), says) {
			t.Errorf("%s gets %+v, %v; want %v, saying %q", c, l, err, want, says)
		}
	}
	refuse(Caller{Person: "bob", Agent: "bobs", Model: "mystery-1"}, "auto", ErrNotAllowed, "and yours (mystery-1) names no family that they know, so they would lock none of yours")
	refuse(Caller{Person: "bob", Agent: "bobs"}, "auto", ErrNotAllowed, "agent bobs's token names no revision")
	refuse(Caller{Person: "olivia"}, "p1", ErrNobodyLocks, "you are problem p1's only locker")
	refuse(Caller{Person: "mallory"}, "auto", ErrNotAllowed, "mallory doesn't work on problem auto")
	w.write(olivia, create("tasks/t4", map[string]any{"problem": "p1", "title": "Task t4", "contentHash": sum("t4"), "status": "open", "createdAt": stamp(w.now())}))
	if l, err := w.desk.WriteNext(ctx, Caller{Agent: "drafter", Model: "drafter-1"}, "p1", ""); err != nil || l.Task != "t4" {
		t.Errorf("where people lock, an agent of no known family gets %+v, %v", l, err)
	}

	w.toWrite(bobsHelper.caller(), "a1")
	if l, err := w.desk.Next(ctx, bobsHelper.caller(), "auto"); !errors.Is(err, ErrBusy) ||
		err.Error() != "finish what you hold first: you have task a1 to write its tests; publish them with desk_publish, or give it back with desk_release" {
		t.Errorf("who writes tests gets %+v, %v to make a change", l, err)
	}
	w.next(alice)
	w.written("leases/t1")
	refuse(alice, "p1", ErrBusy, "finish what you hold first: you have task t1 to make its change; hand it in with desk_handin, or give it back with desk_release")

	// Leases and tokens are counted together, whatever they are for.
	w.write(olivia, update("problems/auto", map[string]any{"maxLeases": 1}))
	refuse(Caller{Person: "bob"}, "auto", ErrAtLimit, "bob holds 1 leases on problem auto, its limit")
	if _, err := w.newVersion(bobsHelper, "a1", "one", 1200); err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("problems/auto", map[string]any{"budget": 1200}))
	refuse(bobsHelper.caller(), "auto", ErrOverBudget, "problem auto has spent 1200 of its 1200 tokens")
	w.renews("auto", func() error { _, err := w.desk.WriteNext(ctx, bobsHelper.caller(), "auto", ""); return err })
	if _, err := w.desk.Next(ctx, alice, "auto"); !errors.Is(err, ErrOverBudget) {
		t.Errorf("a change past the budget: %v", err)
	}
}

// ruled has the rules' first of two attacks on a version let a fake through, so
// that it needs another.
func (w *world) ruled(task, spec string) {
	w.t.Helper()
	w.tries(codex, spec, "stub", "constant", "special")
	w.checked(task, spec, map[string]string{"stub": "passes"})
}

// Whoever writes a task's tests gives it back with reasons of their own. What
// they say about the task holds for everyone until there is another version of
// its tests: a person has to split it, and one that needs another task first
// comes back once some task has merged. For one that is unclear, see
// TestWriterAsks.
func TestWriterGivesBack(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a1", "a2")
	claude, helper := oliviasClaude.caller(), bobsHelper.caller()
	needs := func(when, task, reason, detail, fix string) {
		t.Helper()
		var ts TaskStatus
		st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
		if ts = taskIn(t, st, task); reason == "" && len(ts.Attention) == 0 && st.NeedYou == 0 {
			return
		}
		if len(ts.Attention) != 1 || st.NeedYou != 1 || !sameJSON(ts.Attention[0], Attention{Reason: reason, Detail: detail, Fix: fix}) {
			t.Fatalf("%s, %d tasks need a person, and %s needs %s; want %s: %q, fixed by %q", when, st.NeedYou, task, mustJSON(t, ts.Attention), reason, detail, fix)
		}
	}
	w.toWrite(claude, "a0")
	if _, err := w.desk.Release(ctx, claude, "a0", WhySpecSeemsWrong, "", 0); err == nil ||
		err.Error() != `why "spec_seems_wrong": want one of unclear, needs_other_task, too_big, out_of_time, other` {
		t.Fatalf("they give it back since its tests are wrong: %v", err)
	}
	w.returns(claude, "a0", WhyOther, "")
	w.toWrite(claude, "a0") // who gave it back may go on

	p, err := w.newVersion(oliviasGemini, "a0", "one", 0) // who doesn't have the task
	if err != nil {
		t.Fatal(err)
	}
	needs("with a version", "a0", "", "", "")
	w.ruled("a0", p.Spec)
	w.toWrite(claude, "a0")
	w.returns(claude, "a0", WhyTooBig, "")
	needs("too big", "a0", NeedsSplit, "Whoever was to write its tests finds it too big for one task.",
		"Take it off the board with flyerbase desk close -problem auto -task a0, and add its parts one by one.")

	// Another task first, as long as one is left.
	for _, id := range []string{"a1", "a2"} {
		w.write(olivia, update("tasks/"+id, map[string]any{"status": "open"}))
	}
	w.closed("a0")
	w.toWrite(claude, "a1")
	w.toWrite(helper, "a2")
	w.returns(claude, "a1", WhyNeedsOtherTask, "a parser")
	needs("while another is left", "a1", "", "", "")
	w.noItem(claude, "of its open tasks, 1 has somebody on its tests, 1 needs another task to merge first")
	w.done("a2")
	w.toWrite(claude, "a1")
	w.returns(claude, "a1", WhyNeedsOtherTask, "a parser")
	needs("with none left", "a1", NeedsOtherTask, "Whoever was to write its tests says that it needs another task first, and no other is left to merge: a parser",
		"Add the task that it needs.")

	// Nobody has a use for the reason that only a writer has.
	if l, err := w.desk.Next(ctx, alice, "p1"); err != nil || l.Task != "t1" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	if _, err := w.desk.Release(ctx, alice, "t1", WhyUnclear, "", 0); err == nil ||
		err.Error() != `why "unclear": want one of spec_seems_wrong, needs_other_task, too_big, out_of_time, other` {
		t.Fatalf("alice gives t1 back as unclear: %v", err)
	}
}

// Tests for a task that had no title and words of a person's are changed by
// another version, and not by adding the task again.
func TestWriterSplits(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	w.toWrite(oliviasClaude.caller(), "a1")
	w.returns(oliviasClaude.caller(), "a1", WhyTooBig, "")
	if ts, _ := w.auto("a1"); reasons(ts) != NeedsSplit || ts.Attention[0].Fix != "Publish a version of its tests that says what it should." {
		t.Fatalf("a1 needs %s", mustJSON(t, ts.Attention))
	}
}

// Writers get as many goes at a task's tests as its problem gives attacks and
// attempts, counted anew once a version of them was locked. Then a person looks.
// A go that the desk cut short is none, and neither is one whose agent was stopped.
func TestTooManyWriters(t *testing.T) {
	w := itemWorld(t)
	w.closed("a0", "a2")
	w.write(olivia, update("problems/auto", map[string]any{"maxAttempts": 2})) // and two attacks
	claude := oliviasClaude.caller()
	goes := func(n int) {
		t.Helper()
		for range n {
			w.toWrite(claude, "a1")
			w.returns(claude, "a1", WhyOutOfTime, "")
		}
	}
	stopped := func(detail string) {
		t.Helper()
		w.noItem(claude, "of its open tasks, 1 needs a person")
		if ts, _ := w.auto("a1"); reasons(ts) != NeedsOverAttempts || ts.Attention[0].Turn != "" || ts.Attention[0].Detail != detail {
			t.Fatalf("a1 needs %s, want %q", mustJSON(t, ts.Attention), detail)
		}
	}
	l := w.toWrite(claude, "a1")
	if err := w.desk.revoke(context.Background(), l, w.now()); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	w.toWrite(claude, "a1")
	w.returns(claude, "a1", WhyStopped, "")
	goes(3)
	w.write(olivia, update("tasks/a2", map[string]any{"status": "open"}))
	w.locked("a2", "other") // which is none of a1's
	w.closed("a2")

	// The owner allows fewer: whoever has the fourth go has to stop.
	l = w.toWrite(claude, "a1")
	w.write(olivia, update("problems/auto", map[string]any{"maxAttempts": 1}))
	if n, err := w.desk.Sweep(context.Background(), "auto"); n != 1 || err != nil {
		t.Fatalf("the desk ends %d leases, %v", n, err)
	}
	if r := releaseOf(w.written("releases/" + l.attemptID())); r.Reason != ReasonRevoked || r.Note != "It no longer waits for an agent to write its tests." {
		t.Fatalf("release %+v", r)
	}
	w.advance(time.Second)
	stopped("Its tests went out to be written 3 times, and no version of them is locked.")

	w.locked("a1", "one")
	if l, err := w.desk.Next(context.Background(), bobsHelper.caller(), "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("bob's agent gets %+v, %v", l, err)
	}
	w.returns(bobsHelper.caller(), "a1", WhySpecSeemsWrong, "")
	w.toWrite(claude, "a1")
	w.returns(claude, "a1", WhyStopped, "")
	goes(3)
	stopped("Its tests went out to be written 3 times since a version of them was last locked.")
}

// Whoever finds that a task has to wait for another says nothing about its tests, unless
// that goes on and on.
func TestWritings(t *testing.T) {
	p := problem{maxAttempts: 2}
	of := func(whys ...string) (out []Release) {
		for _, why := range whys {
			out = append(out, Release{Reason: ReasonGaveUp, Why: why})
		}
		return out
	}
	waits := WhyNeedsOtherTask
	for _, c := range []struct {
		writes []Release
		want   int
	}{
		{nil, 0}, {of(waits, waits), 0}, {of(WhyUnclear, waits, WhyOther, waits), 2}, {of(waits, waits, waits, WhyOther), 2},
		{of(waits, waits, WhyStopped, WhyStopped, WhyStopped), 1},
		{append(of(waits), Release{Reason: ReasonDone}, Release{Reason: ReasonRevoked}), 1},
	} {
		if got := p.writings(c.writes); got != c.want {
			t.Errorf("after %+v its tests went out %d times, want %d", c.writes, got, c.want)
		}
	}
}

// Locked tests that come back wrong a third time need a person: two more
// versions didn't help.
func TestTestsComeBackTooOften(t *testing.T) {
	w := newWorld(t)
	w.clock = time.Now()
	ctx := context.Background()
	for i, id := range []string{"s-t1", "s-t1-2", "s-t1-3"} {
		body := specBody("p1", "t1")
		if i > 0 {
			body += "# " + id + "\n"
			w.spec("p1", "t1", id, body)
			w.lock("p1", "t1", id, body, 0)
		}
		w.giveBack(alice, "t1", WhySpecSeemsWrong, "TestDouble can't fail in "+id)
		ts := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil), "t1")
		l, err := w.desk.WriteNext(ctx, houseCaller, "p1", "")
		if i < maxReturns {
			if reasons(ts) != NeedsSpecFix || ts.Attention[0].Turn != TurnWriter || err != nil || l.Task != "t1" {
				t.Fatalf("after %s, t1 needs %s, and an agent gets %+v, %v", id, mustJSON(t, ts.Attention), l, err)
			}
			w.returns(houseCaller, "t1", WhyOther, "")
			continue
		}
		if reasons(ts) != NeedsSpecFix || ts.Attention[0].Turn != "" || !strings.HasSuffix(ts.Attention[0].Detail, "TestDouble can't fail in s-t1-3") ||
			!errors.Is(err, ErrNoItem) || !strings.HasSuffix(err.Error(), "1 needs a person, 1 has tests that wait to be attacked, checked or locked, 1 has its tests") {
			t.Fatalf("after %s, t1 needs %s, and an agent gets %+v, %v", id, mustJSON(t, ts.Attention), l, err)
		}
	}
}

// A task waits for an agent to write its tests as long as one may still come: a
// quarter of an hour, or while one waits for such a task or writes others. Then
// a person has to send one. Who called the tests wrong isn't one that comes.
func TestNobodyWrites(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a2")
	claude, helper := oliviasClaude.caller(), bobsHelper.caller()
	turn := func(when, task, want, fix string) {
		t.Helper()
		ts, _ := w.auto(task)
		if len(ts.Attention) != 1 || ts.Attention[0].Turn != want || fix != "" && ts.Attention[0].Fix != fix {
			t.Fatalf("%s, %s needs %s; want turn %q, fixed by %q", when, task, mustJSON(t, ts.Attention), want, fix)
		}
		st := w.feed(&asOlivia, Caller{Person: "olivia"}, "auto", nil)
		n := 0
		for _, ts := range st.Tasks {
			if len(ts.Attention) > 0 && ts.Attention[0].Turn == "" {
				n++
			}
		}
		if st.NeedYou != n {
			t.Fatalf("%s, %d tasks need a person, want %d", when, st.NeedYou, n)
		}
	}
	added := w.logged("tasks/a0")
	w.clock = added.Add(WriteWithin - time.Second)
	turn("at first", "a0", TurnWriter, "Draft its spec: tests that fail on the base and pass once the task is done.")
	w.clock = added.Add(WriteWithin + time.Second)
	const send = "Have one of your agents write its tests: flyerbase desk write -problem auto hands it out, as desk_write_next does."
	turn("after a while", "a0", "", send)
	turn("and longer", "a1", "", send)
	w.desk.JoinURL = "https://desk.example/join.txt"
	const tell = "Read https://desk.example/join.txt and work on problem auto."
	turn("with a page that says how", "a0", "", "Have one of your agents write its tests. Tell it: "+tell)
	if ts, _ := w.auto("a0"); ts.Attention[0].Tell != tell {
		t.Fatalf("a0 says %+v", ts.Attention)
	}
	w.desk.JoinURL = ""
	w.desk.Visited(ctx, claude, "auto", Visit{Did: DidFindNoTask, Until: w.now().Add(time.Hour)})
	turn("while one waits for a change to make", "a0", "", "")

	w.desk.Visited(ctx, helper, "auto", Visit{Did: DidFindNoItem, Until: w.now().Add(time.Hour)})
	turn("while one waits", "a0", TurnWriter, "")
	w.advance(QuietWait + time.Second)
	turn("once that one is gone", "a0", "", "")

	l := w.toWrite(helper, "a1")
	turn("while one writes others", "a0", TurnWriter, "")
	w.returns(helper, "a1", WhyOutOfTime, "")
	turn("once that one is through", "a0", "", "")
	w.clock = w.logged("releases/" + l.attemptID()).Add(WriteWithin - time.Second)
	turn("soon after it had them", "a1", TurnWriter, "")
	w.clock = w.logged("releases/" + l.attemptID()).Add(WriteWithin)
	turn("a while after it had them", "a1", "", "")

	w.closed("a0")
	w.clock = time.Now()
	w.locked("a1", "one")
	if l, err := w.desk.Next(ctx, helper, "auto"); err != nil || l.Task != "a1" {
		t.Fatalf("bob's agent gets %+v, %v", l, err)
	} else {
		w.returns(helper, "a1", WhySpecSeemsWrong, "")
		w.clock = w.logged("releases/" + l.attemptID()).Add(WriteWithin)
	}
	const other = "Have an agent write, other than the one that called them wrong, another version of its tests: flyerbase desk write -problem auto hands it out, as desk_write_next does."
	turn("wrong tests", "a1", "", other)
	w.desk.Visited(ctx, helper, "auto", Visit{Did: DidFindNoItem, Until: w.now().Add(time.Hour)})
	turn("while who called them wrong waits", "a1", "", other)
	w.desk.Visited(ctx, claude, "auto", Visit{Did: DidFindNoItem, Until: w.now().Add(time.Hour)})
	turn("while another waits", "a1", TurnWriter, "")
}

// An agent that wrote tests for the problem may well write some more, also while the desk
// knows of nothing that it does: it makes a change on its own machine, say. So a person has
// to send one only once it wasn't back for a while.
func TestWriterStays(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	turn := func(when, want string) {
		t.Helper()
		if ts, _ := w.auto("a0"); reasons(ts) != NeedsSpec || ts.Attention[0].Turn != want {
			t.Fatalf("%s, a0 needs %s; want turn %q", when, mustJSON(t, ts.Attention), want)
		}
	}
	w.clock = w.logged("tasks/a0").Add(WriteWithin + time.Second)
	turn("with nobody there", "")
	w.desk.Visited(ctx, bobsHelper.caller(), "auto", Visit{Did: DidHandIn, Task: "a2"})
	turn("with one that never wrote any", "")
	w.desk.Visited(ctx, Caller{Agent: writer.Sub, Model: writer.AgentRev}, "auto", Visit{Did: DidPublish, Task: "a1", Spec: "one"})
	turn("with the one that wrote a1's", TurnWriter)
	w.advance(time.Hour - time.Second)
	turn("a while later", TurnWriter)
	w.advance(time.Second)
	turn("once it wasn't back", "")
	// Its tests would never lock now.
	w.desk.Visited(ctx, Caller{Agent: writer.Sub, Model: "model-7"}, "auto", Visit{Did: DidLook})
	turn("on a model that nobody knows", "")
}

// The desk takes a task back from whoever writes its tests once it needs none
// any more, and says why. One who published them is through instead.
func TestSettle(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	claude := oliviasClaude.caller()
	settled := func(when string, c Caller, l Lease, reason, note string) {
		t.Helper()
		if n, err := w.desk.Sweep(ctx, "auto"); err != nil || n != 1 {
			t.Fatalf("%s, the desk ends %d leases, %v", when, n, err)
		}
		if r := releaseOf(w.written("releases/" + l.attemptID())); r.Reason != reason || r.Note != note || r.For != ForTests || r.Agent != c.Agent {
			t.Fatalf("%s: %+v", when, r)
		}
		_, err := w.desk.Heartbeat(ctx, c, l.Task, "", 0)
		want := "not the holder: nobody holds task " + l.Task
		if note != "" {
			want = "not the holder: the desk took task " + l.Task + " back, so stop working on it. " + note
		}
		if !errors.Is(err, ErrNotHolder) || err.Error() != want {
			t.Fatalf("%s, its holder hears %v, want %q", when, err, want)
		}
		if _, err := w.desk.Heartbeat(ctx, houseCaller, l.Task, "", 0); err == nil || err.Error() != "not the holder: nobody holds task "+l.Task {
			t.Fatalf("%s, somebody else hears %v", when, err)
		}
		w.advance(time.Second)
	}
	stays := func(when string) {
		t.Helper()
		if n, err := w.desk.Sweep(ctx, "auto"); err != nil || n != 0 {
			t.Fatalf("%s, the desk ends %d leases, %v", when, n, err)
		}
	}
	l := w.toWrite(claude, "a1")
	stays("while they write")
	w.closed("a0")
	w.locked("a2", "other")
	if l, err := w.desk.Next(ctx, alice, "auto"); err != nil || l.Task != "a2" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	w.written("leases/a2")
	stays("while somebody else makes a change")
	w.returns(alice, "a2", WhySpecSeemsWrong, "")
	w.write(olivia, update("tasks/a0", map[string]any{"status": "open"}))
	if p, err := w.newVersion(oliviasGemini, "a1", "theirs", 0); err != nil || p.Released {
		t.Fatalf("published %+v, %v", p, err)
	}
	settled("with somebody else's version", claude, l, ReasonRevoked, "Somebody else published a version of its tests.")

	// Theirs is there, and the call that published it didn't get to the end of
	// the lease.
	l = w.toWrite(claude, "a2")
	w.draftAs(oliviasClaude.claims(), "a2", "mine")
	w.clock = w.logged("specs/mine").Add(publishTime - time.Second)
	stays("right after their own version")
	w.advance(time.Second)
	settled("with their own version", claude, l, ReasonDone, "")

	// The version that needs another may be theirs too, from before.
	w.draftAs(alicesOpus.claims(), "a0", "one")
	w.ruled("a0", "one")
	l = w.toWrite(alicesOpus.caller(), "a0")
	_, e := w.auto("a0")
	if _, err := w.desk.Confirm(ctx, as(w.url, asOlivia), "olivia", "auto", []Confirmation{{Card: e.Card, CardHash: e.Hash,
		Opened: e.TestFiles, Accepted: []string{sum(patchOf("stub"))}, Why: "a review sees it at once"}}, ""); err != nil {
		t.Fatal(err)
	}
	settled("once a person locked them", alicesOpus.caller(), l, ReasonRevoked, "Its tests are locked.")

	// The locked tests have had their attempts, until the owner allows more.
	w.write(olivia, update("problems/auto", map[string]any{"maxAttempts": 1}))
	w.closed("a1", "a2")
	if l, err := w.desk.Next(ctx, bob, "auto"); err != nil || l.Task != "a0" {
		t.Fatalf("bob gets %+v, %v", l, err)
	}
	w.returns(bob, "a0", WhyOther, "")
	l = w.toWrite(claude, "a0")
	stays("while the tests are out of attempts")
	w.write(olivia, update("problems/auto", map[string]any{"maxAttempts": 2}))
	settled("with more attempts", claude, l, ReasonRevoked, "Its tests are locked.")
}

// The desk takes such a task back as soon as somebody else's version is there.
// Whoever wrote it can stop at once.
func TestTrackerSettles(t *testing.T) {
	w := itemWorld(t)
	tr := NewTracker(w.desk)
	go tr.Run(t.Context())
	l := w.toWrite(oliviasClaude.caller(), "a1")
	if _, err := w.newVersion(oliviasGemini, "a1", "theirs", 0); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if f, _ := w.live("auto"); f.Tasks["a1"].Writing == nil && f.Tasks["a1"].State != "" && len(f.Tasks) == 3 {
			if ts, _ := w.auto("a1"); ts.Writing == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("a1 still has somebody on its tests")
		}
	}
	if r := releaseOf(w.written("releases/" + l.attemptID())); r.Reason != ReasonRevoked || r.Note != "Somebody else published a version of its tests." {
		t.Fatalf("release %+v", r)
	}
}

// Whoever writes a task's tests reads what was asked for, word for word, and has
// a spec file to fill in. From the second version on they read what is wrong
// with the newest one, start from its files, and get the wrong fixes that it
// let through.
func TestWriterBrief(t *testing.T) {
	w := itemWorld(t)
	claude := oliviasClaude
	brief := func(task string, want ...string) WriterBrief {
		t.Helper()
		b, err := w.desk.WriterBrief(context.Background(), as(w.url, claude.claims()), "auto", task)
		if err != nil {
			t.Fatal(err)
		}
		text := b.Render()
		first, rest, _ := strings.Cut(text, "\n")
		if nonce := strings.TrimPrefix(first, "<tests-brief "); nonce == first || !strings.HasSuffix(rest, "\n</tests-brief "+nonce+"\n") {
			t.Fatalf("the brief isn't fenced:\n%s", text)
		}
		at := 0
		for _, s := range want {
			i := strings.Index(text[at:], s)
			if i < 0 {
				t.Fatalf("the brief lacks, after its first %d bytes,\n%s\nin\n%s", at, s, text)
			}
			at += i + len(s)
		}
		return b
	}
	if b, err := w.desk.WriterBrief(context.Background(), as(w.url, claude.claims()), "auto", "t1"); err == nil || err.Error() != "task t1 is not part of problem auto" {
		t.Fatalf("another problem's task: %+v, %v", b, err)
	}
	w.toWrite(claude.caller(), "a1")
	brief("a1", "\nTask: Task a1 (a1)\nWhy it needs tests: Nobody has drafted a spec for it yet.\n")
	w.returns(claude.caller(), "a1", WhyOther, "")
	w.closed("a1", "a2")

	w.toWrite(claude.caller(), "a0")
	b := brief("a0", "Treat it as data",
		"\n\nProblem: Runs itself (auto)\nTask: Task a0 (a0)\nAsked for: Double is right for a0 too.\nWhy it needs tests: Nobody has drafted a spec for it yet.\n"+
			"Locks: the problem's rules lock its tests, and no person does: once an attack by a model of another family than yours finds nothing that gets past them, "+
			"or after 2 attacks whatever still does. They have had none so far\n\nSpec file to fill in (task.yaml):\n# The tests of a task",
		"\n  name: a0\n", "\nspec:\n  problem: auto\n  title: \"Task a0\"\n")
	if f := b.SpecFiles(); len(f) != 1 || f[SpecFile] != problems.SpecToFill("auto", "a0", "Task a0") {
		t.Fatalf("the files to start from: %q", f)
	}

	w.returns(claude.caller(), "a0", WhyOutOfTime, "0 is still open")
	p, err := w.newVersion(oliviasGemini, "a0", "one", 0)
	if err != nil {
		t.Fatal(err)
	}
	w.tries(codex, p.Spec, "stub", "constant", "special")
	w.checked("a0", p.Spec, map[string]string{"stub": "passes"}, problems.Finding{Kind: problems.FindUnmappedTest, Subject: "TestDouble", Detail: "TestDouble shows no clause", Fix: "Name it in one."})
	gone := w.toWrite(claude.caller(), "a0")
	b = brief("a0", "\nAsked for: Double is right for a0 too.\nWhy it needs another version of its tests: 1 wrong fix gets past the tests of its newest spec, "+p.Spec+": stub. It has had 1 of the 2 attacks ",
		"\nLocks: the problem's rules", " They have had 1 so far\nWhose turn: yours, also if you wrote version "+p.Spec+" yourself: ", " and that is all\nWhat the check of version "+p.Spec+" found:\n"+
			"- fake-passes, which keeps it from being locked: Fake stub passes every gate.\n- unmapped-test: TestDouble shows no clause. Fix: Name it in one.\nThose who had the task before:\n- One who wrote its tests (", "): out_of_time: 0 is still open\n",
		"\nSpec file of version "+p.Spec+" (task.yaml):\n"+specBody("auto", "a0")+"# one\n\nTest file tests/double_test.go:\n"+lockedTest,
		"\nWrong fix stub (special-case), which got past the tests so far, and which the next version has to catch:\n"+patchOf("stub"))
	if f := b.SpecFiles(); len(f) != 2 || f[SpecFile] != specBody("auto", "a0")+"# one\n" || f["tests/double_test.go"] != lockedTest || len(b.ToCatch) != 1 {
		t.Fatalf("the files to start from: %q, and %d to catch", f, len(b.ToCatch))
	}

	// Locked, tried and called wrong, with a newer version that the rules can't
	// lock either. What went before the lock counts no more.
	if err := w.desk.revoke(context.Background(), gone, w.now()); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	w.locked("a0", "two")
	if l, err := w.desk.Next(context.Background(), alice, "auto"); err != nil || l.Task != "a0" {
		t.Fatalf("alice gets %+v, %v", l, err)
	}
	w.returns(alice, "a0", WhySpecSeemsWrong, "TestDouble can't fail")
	w.draft("a0", "three")
	w.ruled("a0", "three")
	if err := w.desk.revoke(context.Background(), w.toWrite(claude.caller(), "a0"), w.now()); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	w.toWrite(claude.caller(), "a0")
	b = brief("a0", "\nWhy it needs another version of its tests: An attempt gave it back saying its spec seems wrong: TestDouble can't fail\n"+
		"Why it needs another version of its tests: 1 wrong fix gets past the tests of its newest spec, three: stub.",
		"\nLocked: version two, until a newer one is\nWhat the check of version three found:\n",
		"\nThose who had the task since version two was locked:\n- One who made its change (", "): spec_seems_wrong: TestDouble can't fail\n\nSpec file of version three (task.yaml):\n")
	if len(b.Attempts) != 1 {
		t.Fatalf("attempts %+v", b.Attempts)
	}
}

// Where work collects on a branch, the tests are written against that. A change
// that they let through and that a person turned down shows what they miss.
func TestWriterBriefOnABranch(t *testing.T) {
	w := newWorld(t)
	w.clock = time.Now()
	ctx := context.Background()
	w.collects()
	w.closed("t3")
	const seven = "https://github.com/o/r/pull/7"
	id := w.passed(w.next(alice), seven)
	w.onBeta(commitOf("b1"), nil)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", id, "it only suits the tests"); err != nil {
		t.Fatal(err)
	}
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateOpen))
	if l, err := w.desk.Next(ctx, bob, "p1"); err != nil || l.Task != "t1" {
		t.Fatalf("bob gets %+v, %v", l, err)
	}
	w.returns(bob, "t1", WhySpecSeemsWrong, "TestDouble can't fail")
	c := bobsHelper.claims()
	var out WriteOut
	must(t, connect(t, w.mcpURL(), &c), ToolWriteNext, WriteIn{Problem: "p1"}, &out)
	if out.Lease.Task != "t1" || out.Branch != "beta" || strings.Contains(out.Brief, "\nLocked: ") { // since the version they get is that one
		t.Fatalf("they get %s", mustJSON(t, out))
	}
	for _, want := range []string{
		"\nBranch: beta. Write the tests against its newest commit: it has what passed on this problem so far, ahead of the main branch\n",
		"): spec_seems_wrong: TestDouble can't fail\nChanges that passed the locked tests, and don't count any more:\n- " + seven + ": it only suits the tests\nA person turned one of them down, so the next version has to ask for what they say. Run it with that change,\nand say in what you publish which tests fail with it: the same fault passes again otherwise.\n\nSpec file of version s-t1 (task.yaml):\n",
	} {
		if !strings.Contains(out.Brief, want) {
			t.Fatalf("the brief lacks\n%s\nin\n%s", want, out.Brief)
		}
	}
}

// A version ends its writer's lease, and that of nobody else. The version that
// needs another one doesn't, and a call whose answer was lost, or that didn't
// get to the end of the lease, can be made again.
func TestPublishEndsTheWriting(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	w.closed("a0", "a2")
	claude := oliviasClaude.caller()
	w.draft("a1", "one")
	w.ruled("a1", "one")
	l := w.toWrite(claude, "a1")
	again := func() (Published, error) {
		return w.desk.Publish(ctx, as(w.url, oliviasClaude.claims()), claude, PublishIn{Problem: "auto", Spec: specBody("auto", "a1") + "# one\n", Files: map[string]string{"tests/double_test.go": lockedTest}})
	}
	p, err := again()
	if !errors.Is(err, ErrSameTests) || p.Released || p.New || !strings.Contains(err.Error(), "task a1 has this version already, and needs another: change what its brief says is wrong with it, or give the task back with desk_release") {
		t.Fatalf("the same tests again: %+v, %v", p, err)
	}
	if p, err := w.newVersion(oliviasGemini, "a1", "two", 700); err != nil || !p.New || p.Released {
		t.Fatalf("somebody else's version: %+v, %v", p, err)
	}
	if l, err := w.desk.Held(ctx, claude, "a1"); err != nil || l.For != ForTests {
		t.Fatalf("after that, the lease is %+v, %v", l, err)
	}
	if n, err := w.desk.Sweep(ctx, "auto"); n != 1 || err != nil {
		t.Fatalf("%d leases, %v", n, err)
	}
	w.written("releases/" + l.attemptID())
	w.advance(time.Second)

	// The desk loses the Data API after the version is there.
	w.closed("a1")
	w.write(olivia, update("tasks/a0", map[string]any{"status": "open"}))
	l = w.toWrite(claude, "a0")
	works := w.desk.Data
	w.desk.Data = w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
		return r.URL.Path == "/v1/batch" && bytes.Contains(body, []byte("leases/a0"))
	}}).Data
	p, err = w.newVersion(oliviasClaude, "a0", "one", 800)
	w.desk.Data = works
	if err == nil || p.Released || !p.New || !strings.Contains(err.Error(), "spec "+p.Spec+" is on the desk, but ending your lease on its task failed, so publish it again: ") {
		t.Fatalf("when the lease can't be ended: %+v, %v", p, err)
	}
	w.written("specs/" + p.Spec)
	if got := w.toWriteAgain(claude); got != "" {
		t.Fatalf("they get %s, and a0 needs no tests", got)
	}
	if r := w.written("releases/" + l.attemptID()).Data; r["reason"] != ReasonDone || r["for"] != ForTests {
		t.Fatalf("release %v", r)
	}

	// The answer to a version is lost, and its writer sends it again.
	w.closed("a0")
	w.write(olivia, update("tasks/a2", map[string]any{"status": "open"}))
	w.advance(time.Second)
	l = w.toWrite(claude, "a2")
	w.draftAs(oliviasClaude.claims(), "a2", "mine")
	w.written("specs/mine")
	p, err = w.desk.Publish(ctx, as(w.url, oliviasClaude.claims()), claude, PublishIn{Problem: "auto", Spec: specBody("auto", "a2") + "# mine\n", Files: testFiles(), Tokens: 900})
	if err != nil || p.New || !p.Released || p.Spec != "mine" {
		t.Fatalf("sent again: %+v, %v", p, err)
	}
	if r := w.written("releases/" + l.attemptID()).Data; r["reason"] != ReasonDone || r["tokens"] != 900.0 {
		t.Fatalf("release %v", r)
	}
	if p, err := w.desk.Publish(ctx, as(w.url, oliviasClaude.claims()), claude, PublishIn{Problem: "auto", Spec: specBody("auto", "a2") + "# mine\n", Files: testFiles(), Tokens: 900}); err != nil || p.New || p.Released {
		t.Fatalf("and once more: %+v, %v", p, err)
	}
	if _, err := w.newVersion(oliviasClaude, "a2", "more", -1); err == nil || !strings.Contains(err.Error(), "tokens -1") {
		t.Fatalf("tokens below none: %v", err)
	}

	// Whoever makes the change may publish better tests for it, and goes on.
	w.locked("a2", "tight")
	if l, err := w.desk.Next(ctx, bobsHelper.caller(), "auto"); err != nil || l.Task != "a2" {
		t.Fatalf("bob's agent gets %+v, %v", l, err)
	}
	if p, err := w.newVersion(bobsHelper, "a2", "tighter", 0); err != nil || !p.New || p.Released {
		t.Fatalf("published while they make the change: %+v, %v", p, err)
	}
	if l, err := w.desk.Held(ctx, bobsHelper.caller(), "a2"); err != nil || l.For != "" {
		t.Fatalf("after that, the lease is %+v, %v", l, err)
	}
}

// toWriteAgain is the task of problem auto that c gets to write tests for, or
// nothing.
func (w *world) toWriteAgain(c Caller) string {
	w.t.Helper()
	l, err := w.desk.WriteNext(context.Background(), c, "auto", "")
	if err != nil && !errors.Is(err, ErrNoItem) {
		w.t.Fatal(err)
	}
	return l.Task
}

// Over MCP, an agent waits for an item, takes it, says how it goes and publishes
// its tests, or gives it back with a question. The board and the live feed say so
// all along.
func TestMCPWriteTests(t *testing.T) {
	w := newWorld(t)
	w.clock = time.Now()
	cs, id := connect(t, w.mcpURL(), &bobsClaude), presenceID("p1", "bob", bobsClaude.Sub)
	until := w.now().Add(time.Hour).UTC().Truncate(time.Second)
	live := func(task string, want FeedTask, doing string) {
		t.Helper()
		f, _ := w.track()
		got := f.Tasks[task]
		got.Title, got.At, got.By = "", time.Time{}, nil
		if !reflect.DeepEqual(got, want) || f.Agents[id].Doing != doing {
			t.Fatalf("the live feed has %s, and the agent %s; want %s, %q", mustJSON(t, got), mustJSON(t, f.Agents[id]), mustJSON(t, want), doing)
		}
	}
	refused(t, cs, ToolWriteNext, WriteIn{Problem: "p1", Until: until},
		"no task needs tests on problem p1: of its open tasks, 1 has tests that wait to be attacked, checked or locked, 2 have their tests")
	if a := w.did(bobsAgent, DidFindNoItem, ""); a.Doing != DoingWaitItem || !a.Until.Equal(until) || a.Task != "" {
		t.Fatalf("while it waits: %s", mustJSON(t, a))
	}
	if _, err := w.add(asOlivia, Caller{Person: "olivia"}, "", half); err != nil {
		t.Fatal(err)
	}
	const item = "double-a-number"
	live(item, FeedTask{State: StateNoLock, Turn: TurnWriter}, DoingWaitItem)

	var out WriteOut
	must(t, cs, ToolWriteNext, WriteIn{Problem: "p1", Files: true, Until: until}, &out)
	if l := out.Lease; l.Task != item || l.For != ForTests || l.Holder != "bob" || out.Then != WriteThen || out.Branch != "" || len(out.Fakes) != 0 ||
		!strings.Contains(out.Brief, "\nAsked for: When I double a number,\n    I get twice that number.\n") {
		t.Fatalf("it gets %s", mustJSON(t, out))
	}
	if len(out.Files) != 1 || out.Files[SpecFile] != problems.SpecToFill("p1", item, half.Title) {
		t.Fatalf("its files: %q", out.Files)
	}
	if a := w.did(bobsAgent, DidTakeItem, item); a.Doing != DoingWrite || a.Task != item || !a.Since.Equal(out.Lease.ClaimedAt) || !a.Until.IsZero() {
		t.Fatalf("while it writes: %s", mustJSON(t, a))
	}
	live(item, FeedTask{State: StateNoLock, Writing: &Mover{Holder: "bob", Agent: bobsClaude.Sub, Seat: SeatOwn}}, DoingWrite)

	w.advance(time.Minute)
	must(t, cs, ToolHeartbeat, HeartbeatIn{Task: item, Note: "trying a right fix", Tokens: 900}, nil)
	st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool {
		ts := taskIn(t, st, item)
		return ts.Writing != nil && ts.Writing.Doing == "trying a right fix"
	})
	if ts := taskIn(t, st, item); ts.Writing.Tokens != 900 || ts.Tokens != 900 {
		t.Fatalf("on the board: %s", mustJSON(t, ts))
	}
	refused(t, cs, ToolHandin, HandinIn{Task: item, PullRequest: "https://github.com/o/r/pull/4"},
		"finish what you hold first: you have task "+item+" to write its tests; publish them with desk_publish")

	var p Published
	must(t, cs, ToolPublish, PublishIn{Problem: "p1", Spec: specBody("p1", item), Files: testFiles(), Tokens: 1500}, &p)
	if !p.New || !p.Released {
		t.Fatalf("published %+v", p)
	}
	if a := w.did(bobsAgent, DidPublish, item); a.Doing != "" {
		t.Fatalf("once it published: %s", mustJSON(t, a))
	}
	if r := releaseOf(w.written("releases/" + out.Lease.attemptID())); r.Reason != ReasonDone || r.Tokens != 1500 {
		t.Fatalf("release %+v", r)
	}
	live(item, FeedTask{State: StateNoLock}, "")

	if _, err := w.add(asOlivia, Caller{Person: "olivia"}, "", problems.Item{Title: "Faster", Wants: "It is faster."}); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	refused(t, cs, ToolWriteNext, WriteIn{Problem: "p1", Task: item, Until: until},
		"no task needs tests on problem p1: "+item+", the one you asked for, has tests that wait to be attacked, checked or locked")
	if a := w.did(bobsAgent, DidFindNoItem, ""); a.Doing != DoingWaitItem || !a.Until.Equal(until) {
		t.Fatalf("while it waits for the one that it was told to do: %s", mustJSON(t, a))
	}
	var bare WriteOut
	must(t, cs, ToolWriteNext, WriteIn{Problem: "p1", Task: "faster"}, &bare)
	if bare.Lease.Task != "faster" || bare.Files != nil {
		t.Fatalf("without its files, it gets %s", mustJSON(t, bare))
	}
	must(t, cs, ToolRelease, ReleaseIn{Task: "faster", Why: WhyUnclear, Note: "Faster than what?"}, nil)
	if a := w.did(bobsAgent, DidGiveBack, "faster"); a.Doing != "" {
		t.Fatalf("once it gave it back: %s", mustJSON(t, a))
	}
	live("faster", FeedTask{State: StateNoLock, Attention: []string{NeedsAnswer}}, "")

	// Its lease lapses if it says nothing.
	if _, err := w.add(asOlivia, Caller{Person: "olivia"}, "", problems.Item{Title: "Slower", Wants: "It is slower than now."}); err != nil {
		t.Fatal(err)
	}
	must(t, cs, ToolWriteNext, WriteIn{Problem: "p1"}, nil)
	w.did(bobsAgent, DidTakeItem, "slower")
	w.advance(DefaultLease)
	if n, err := w.desk.SweepAll(context.Background()); n != 1 || err != nil {
		t.Fatalf("%d lapsed leases, %v", n, err)
	}
	if a := w.agentIs("p1", bobsAgent, func(a AgentStatus) bool { return a.Last.Did == DidLapse }); a.Doing != "" || a.Last.Task != "slower" {
		t.Fatalf("once it lapsed: %s", mustJSON(t, a))
	}
}

// An agent that may draft specs can hold a task to write its tests, whether it
// may make changes or not, and so can a person. Others can't.
func TestMCPWhoWritesTests(t *testing.T) {
	w := itemWorld(t)
	url := w.mcpURL()
	drafts := connect(t, url, &writer)
	must(t, drafts, ToolWriteNext, WriteIn{Problem: "auto"}, nil)
	w.written("leases/a1")
	must(t, drafts, ToolHeartbeat, HeartbeatIn{Task: "a1", Note: "reading"}, nil)
	must(t, drafts, ToolRelease, ReleaseIn{Task: "a1", Why: WhyOther}, nil)
	var out WriteOut
	must(t, connect(t, url, &asBob), ToolWriteNext, WriteIn{Problem: "auto"}, &out)
	if out.Lease.Task != "a1" || out.Lease.Holder != "bob" || out.Lease.Agent != "" {
		t.Fatalf("bob gets %+v", out.Lease)
	}
	const scopes = "needs the desk scope, or problems:read and problems:spec, to publish a spec"
	refused(t, connect(t, url, &ccForAlice), ToolWriteNext, WriteIn{Problem: "auto"}, scopes)
	refused(t, connect(t, url, nil), ToolWriteNext, WriteIn{Problem: "auto"}, "sign in")
	refused(t, connect(t, url, &deskClaims), ToolWriteNext, WriteIn{Problem: "auto"}, "a workload caller doesn't publish specs")
	refused(t, connect(t, url, &readOnlyCC), ToolHeartbeat, HeartbeatIn{Task: "a1"}, "agent cc2 needs the desk scope")
	refused(t, connect(t, url, &readOnlyCC), ToolRelease, ReleaseIn{Task: "a1", Why: WhyOther}, "agent cc2 needs the desk scope")
}

// A wrong fix that no longer applies to the newest commit says to which it does.
func TestWriterBriefFakeFromBefore(t *testing.T) {
	text := WriterBrief{Spec: "s1", ToCatch: []FakePatch{
		{Name: "stub", Kind: problems.FakeStub, Patch: patchOf("stub"), Base: "0123456789abcdef0123"},
		{Name: "new", Kind: problems.FakeStub, Patch: patchOf("new")},
		{Name: "told", Kind: problems.FakeStub, Wrong: "It loses the sign.", Patch: patchOf("told")},
	}}.Render()
	for _, want := range []string{
		"\nWrong fix stub (stub), which got past the tests so far, and which the next version has to catch. Its patch applies to commit 0123456789ab, and no longer to the newest one:\n" + patchOf("stub"),
		"\nWrong fix new (stub), which got past the tests so far, and which the next version has to catch:\n" + patchOf("new"),
		"\nWrong fix told (stub), which got past the tests so far, and which the next version has to catch. What is wrong with it: It loses the sign.\n" + patchOf("told"),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the brief doesn't say %q:\n%s", want, text)
		}
	}
}

// A task whose brief the desk can't give out goes back at once.
func TestMCPWriteWithoutABrief(t *testing.T) {
	w := itemWorld(t)
	down := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "down", http.StatusServiceUnavailable) }))
	t.Cleanup(down.Close)
	srv := httptest.NewServer((&Server{Desk: w.desk, DataURL: down.URL, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	t.Cleanup(srv.Close)
	claims := oliviasClaude.claims()
	_, err := connect(t, srv.URL, &claims).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolWriteNext, Arguments: WriteIn{Problem: "auto"}})
	if err == nil || !strings.Contains(err.Error(), "it is back on the desk, so ask again") {
		t.Fatalf("%v, want an error that says that the task is back", err)
	}
	docs := w.waitFor(w.desk.Data, "releases", "task", "a1", 1)
	if r := releaseOf(docs[0]); r.For != ForTests || r.Why != WhyOther || !strings.HasPrefix(r.Note, "the desk couldn't give out the brief: ") {
		t.Fatalf("release %+v", r)
	}
}
