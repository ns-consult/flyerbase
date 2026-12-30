package desk

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// giveBack has a caller take their next task, which has to be task, and give
// it back.
func (w *world) giveBack(c Caller, task, why, note string) {
	w.t.Helper()
	l := w.next(c)
	if l.Task != task {
		w.t.Fatalf("%s got %s, want %s", c, l.Task, task)
	}
	if _, err := w.desk.Release(context.Background(), c, task, why, note, 0); err != nil {
		w.t.Fatal(err)
	}
	w.written("releases/" + l.attemptID())
	w.advance(time.Second)
}

// nothing checks that the desk has no task for c, and what it says keeps the
// open ones. Like an agent, it asks again if the desk says so: a claim that
// someone made a moment ago may not show in what the desk reads yet.
func (w *world) nothing(c Caller, kept string) {
	w.t.Helper()
	w.nothingOf(c, "", kept)
}

// nothingOf is nothing for a caller that asks for a certain task, or for any if
// task is empty.
func (w *world) nothingOf(c Caller, task, kept string) {
	w.t.Helper()
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		l, err := w.desk.NextOf(context.Background(), c, "p1", task)
		if !errors.Is(err, ErrNoTask) {
			w.t.Fatalf("%s got %s, %v", c, l.Task, err)
		}
		_, says, _ := strings.Cut(err.Error(), " on problem p1: ")
		if says == kept {
			return
		}
		if !strings.HasSuffix(says, "; ask again") || time.Now().After(until) {
			w.t.Fatalf("the desk tells %s %q, want %q", c, err, kept)
		}
	}
}

// done has olivia mark a task done, as the checker does once it merged.
func (w *world) done(task string) {
	w.t.Helper()
	w.write(olivia, update("tasks/"+task, map[string]any{"status": "done"}))
}

// Whoever gives a task back is offered it again when the reason was about
// their attempt, so one person's agents take over from each other. One given
// back as too big, or because it needs another task, is kept from all of that
// person's agents, and from nobody else.
func TestNextAfterGivingBack(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 20}))
	second := Caller{Person: "alice", Agent: "second"}
	if l := w.next(Caller{Agent: "house"}); l.Task != "t1" {
		t.Fatalf("house holds %s", l.Task)
	}
	const rest = "of its open tasks, 1 has no locked tests yet, 1 is being worked on, "

	w.giveBack(alice, "t3", WhyOutOfTime, "the session ended")
	w.giveBack(second, "t3", WhyOther, "")
	w.giveBack(alice, "t3", WhyNeedsOtherTask, "it needs t1's parser")
	for _, c := range []Caller{alice, second} {
		w.nothing(c, rest+"1 you gave back until another task merges")
	}
	w.giveBack(bob, "t3", WhyOther, "")
	w.write(olivia, update("tasks/t2", map[string]any{"title": "A new title"}))
	w.nothing(alice, rest+"1 you gave back until another task merges")

	// t1 merges, so t3 is worth another look. A merge from before an attempt
	// is one that the attempt could build on.
	w.done("t1")
	const alone = "of its open tasks, 1 has no locked tests yet, "
	w.giveBack(second, "t3", WhyNeedsOtherTask, "it needs t2 too")
	w.nothing(alice, alone+"1 you gave back until another task merges")

	// One that merged while the attempt went on is news to it.
	w.spec("p1", "t2", "s-t2-2", specBody("p1", "t2")+"# v2\n")
	w.lock("p1", "t2", "s-t2-2", specBody("p1", "t2")+"# v2\n", 0)
	w.giveBack(bob, "t2", WhyTooBig, "split the parser out first")
	l := w.next(bob)
	if l.Task != "t3" {
		t.Fatalf("bob got %s", l.Task)
	}
	w.advance(4 * time.Minute)
	w.done("t2")
	if _, err := w.desk.Release(context.Background(), bob, "t3", WhyNeedsOtherTask, "it needs t2", 0); err != nil {
		t.Fatal(err)
	}
	w.written("releases/" + l.attemptID())
	w.giveBack(bob, "t3", WhyTooBig, "")

	// Too big stays too big until the spec changes, whatever merges.
	w.nothing(Caller{Person: "bob", Agent: "other"}, "of its open tasks, 1 you gave back as too big")
	w.giveBack(alice, "t3", WhyOutOfTime, "")
	smaller := specBody("p1", "t3") + "# smaller\n"
	w.spec("p1", "t3", "s-t3-2", smaller)
	w.lock("p1", "t3", "s-t3-2", smaller, 5)
	if l := w.next(bob); l.Task != "t3" || l.SpecHash != sum(smaller) {
		t.Fatalf("bob got %+v after a new lock", l)
	}
}

// When others claim every task that was ready first, the caller hears that
// it is worth asking again.
func TestNextInACrowd(t *testing.T) {
	w := newWorld(t)
	crowd := w.through(&tap{answer: http.StatusConflict, refuse: func(r *http.Request, _ []byte) bool { return r.URL.Path == "/v1/batch" }})
	_, err := crowd.Next(context.Background(), alice, "p1")
	if !errors.Is(err, ErrNoTask) || !strings.HasSuffix(err.Error(), ": others took the ones that were; ask again") {
		t.Fatalf("in a crowd, the desk says %v", err)
	}
}

// A caller that names a task gets that one and no other, or hears what keeps it
// from them.
func TestNextOfATask(t *testing.T) {
	w := newWorld(t)
	take := func(c Caller, task string) (Lease, error) {
		return w.desk.NextOf(context.Background(), c, "p1", task)
	}
	none := func(c Caller, task, why string) {
		t.Helper()
		w.nothingOf(c, task, task+", the one you asked for, "+why)
	}
	never := func(c Caller, task, why string) {
		t.Helper()
		if l, err := take(c, task); err == nil || errors.Is(err, ErrNoTask) || err.Error() != why {
			t.Errorf("%s asks for %s and gets %+v, %v; want %q", c, task, l, err, why)
		}
	}

	none(alice, "t2", "has no locked tests yet")
	// The desk would pick t1, which is older.
	l, err := take(alice, "t3")
	if err != nil || l.Task != "t3" || l.Holder != "alice" || l.For != "" {
		t.Fatalf("asking for t3, alice gets %+v, %v", l, err)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	for _, task := range []string{"t3", ""} {
		if again, err := take(alice, task); err != nil || again.Task != "t3" || !again.ClaimedAt.Equal(l.ClaimedAt) {
			t.Errorf("with t3 in hand, asking for %q, alice gets %+v, %v", task, again, err)
		}
	}
	if l, err := take(alice, "t1"); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "you have task t3 to make its change") {
		t.Errorf("with t3 in hand, asking for t1, alice gets %+v, %v", l, err)
	}
	none(bob, "t3", "is being worked on")
	never(bob, "t7", "problem p1 has no task t7")
	never(bob, "pt1", "problem p1 has no task pt1") // another problem's
	drafts := Caller{Agent: "drafter", Model: drafter.AgentRev}
	never(drafts, "t1", "not allowed: task t1 has tests that you or your person wrote, so somebody else makes its change")
	// Nobody got t1 in place of the one that they asked for.
	if left := w.waitFor(w.desk.Data, "leases", "problem", "p1", 1); lastSegment(left[0].Path) != "t3" {
		t.Errorf("the leases are %+v", left)
	}

	w.giveBack(alice, "t3", WhyTooBig, "")
	none(alice, "t3", "you gave back as too big")
	if l, err := take(bob, "t3"); err != nil || l.Task != "t3" {
		t.Errorf("once alice gave it back, bob gets %+v, %v", l, err)
	}
	w.done("t1")
	never(alice, "t1", "task t1 of problem p1 isn't open any more")
}

// When no task is ready, the desk says what keeps each open one.
func TestNothingReady(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 1, "maxLeases": 5}))
	for _, id := range []string{"t4", "t5", "t6"} {
		w.write(olivia, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Task " + id, "contentHash": sum(id),
			"status": "open", "createdAt": stamp(w.now())}))
		w.spec("p1", id, "s-"+id, specBody("p1", id))
		w.lock("p1", id, "s-"+id, specBody("p1", id), 0)
	}
	whys := map[string]string{"t4": WhySpecSeemsWrong, "t5": WhyTooBig}
	for _, want := range []string{"t1", "t4", "t5", "t6", "t3"} {
		l := w.next(alice)
		if l.Task != want {
			t.Fatalf("alice got %s, want %s", l.Task, want)
		}
		ended := "releases/" + l.attemptID()
		switch want {
		case "t1", "t6":
			id := w.handIn(caller.Claims{Sub: "alice"}, alice, l, "https://github.com/o/r/pull/7")
			if want == "t6" {
				w.verdict(l, id, "pass")
			}
		case "t3":
			ended = "leases/t3"
		default:
			if _, err := w.desk.Release(context.Background(), alice, want, whys[want], "", 0); err != nil {
				t.Fatal(err)
			}
		}
		w.written(ended)
		w.advance(time.Second)
	}
	w.nothing(bob, "of its open tasks, 1 has no locked tests yet, 1 is being worked on, 1 is being checked, "+
		"1 passed and waits for its merge, 1 needs a new spec, since an attempt or its demo found its spec wrong, "+
		"1 had its 1 attempt and needs a new spec")

	for _, id := range []string{"t1", "t2", "t3", "t4", "t5", "t6"} {
		w.done(id)
	}
	w.nothing(bob, "it has no open tasks")
}

// A task that was given back for another one that the note names comes back once that
// one is done, not with any merge before.
func TestNextWaitsForTheTaskNamed(t *testing.T) {
	w := newWorld(t)
	if l, err := w.desk.NextOf(context.Background(), alice, "p1", "t3"); err != nil || l.Task != "t3" {
		t.Fatalf("alice asked for t3 and got %+v, %v", l, err)
	}
	if _, err := w.desk.Release(context.Background(), alice, "t3", WhyNeedsOtherTask, "needs t2, which has the parser that t1 calls", 0); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	w.done("t1")
	w.track()
	only := func(want string) {
		t.Helper()
		l, err := w.desk.NextOf(context.Background(), alice, "p1", "t3")
		if got := l.Task; got != want || (want == "") == (err == nil) {
			t.Fatalf("alice asked for t3 and got %q, %v; want %q", got, err, want)
		}
	}
	only("")
	w.done("t2")
	w.track()
	only("t3")
}

func TestWithheldForAName(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	at := func(hours int) time.Time { return start.Add(time.Duration(hours) * time.Hour) }
	task := func(id, status string, hours int, more ...any) dataapi.Doc {
		up, data := at(hours), map[string]any{"status": status}
		for i := 0; i < len(more); i += 2 {
			data[more[i].(string)] = more[i+1]
		}
		return dataapi.Doc{Path: "tasks/" + id, Data: data, UpdateTime: &up}
	}
	tasks := treeOf([]dataapi.Doc{
		task("this-one", "open", 0, "partOf", "the-item"), task("the-item", "open", 0),
		task("after-it", "open", 0, "partOf", "the-item", "after", []any{"this-one"}),
		task("still-open", "open", 0), task("done-since", "done", 2), task("closed-one", "closed", 2), task("login", "open", 0),
	})
	for note, want := range map[string]bool{
		"needs still-open on beta, like done-since":   true,
		"(still-open's parser)":                       true,
		"needs done-since, and still-open after that": false,
		"needs closed-one":                            false,
		"needs a parser":                              false,
		"":                                            false,
		"needs login first":                           false, // a plain word
		"the-item needs after-it, not this-one":       false, // what can't be there before it
		"the-item needs still-open":                   true,
		"needs not-still-open":                        false,
	} {
		r := Release{Task: "this-one", Why: WhyNeedsOtherTask, Note: note, StartedAt: at(1), At: at(1), logged: at(1)}
		if got := r.withheld(tasks, at(3)); got != want {
			t.Errorf("%q: withheld %v, want %v", note, got, want)
		}
		if r.withheld(tasks, at(26)) {
			t.Errorf("%q: withheld for more than a day", note)
		}
		if r.StartedAt, r.At, r.logged = at(3), at(3), at(3); !r.withheld(tasks, at(4)) {
			t.Errorf("%q: offered again before anything merged", note)
		}
	}
}

func TestLastMerged(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	task := func(status string, minutes int) dataapi.Doc {
		at := start.Add(time.Duration(minutes) * time.Minute)
		return dataapi.Doc{Data: map[string]any{"status": status}, UpdateTime: &at}
	}
	tasks := []dataapi.Doc{task("done", 3), task("done", 7), task("open", 9), task("closed", 8), task("done", 5)}
	if got := lastMerged(slices.Values(tasks)); !got.Equal(start.Add(7 * time.Minute)) {
		t.Errorf("the last one merged at %s", got)
	}
	if got := lastMerged(slices.Values(tasks[2:4])); !got.IsZero() {
		t.Errorf("with none merged, the last one merged at %s", got)
	}
}

func TestKeptWhy(t *testing.T) {
	for want, k := range map[string]kept{
		"it has no open tasks": {},
		"of its open tasks, 3 have no locked tests yet, 2 are being worked on, 4 are being checked, " +
			"5 passed and wait for their merge": {noLock: 3, held: 2, checking: 4, verified: 5},
		"of its open tasks, 1 is for somebody else to try now, after your tries, 1 you gave back as too big": {yourTries: 1, tooBig: 1},
		"of its open tasks, 6 are for somebody else to try now, after your tries":                            {yourTries: 6},
		"of its open tasks, 2 need a new spec, since an attempt or their demo found their spec wrong, 3 had their 5 attempts and need a new spec, " +
			"4 you gave back as too big, 5 you gave back until another task merges": {wrongSpec: 2, attempts: 3, tooBig: 4, needsOther: 5},
	} {
		if got := k.why(5).String(); got != want {
			t.Errorf("%+v: %q, want %q", k, got, want)
		}
	}
}

// The board asks for a person once the desk keeps an open task from whoever
// gave it back and nothing on the board will change that.
func TestStatusGivenBack(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 10}))
	needs := func(when, reason, detail string) {
		t.Helper()
		var ts TaskStatus
		w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool {
			ts = taskIn(t, st, "t1")
			return reasons(ts) == reason
		})
		if ts.State != StateOpen {
			t.Fatalf("%s, t1 is %s", when, ts.State)
		}
		if reason != "" && (ts.Attention[0].Detail != detail || ts.Attention[0].Fix == "") {
			t.Fatalf("%s, t1 needs %+v, want %q", when, ts.Attention, detail)
		}
	}
	w.giveBack(alice, "t1", WhyOutOfTime, "the session ended")
	needs("out of time", "", "")
	w.done("t2")
	w.giveBack(bob, "t3", WhyOther, "")
	w.giveBack(alice, "t1", WhyNeedsOtherTask, "it needs t3's parser")
	needs("while another is open", "", "")

	// t3 merges, so alice is offered t1 again. It still needs something, and
	// nothing else is left to merge.
	w.done("t3")
	needs("after a merge", "", "")
	w.giveBack(alice, "t1", WhyNeedsOtherTask, "it needs a parser")
	needs("with no other left", NeedsOtherTask, "An attempt gave it back because it needs another task first, and no other is left to merge: it needs a parser")

	w.giveBack(bob, "t1", WhyTooBig, "")
	needs("too big", NeedsSplit, "An attempt gave it back as too big.")
	w.giveBack(Caller{Agent: "house"}, "t1", WhyOther, "")
	needs("whatever another says", NeedsSplit, "An attempt gave it back as too big.")

	smaller := specBody("p1", "t1") + "# smaller\n"
	w.spec("p1", "t1", "s-t1-2", smaller)
	w.card(testCard("p1", "t1", smaller, true, problems.RiskHigh), "s-t1-2", w.now())
	needs("with a new spec to lock", NeedsLock, "Its spec s-t1-2 is ready to lock, at high risk.")
	w.lock("p1", "t1", "s-t1-2", smaller, 5)
	needs("after a new lock", "", "")
}

// That an agent was stopped or couldn't work says nothing about its task, so it is no
// attempt at that, as often as the task gets attempts. After that it is one, or a machine
// on which nothing works would go on with the task for ever.
func TestStoppedIsNoAttempt(t *testing.T) {
	w := newWorld(t)
	mine := Caller{Person: "olivia", Agent: "cc"} // the owner, who gets all of the attempts
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 2}))
	stands := func(when string, attempts int, needs string) {
		t.Helper()
		st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return len(taskIn(t, st, "t1").Attempts) == attempts })
		if t1 := taskIn(t, st, "t1"); reasons(t1) != needs || t1.State != StateOpen || t1.Attempts[attempts-1].Why != WhyStopped {
			t.Fatalf("%s, t1 is %s", when, mustJSON(t, t1))
		}
	}
	w.giveBack(mine, "t1", WhyStopped, "The agent can't work for now.")
	w.giveBack(bob, "t1", WhyStopped, "")
	stands("stopped twice", 2, "")
	w.giveBack(mine, "t1", WhyStopped, "") // it still is the one without an attempt that is there the longest
	stands("stopped a third time", 3, "")
	w.giveBack(mine, "t3", WhyOther, "")
	w.giveBack(mine, "t1", WhyStopped, "")
	stands("stopped a fourth time", 4, NeedsOverAttempts)
	w.giveBack(mine, "t3", WhyOther, "")
	w.nothing(mine, "of its open tasks, 1 has no locked tests yet, 2 had their 2 attempts and need a new spec")

	// On another spec it all begins anew.
	smaller := specBody("p1", "t1") + "# smaller\n"
	w.spec("p1", "t1", "s-t1-2", smaller)
	w.lock("p1", "t1", "s-t1-2", smaller, 5)
	for range 3 {
		w.giveBack(mine, "t1", WhyStopped, "")
	}
	stands("on another spec", 7, "")
}

// Out of attempts says more than why the last one gave it back.
func TestStatusGivenBackTooOften(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 2}))
	w.giveBack(alice, "t1", WhyTooBig, "")
	w.giveBack(bob, "t3", WhyOther, "")
	w.giveBack(bob, "t1", WhyTooBig, "")
	st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return len(taskIn(t, st, "t1").Attention) > 0 })
	if got := reasons(taskIn(t, st, "t1")); got != NeedsOverAttempts {
		t.Fatalf("t1 needs %q", got)
	}
}
