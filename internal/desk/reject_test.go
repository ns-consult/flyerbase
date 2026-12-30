package desk

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// passed has alice hand in a pull request for l's task, and the checker
// pass it a minute later. It returns the hand-in's id once it shows.
func (w *world) passed(l Lease, pull string) string {
	w.t.Helper()
	id := w.handIn(asAlice, alice, l, pull)
	w.advance(time.Minute)
	w.verdict(l, id, "pass")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateVerified))
	return id
}

// A review can turn down a hand-in that passed. Its task goes back on the
// desk, whoever takes it next reads why, and a later hand-in that passes is
// the one that waits for a merge.
func TestRejectSendsTheTaskBack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	const why = "it only suits the tests:\nDouble(3) is 0"
	l := w.next(alice)
	id := w.passed(l, "https://github.com/o/r/pull/7")
	w.track()
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil)
	if t1 := taskIn(t, st, l.Task); reasons(t1) != NeedsMerge || st.NeedYou != 1 || t1.Attention[0].Fix !=
		"Review and merge https://github.com/o/r/pull/7. If it only suits the tests, turn it down: flyerbase desk reject -problem p1 -task t1 -why REASON" {
		t.Fatalf("%d need olivia, t1 for %+v", st.NeedYou, t1.Attention)
	}

	w.advance(time.Minute)
	got, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", id, " "+why+"\n")
	if want := (TurnedDown{Handin: id, Problem: l.Problem, Task: "t1", Patch: "https://github.com/o/r/pull/7", Rejected: Rejected{By: "olivia", Reason: why, At: w.now()}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("turned down %+v, %v; want %+v", got, err, want)
	}
	doc := w.written("rejections/" + id)
	checkSchema(t, "rejections", doc.Data)
	if str(doc.Data, "specHash") != l.SpecHash {
		t.Fatalf("the rejection %+v", doc.Data)
	}
	no := &Rejected{By: "olivia", Reason: why, At: *doc.CreateTime}
	// Everyone who reads the problem reads it, on the hand-in it is about.
	for _, who := range []string{"olivia", "alice", "bob"} {
		st = w.feed(&caller.Claims{Sub: who}, Caller{Person: who}, "p1", nil)
		t1 := taskIn(t, st, "t1")
		if t1.State != StateOpen || len(t1.Attention) != 0 || st.NeedYou != 0 || !t1.DoneAt.IsZero() || st.Forecast.Done != 0 || len(t1.Attempts) != 1 {
			t.Fatalf("%s sees t1 as %+v, and %d done", who, t1, st.Forecast.Done)
		}
		if a := t1.Attempts[0]; a.Handin != id || !a.Verified || a.Verdict != "pass" || !reflect.DeepEqual(a.Rejected, no) {
			t.Fatalf("%s sees the attempt %+v, turned down %+v", who, a, a.Rejected)
		}
	}
	if f, _ := w.track(); !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateOpen, From: StateVerified, By: &Mover{Holder: "olivia", Seat: SeatPerson}, At: no.At}) {
		t.Fatalf("the live feed has t1 as %+v by %+v", f.Tasks["t1"], f.Tasks["t1"].By)
	}

	l = w.waitUntilNext(t, "t1")
	b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if want := "\nTurned down in review, though each passed every check:\n- https://github.com/o/r/pull/7: it only suits the tests:\n    Double(3) is 0\n\nSpec file"; err != nil || !strings.Contains(b.Render(), want) {
		t.Fatalf("t1's brief: %v\n%s", err, b.Render())
	}
	if b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t3"); err != nil || strings.Contains(b.Render(), "Turned down") {
		t.Fatalf("t3's brief: %v\n%s", err, b.Render())
	}

	again := w.passed(l, "https://github.com/o/r/pull/8")
	t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil), "t1")
	if reasons(t1) != NeedsMerge || !strings.HasPrefix(t1.Attention[0].Fix, "Review and merge https://github.com/o/r/pull/8.") || !t1.DoneAt.Equal(w.logged("verdicts/"+again)) {
		t.Fatalf("t1 needs %+v, done at %v", t1.Attention, t1.DoneAt)
	}
	// The branch has the last word, so the checker looks for both merges.
	un, err := w.desk.Unmerged(ctx, "p1")
	if err != nil || len(un) != 2 {
		t.Fatalf("%d hand-ins can merge, %v", len(un), err)
	}

	// The brief has every no on its spec, the oldest first, and none on an
	// earlier version of it.
	w.advance(time.Minute)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", again, "so does this one"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/" + again)
	b, err = w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if want := "/pull/7: it only suits the tests:\n    Double(3) is 0\n- https://github.com/o/r/pull/8: so does this one\n\n"; err != nil || !strings.Contains(b.Render(), want) {
		t.Fatalf("t1's brief after two: %v\n%s", err, b.Render())
	}
	next := specBody("p1", "t1") + "# v2\n"
	w.spec("p1", "t1", "s-t1b", next)
	w.lock("p1", "t1", "s-t1b", next, 1)
	w.written("locks/l-s-t1b")
	if b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1"); err != nil || b.SpecHash != sum(next) || strings.Contains(b.Render(), "Turned down") {
		t.Fatalf("t1's brief on its new spec: %v\n%s", err, b.Render())
	}
}

// Merged work that the branch reverted goes the same way: its task is back
// on the desk, and everyone reads which commit reverted it, and why. No
// person turned it down.
func TestRevertSendsTheTaskBack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	l := w.next(alice)
	id := w.passed(l, "https://github.com/o/r/pull/7")
	w.write(checkerClaims, update("tasks/t1", map[string]any{"status": "done"}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateMerged))
	w.track()
	w.advance(time.Minute)
	commit := strings.Repeat("5c", 20)
	w.write(checkerClaims, create("rejections/"+id, map[string]any{"problem": "p1", "task": "t1", "handin": id, "specHash": l.SpecHash,
		"commit": commit, "reason": "It broke sign-in:\nguests too.", "createdAt": w.now().Format(time.RFC3339Nano)}),
		update("tasks/t1", map[string]any{"status": "open"}))
	doc := w.written("rejections/" + id)
	checkSchema(t, "rejections", doc.Data)
	for _, who := range []string{"olivia", "bob"} {
		st := w.feed(&caller.Claims{Sub: who}, Caller{Person: who}, "p1", stateIs("t1", StateOpen))
		t1 := taskIn(t, st, "t1")
		if len(t1.Attention) != 0 || st.NeedYou != 0 || !t1.DoneAt.IsZero() || st.Forecast.Done != 0 || len(t1.Attempts) != 1 {
			t.Fatalf("%s sees t1 as %+v, and %d done", who, t1, st.Forecast.Done)
		}
		if a := t1.Attempts[0]; !a.Verified || !reflect.DeepEqual(a.Rejected, &Rejected{Commit: commit, Reason: "It broke sign-in:\nguests too.", At: *doc.CreateTime}) {
			t.Fatalf("%s sees the attempt %+v, reverted %+v", who, a, a.Rejected)
		}
		if b, err := json.Marshal(t1.Attempts[0].Rejected); err != nil || strings.Contains(string(b), `"by"`) {
			t.Fatalf("a revert says who turned it down: %s, %v", b, err)
		}
	}
	if f, _ := w.track(); !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateOpen, From: StateMerged, By: &Mover{Holder: MovedByChecker}, At: *doc.CreateTime}) {
		t.Fatalf("the live feed has t1 as %+v by %+v", f.Tasks["t1"], f.Tasks["t1"].By)
	}
	if got := w.queue(asOlivia, "olivia").YourLocks; got == nil || *got != (Record{Specs: 2, Escaped: 1}) {
		t.Fatalf("olivia's locks: %+v", got)
	}

	const reverted = "Merged after passing every check, and then reverted:\n- https://github.com/o/r/pull/7: It broke sign-in:\n    guests too.\n\nSpec file"
	b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if err != nil || !strings.Contains(b.Render(), "\n"+reverted) || strings.Contains(b.Render(), "Turned down") {
		t.Fatalf("t1's brief: %v\n%s", err, b.Render())
	}
	again := w.passed(w.waitUntilNext(t, "t1"), "https://github.com/o/r/pull/8")
	w.advance(time.Minute)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", again, "it only suits the tests"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/" + again)
	b, err = w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
	if want := "\nTurned down in review, though each passed every check:\n- https://github.com/o/r/pull/8: it only suits the tests\n" + reverted; err != nil || !strings.Contains(b.Render(), want) {
		t.Fatalf("t1's brief after a no: %v\n%s", err, b.Render())
	}
}

// Work whose pull request no longer merges goes back as well. Nothing else
// is wrong with it, so whoever asks first gets it, whatever else is open, and
// starts from it. It is neither a try too many nor a mark against its lock.
func TestConflictSendsTheTaskBack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	// Two tries at t1 and one at t3, which bob doesn't get again: bob
	// finishes t1, and by the number of tries t3 would be next.
	w.next(alice)
	w.giveBack(bob, "t3", WhyTooBig, "")
	w.giveBack(alice, "t1", WhyOther, "")
	w.giveBack(alice, "t1", WhyOther, "")
	l := w.next(bob)
	id := w.handIn(asBob, bob, l, "https://github.com/o/r/pull/7")
	w.advance(time.Minute)
	w.verdict(l, id, "pass")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateVerified))
	w.track()
	w.advance(time.Minute)
	branch, reason := strings.Repeat("5c", 20), "It conflicts with main in calc/double.go."
	conflicts := func(l Lease, id string) *Rejected {
		t.Helper()
		w.write(checkerClaims, create("rejections/"+id+"-conflict", map[string]any{"problem": "p1", "task": l.Task, "handin": id, "specHash": l.SpecHash,
			"conflictsWith": branch, "reason": reason, "createdAt": w.now().Format(time.RFC3339Nano)}))
		doc := w.written("rejections/" + id + "-conflict")
		checkSchema(t, "rejections", doc.Data)
		return &Rejected{ConflictsWith: branch, Reason: reason, At: *doc.CreateTime}
	}
	no := conflicts(l, id)
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 3}))
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return s.MaxAttempts == 3 })
	t1 := taskIn(t, st, "t1")
	if t1.State != StateOpen || t1.StartsFrom != id || len(t1.Attention) != 0 || !t1.DoneAt.IsZero() || len(t1.Attempts) != 3 || !reflect.DeepEqual(t1.Attempts[2].Rejected, no) {
		t.Fatalf("t1 is %+v", t1)
	}
	if b, err := json.Marshal(t1.Attempts[2].Rejected); err != nil || strings.Contains(string(b), `"by"`) || strings.Contains(string(b), `"commit"`) {
		t.Fatalf("a conflict names more than the commit it conflicts with: %s, %v", b, err)
	}
	if f, _ := w.track(); !reflect.DeepEqual(f.Tasks["t1"], FeedTask{Title: "Task t1", State: StateOpen, From: StateVerified, By: &Mover{Holder: MovedByChecker}, At: no.At}) {
		t.Fatalf("the live feed has t1 as %+v by %+v", f.Tasks["t1"], f.Tasks["t1"].By)
	}
	if got := w.queue(asOlivia, "olivia").YourLocks; got == nil || *got != (Record{Specs: 2}) {
		t.Fatalf("olivia's locks: %+v", got)
	}

	brief := func() string {
		t.Helper()
		b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", "t1")
		if err != nil {
			t.Fatal(err)
		}
		return b.Render()
	}
	const finished = "\nFinished, but for a conflict: https://github.com/o/r/pull/7 passed every check, and then the branch changed. " +
		"It conflicts with main in calc/double.go.\nStart from it instead of from nothing: "
	if b := brief(); !strings.Contains(b, finished) || strings.Contains(b, "Turned down") || strings.Contains(b, "reverted") {
		t.Fatalf("t1's brief:\n%s", b)
	}
	// Once someone gave it back, it takes its turn like any other.
	w.giveBack(alice, "t1", WhyOther, "")
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 12}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return s.MaxAttempts == 12 })
	w.giveBack(alice, "t3", WhyOther, "")

	// Brought up to date, the same pull request waits for its merge again.
	again := w.passed(w.waitUntilNext(t, "t1"), "https://github.com/o/r/pull/7")
	t1 = taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil), "t1")
	if reasons(t1) != NeedsMerge || t1.StartsFrom != "" || t1.Attention[0].Pull != "https://github.com/o/r/pull/7" || !t1.DoneAt.Equal(w.logged("verdicts/"+again)) {
		t.Fatalf("t1 needs %+v, done at %v", t1.Attention, t1.DoneAt)
	}
	un, err := w.desk.Unmerged(ctx, "p1")
	if err != nil || len(un) != 2 || un[0].Rejected == nil || un[1].Rejected != nil {
		t.Fatalf("%d hand-ins can merge, %+v, %v", len(un), un, err)
	}
	// What a person said of it later is what counts, until it conflicts again.
	w.advance(time.Minute)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", again, "too slow"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/" + again)
	const no2 = "\nTurned down in review, though each passed every check:\n- https://github.com/o/r/pull/7: too slow\n"
	if b := brief(); !strings.Contains(b, no2) || strings.Contains(b, "Finished") {
		t.Fatalf("t1's brief after a no:\n%s", b)
	}
	w.giveBack(alice, "t3", WhyOther, "")
	if t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", nil), "t1"); t1.StartsFrom != "" {
		t.Fatalf("t1 starts from %s, with %+v", t1.StartsFrom, t1.Attempts)
	}
	again = w.passed(w.waitUntilNext(t, "t1"), "https://github.com/o/r/pull/7")
	w.advance(time.Minute)
	conflicts(l, again)
	if b := brief(); !strings.Contains(b, no2+finished[1:]) {
		t.Fatalf("t1's brief after another conflict:\n%s", b)
	}
	// Someone who reads it all the same can still find it wrong. Then nobody
	// starts from it, and it is a try like any other.
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 5}))
	five := func(s Status) bool { return s.MaxAttempts == 5 }
	if t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", five), "t1"); len(t1.Attention) != 0 || t1.StartsFrom != again {
		t.Fatalf("t1 needs %+v and starts from %q", t1.Attention, t1.StartsFrom)
	}
	w.advance(time.Minute)
	if _, err := w.desk.Reject(ctx, as(w.url, asOlivia), "olivia", "p1", again, "too slow again"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/" + again)
	if b := brief(); !strings.Contains(b, no2+"- https://github.com/o/r/pull/7: too slow again\n") || strings.Contains(b, "Finished") {
		t.Fatalf("t1's brief after a no to one in conflict:\n%s", b)
	}
	if t1 := taskIn(t, w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", five), "t1"); reasons(t1) != NeedsOverAttempts || t1.StartsFrom != "" || t1.Attempts[len(t1.Attempts)-1].Rejected.By != "olivia" {
		t.Fatalf("t1 needs %+v, and starts from %q after %+v", t1.Attention, t1.StartsFrom, t1.Attempts)
	}

	// A new spec asks for new work, so nobody starts from what conflicted on
	// the old one: an older task goes first.
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 12})) // half of 5 is what alice has had
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return s.MaxAttempts == 12 })
	l3 := w.next(alice)
	id3 := w.passed(l3, "https://github.com/o/r/pull/9")
	w.advance(time.Minute)
	conflicts(l3, id3)
	next := specBody("p1", "t3") + "# v2\n"
	w.spec("p1", "t3", "s-t3b", next)
	w.lock("p1", "t3", "s-t3b", next, 1)
	w.lock("p1", "t2", "s-t2", specBody("p1", "t2"), 1)
	w.written("locks/l-s-t2")
	if l := w.next(bob); l3.Task != "t3" || l.Task != "t2" {
		t.Fatalf("alice got %s, and then bob %s", l3.Task, l.Task)
	}
}

// Whatever is said of a hand-in after it stopped merging is what counts, in
// whichever order the records come.
func TestRejectedBy(t *testing.T) {
	doc := func(handin, field, reason string) dataapi.Doc {
		return dataapi.Doc{Data: map[string]any{"handin": handin, field: "x", "reason": reason}}
	}
	got := rejectedBy([]dataapi.Doc{doc("h1", "by", "no"), doc("h1", "conflictsWith", "a.go"), doc("h2", "conflictsWith", "b.go"),
		doc("h2", "commit", "reverted"), doc("h3", "conflictsWith", "c.go")})
	want := map[string]*Rejected{"h1": {By: "x", Reason: "no"}, "h2": {Commit: "x", Reason: "reverted"}, "h3": {ConflictsWith: "x", Reason: "c.go"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, want %+v", got, want)
	}
}

// Only a person who owns the problem or locks its specs turns a hand-in
// down, with a reason, and only one that passed while its task is open.
func TestRejectRefuses(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"lena"}}))
	l := w.next(alice)
	waits := w.handIn(asAlice, alice, l, "https://github.com/o/r/pull/6")
	w.advance(time.Minute)
	l3 := w.next(alice)
	id := w.passed(l3, "https://github.com/o/r/pull/7")
	reject := func(claims caller.Claims, person, problem, handin, reason string) error {
		_, err := w.desk.Reject(ctx, as(w.url, claims), person, problem, handin, reason)
		return err
	}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"an agent", reject(house, "", "p1", id, "no"), "a person's act"},
		{"a member", reject(asBob, "bob", "p1", id, "no"), "only the owner of problem p1 and its lockers"},
		{"its author, who is no locker", reject(asAlice, "alice", "p1", id, "no"), "only the owner of problem p1 and its lockers"},
		{"no reason", reject(asOlivia, "olivia", "p1", id, " \n"), "say why"},
		{"a long reason", reject(asOlivia, "olivia", "p1", id, strings.Repeat("é", maxWhy+1)), "1001 characters, and at most 1000 fit"},
		{"another problem", reject(asOlivia, "olivia", "pub", id, "no"), "is for problem p1, not pub"},
		{"no such hand-in", reject(asOlivia, "olivia", "p1", "nope", "no"), "hand-in nope: "},
		{"one of alice's that waits", reject(asAlice, "alice", "p1", waits, "no"), "hasn't passed the checker"},
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, c.err, c.want)
		}
	}
	if err := reject(asBob, "bob", "p1", id, "no"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a member's no: %v", err)
	}
	if err := reject(asLena, "lena", "p1", id, strings.Repeat("é", maxWhy)); err != nil {
		t.Fatalf("a locker who isn't a member: %v", err)
	}
	if err := reject(asOlivia, "olivia", "p1", id, "me too"); err == nil || !strings.Contains(err.Error(), "turned down already") {
		t.Errorf("a second no: %v", err)
	}

	// Once its work has merged, a task is done.
	w.advance(time.Minute)
	l = w.waitUntilNext(t, "t3")
	id = w.passed(l, "https://github.com/o/r/pull/8")
	w.write(checkerClaims, update("tasks/t3", map[string]any{"status": "done"}))
	if err := reject(asOlivia, "olivia", "p1", id, "no"); err == nil || !strings.Contains(err.Error(), "task t3 is done, so its hand-ins stand") {
		t.Errorf("a no to merged work: %v", err)
	}
}

// A hand-in that a person turned down got through its spec's tests, which
// counts against whoever locked the spec and the assistants that attacked
// it.
func TestRejectionsCountInRecords(t *testing.T) {
	w, open := recordWorld(t)
	w.write(checkerClaims, update("handins/h4", map[string]any{"verified": true}))
	w.written("verdicts/h4")
	if _, err := w.desk.Reject(context.Background(), as(w.url, asOlivia), "olivia", "p1", "h4", "it only suits the tests"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/h4")
	for person, want := range map[string]Record{"olivia": {Specs: 3, Escaped: 2}, "lena": {Specs: 2, Escaped: 1}} {
		if got := w.queue(caller.Claims{Sub: person}, person).YourLocks; got == nil || *got != want {
			t.Errorf("%s's locks: %+v, want %+v", person, got, want)
		}
	}
	v, err := w.desk.Card(context.Background(), as(w.url, asOlivia), "olivia", open)
	if want := []AssistantRecord{{Agent: alicesAssistant.Agent, Model: alicesAssistant.Model, Record: Record{Specs: 2, Escaped: 1}},
		{Agent: bobsAssistant.Agent, Model: bobsAssistant.Model, Record: Record{Specs: 2, Escaped: 2}}}; err != nil || !slices.Equal(v.Records, want) {
		t.Fatalf("records on s-t5's card: %+v, %v; want %+v", v.Records, err, want)
	}
}

// A person turns a hand-in down at the desk's endpoint; an agent isn't
// offered it.
func TestMCPReject(t *testing.T) {
	w := newWorld(t)
	id := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	url := w.mcpURL()
	person, no := connect(t, url, &caller.Claims{Sub: "olivia"}), RejectIn{Problem: "p1", Handin: id, Reason: "it only suits the tests"}
	list, err := person.ListTools(context.Background(), nil)
	if err != nil || !slices.ContainsFunc(list.Tools, func(tl *mcp.Tool) bool {
		return tl.Name == ToolReject && (tl.Annotations == nil || !tl.Annotations.ReadOnlyHint)
	}) {
		t.Fatalf("a person's tools %+v, %v", list, err)
	}
	// TestMCPToolList holds that an agent's list doesn't have it.
	if res, err := connect(t, url, &bobsClaude).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolReject, Arguments: no}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_reject")
	}
	refused(t, person, ToolReject, RejectIn{Problem: "p1", Handin: id}, "say why")
	var got TurnedDown
	must(t, person, ToolReject, no, &got)
	if got.Handin != id || got.Task != "t1" || got.Patch != "https://github.com/o/r/pull/7" || got.By != "olivia" || got.Reason != no.Reason || !got.At.Equal(w.now()) {
		t.Fatalf("turned down %+v", got)
	}
	refused(t, person, ToolReject, no, "turned down already")
}

// Whoever made a change that passed takes it back, as nobody else can: its task goes back on
// the desk with the reason, also from the problem's branch, and it counts in nobody's record.
func TestTakeBack(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.collects()
	const why = "the linter refuses its docs"
	opus := Caller{Person: "alice", Agent: alicesOpus.assistant().Agent, Model: alicesOpus.model}
	asOpus := caller.Claims{Sub: opus.Agent, Kind: "agent", AgentRev: opus.Model, ActOnBehalf: "alice", Scope: "desk", Hops: 1}
	l := w.next(opus)
	id := w.handIn(asOpus, opus, l, "https://github.com/o/r/pull/7")
	back := func(claims caller.Claims, c Caller, handin, reason string) (TurnedDown, error) {
		return w.desk.TakeBack(ctx, as(w.url, claims), c, handin, reason)
	}
	if _, err := back(asOpus, opus, id, why); err == nil || !strings.Contains(err.Error(), "hasn't passed the checker") {
		t.Fatalf("one that waits for the checker: %v", err)
	}
	w.advance(time.Minute)
	w.verdict(l, id, "pass")
	w.onBeta(commitOf("b1"), []BranchChange{{Task: l.Task, Handin: id, Head: passedHead}}, merged(l.Task))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateMerged))
	w.track()

	other := caller.Claims{Sub: "client:other:alice", Kind: "agent", AgentRev: "claude-opus-5-6", ActOnBehalf: "alice", Scope: "desk", Hops: 1}
	for _, c := range []struct {
		name   string
		claims caller.Claims
		who    Caller
		reason string
		want   string
	}{
		{"somebody else", asBob, bob, why, "isn't yours"},
		{"the problem's owner", asOlivia, Caller{Person: "olivia"}, why, "isn't yours"},
		{"another agent of alice's", other, Caller{Person: "alice", Agent: other.Sub}, why, "isn't yours"},
		{"no reason", asOpus, opus, " \n", "say why you take it back"},
		{"a long reason", asOpus, opus, strings.Repeat("é", maxWhy+1), "1001 characters, and at most 1000 fit"},
	} {
		if _, err := back(c.claims, c.who, id, c.reason); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// The rules hold it too, whatever the desk lets through.
	no := rejection(w.written("handins/"+id), Rejected{TakenBack: true, Reason: why, At: w.now()})
	for _, c := range []caller.Claims{other, asBob, asOlivia, house} {
		if _, err := as(w.url, c).Commit(ctx, no); err == nil {
			t.Errorf("%s took it back", c.Sub)
		}
	}

	w.advance(time.Minute)
	got, err := back(asOpus, opus, id, " "+why+"\n")
	if want := (TurnedDown{Handin: id, Problem: l.Problem, Task: l.Task, Patch: "https://github.com/o/r/pull/7", Rejected: Rejected{TakenBack: true, Reason: why, At: w.now()}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("took back %+v, %v; want %+v", got, err, want)
	}
	doc := w.written("rejections/" + id)
	checkSchema(t, "rejections", doc.Data)
	st := w.feed(&asBob, bob, "p1", stateIs(l.Task, StateOpen))
	if a := taskIn(t, st, l.Task).Attempts; len(a) != 1 || a[0].Rejected == nil || !a[0].Rejected.TakenBack || a[0].Rejected.Reason != why {
		t.Fatalf("the board's attempts %+v", a)
	}
	if by := taskIn(t, st, l.Task).by; !reflect.DeepEqual(by, mover("alice", opus.Agent)) {
		t.Fatalf("it was moved by %+v", by)
	}
	b, err := w.desk.Brief(ctx, as(w.url, asBob), "p1", l.Task)
	if want := "Taken back by whoever made it, though it had passed every check:\n- https://github.com/o/r/pull/7: " + why; err != nil || !strings.Contains(b.Render(), want) {
		t.Fatalf("the brief: %v\n%s", err, b.Render())
	}
	if _, err := back(asOpus, opus, id, why); err == nil {
		t.Error("it was taken back twice")
	}
}

// One that whoever made it took back says nothing about who locked its tests.
func TestTakenBackIsInNoRecord(t *testing.T) {
	w, _ := recordWorld(t)
	was := *w.queue(asOlivia, "olivia").YourLocks
	w.write(checkerClaims, update("handins/h4", map[string]any{"verified": true}))
	h := w.written("handins/h4")
	who := caller.Claims{Sub: str(h.Data, "author")}
	if _, err := w.desk.TakeBack(context.Background(), as(w.url, who), Caller{Person: who.Sub}, "h4", "its docs are wrong"); err != nil {
		t.Fatal(err)
	}
	w.written("rejections/h4")
	if got := w.queue(asOlivia, "olivia").YourLocks; *got != was {
		t.Errorf("olivia's locks were %+v and are %+v", was, *got)
	}
}

// An agent takes its change back at the desk's endpoint.
func TestMCPTakeBack(t *testing.T) {
	w := newWorld(t)
	bobs := Caller{Person: "bob", Agent: bobsClaude.Sub, Model: bobsClaude.AgentRev}
	l := w.next(bobs)
	id := w.handIn(bobsClaude, bobs, l, "https://github.com/o/r/pull/7")
	w.advance(time.Minute)
	w.verdict(l, id, "pass")
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateVerified))
	url := w.mcpURL()
	in := TakeBackIn{Handin: id, Reason: "it breaks the web SDK"}
	refused(t, connect(t, url, &caller.Claims{Sub: "alice"}), ToolTakeBack, in, "isn't yours")
	var got TurnedDown
	must(t, connect(t, url, &bobsClaude), ToolTakeBack, in, &got)
	if got.Handin != id || got.Task != l.Task || !got.TakenBack || got.Reason != in.Reason || got.By != "" {
		t.Fatalf("took back %+v", got)
	}
}
