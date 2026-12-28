package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// feed reads a problem's status feed as c, with claims' credentials (none
// for a guest), until ok says it shows what the test waits for: the desk's
// own writes reach the projection a moment after they commit.
func (w *world) feed(claims *caller.Claims, c Caller, problem string, ok func(Status) bool) Status {
	w.t.Helper()
	cl := Client{URL: w.url}
	if claims != nil {
		cl = as(w.url, *claims)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := w.desk.Status(context.Background(), cl, c, problem)
		if err == nil && (ok == nil || ok(st)) {
			return st
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("status of %s for %+v: %+v, %v", problem, c, st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func taskIn(t *testing.T, st Status, id string) TaskStatus {
	t.Helper()
	for _, ts := range st.Tasks {
		if ts.Task == id {
			return ts
		}
	}
	t.Fatalf("no task %s in %+v", id, st)
	return TaskStatus{}
}

// stateIs waits for a task's state.
func stateIs(id, state string) func(Status) bool {
	return func(st Status) bool {
		for _, ts := range st.Tasks {
			if ts.Task == id {
				return ts.State == state
			}
		}
		return false
	}
}

func states(st Status) string {
	var out []string
	for _, ts := range st.Tasks {
		out = append(out, ts.Task+"="+ts.State)
	}
	return strings.Join(out, " ")
}

func reasons(ts TaskStatus) string {
	var out []string
	for _, a := range ts.Attention {
		out = append(out, a.Reason)
	}
	return strings.Join(out, " ")
}

func update(path string, data map[string]any) dataapi.BatchWrite {
	var mask []string
	for k := range data {
		mask = append(mask, k)
	}
	return dataapi.BatchWrite{Op: "update", Path: path, Data: data, UpdateMask: mask}
}

// handIn records a hand-in for l, named after it as the desk names one,
// and ends l as handed in.
func (w *world) handIn(claims caller.Claims, c Caller, l Lease, pr string) string {
	w.t.Helper()
	return w.handInSpent(claims, c, l, pr, 0)
}

// handInSpent is handIn for an attempt that says it spent tokens.
func (w *world) handInSpent(claims caller.Claims, c Caller, l Lease, pr string, tokens int64) string {
	w.t.Helper()
	id := l.Task + "-" + strconv.FormatInt(l.ClaimedAt.UnixNano(), 10)
	data := map[string]any{"problem": l.Problem, "task": l.Task, "specHash": l.SpecHash, "patch": pr, "createdAt": stamp(w.now())}
	if c.Person != "" {
		data["author"] = c.Person
	}
	if c.Agent != "" {
		data["agent"] = c.Agent
	}
	w.write(claims, create("handins/"+id, data))
	if err := w.desk.Finish(context.Background(), c, l.Task, "first try", tokens); err != nil {
		w.t.Fatal(err)
	}
	return id
}

// The commits that verdict says a hand-in passed on.
const (
	passedBase = "ba5e0000ba5e0000ba5e0000ba5e0000ba5e0000"
	passedHead = "c0de0000c0de0000c0de0000c0de0000c0de0000"
)

// verdict has the checker judge a hand-in: a pass also marks it verified,
// and a fail says that its must-pass test failed.
func (w *world) verdict(l Lease, id, outcome string, readFirst ...problems.Place) {
	w.t.Helper()
	v := map[string]any{"problem": l.Problem, "task": l.Task, "handin": id, "specHash": l.SpecHash, "outcome": outcome, "createdAt": stamp(w.now())}
	h := w.handin("handins/" + id)
	for _, k := range []string{"author", "agent"} {
		if s := str(h, k); s != "" {
			v[k] = s
		}
	}
	writes := []dataapi.BatchWrite{create("verdicts/"+id, v)}
	if outcome == "pass" {
		writes = append(writes, update("handins/"+id, map[string]any{"verified": true}))
		body, err := json.Marshal(problems.Verdict{Task: l.Task, Passed: true, Base: passedBase, Head: passedHead, ReadFirst: readFirst, Others: w.others})
		if err != nil {
			w.t.Fatal(err)
		}
		v["body"] = string(body)
	} else {
		v["checks"] = []any{map[string]any{"name": "apply", "passed": true},
			map[string]any{"name": "must-pass", "passed": false, "detail": "./calc TestDouble failed"}}
		body, err := json.Marshal(problems.Verdict{Task: l.Task, Tests: []problems.TestResult{
			{Package: "./calc", Test: "TestZero", Result: "pass", Output: "all good\n"},
			{Package: "./calc", Test: "TestDouble", Result: "fail", Output: "double_test.go:9: Double(2) = 5, want 4\n--- FAIL: TestDouble\n"}}})
		if err != nil {
			w.t.Fatal(err)
		}
		v["body"] = string(body)
	}
	w.write(checkerClaims, writes...)
}

// The status feed puts each task on the map: waiting for a lock, open,
// leased, checking, verified, merged or closed. It says who holds a task,
// with which model and seat, and what they're doing, and lists each
// attempt with its hand-in. A hand-in shows to its author until the
// checker verifies it, and then to everyone.
func TestStatus(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	owner := func(ok func(Status) bool) Status { return w.feed(&olivia, Caller{Person: "olivia"}, "p1", ok) }

	st := owner(nil)
	if got := states(st); got != "t1=open t2=waiting-for-lock t3=open" {
		t.Fatalf("states %s", got)
	}
	if st.Problem != "p1" || st.Title != "Pilot" || st.Visibility != "members" || st.MaxAttempts != DefaultMaxAttempts ||
		st.NeedYou != 0 || len(st.Counts) != len(States) || st.Counts[StateOpen] != 2 || st.Counts[StateNoLock] != 1 ||
		!st.At.Equal(w.now()) {
		t.Fatalf("status %+v", st)
	}
	if t1 := taskIn(t, st, "t1"); t1.Title != "Task t1" || t1.Status != "open" || t1.Spec != "s-t1" ||
		t1.SpecHash != sum(specBody("p1", "t1")) || t1.Holder != nil || len(t1.Attempts) != 0 || len(t1.Attention) != 0 {
		t.Fatalf("t1 %+v", t1)
	}
	if t2 := taskIn(t, st, "t2"); t2.Spec != "" || t2.SpecHash != "" {
		t.Fatalf("t2 has no lock: %+v", t2)
	}

	// Alice's own agent takes t1 and says what it's doing.
	cc := Caller{Person: "alice", Agent: "cc", Model: "claude-opus-5"}
	l := w.next(cc)
	w.advance(time.Minute)
	if _, err := w.desk.Heartbeat(ctx, cc, "t1", "writing Double", 0); err != nil {
		t.Fatal(err)
	}
	st = owner(func(st Status) bool { h := taskIn(t, st, "t1").Holder; return h != nil && h.Doing == "writing Double" })
	t1 := taskIn(t, st, "t1")
	if h := t1.Holder; t1.State != StateLeased || h.Holder != "alice" || h.Agent != "cc" || h.Model != "claude-opus-5" ||
		h.Seat != SeatOwn || !h.Since.Equal(l.ClaimedAt) || !h.ExpiresAt.Equal(w.now().Add(DefaultLease)) ||
		!h.HoldEndsAt.Equal(l.ClaimedAt.Add(DefaultMaxHold)) || st.Counts[StateLeased] != 1 {
		t.Fatalf("t1 %+v, holder %+v", t1, t1.Holder)
	}

	// It hands in: the task waits for its verdict.
	w.advance(time.Minute)
	id := w.handIn(caller.Claims{Sub: "alice"}, cc, l, "https://github.com/o/r/pull/7")
	t1 = taskIn(t, owner(stateIs("t1", StateChecking)), "t1")
	if len(t1.Attempts) != 1 || t1.Holder != nil {
		t.Fatalf("t1 %+v", t1)
	}
	a := t1.Attempts[0]
	if a.Holder != "alice" || a.Agent != "cc" || a.Model != "claude-opus-5" || a.Seat != SeatOwn || a.SpecHash != l.SpecHash ||
		!a.Started.Equal(l.ClaimedAt) || !a.Ended.Equal(w.now()) || a.Outcome != ReasonDone || a.Note != "first try" {
		t.Fatalf("attempt %+v", a)
	}
	// Until the checker verifies it, a hand-in stays with its author, out
	// of even the owner's sight.
	if a.Handin != "" || a.Patch != "" || a.Verdict != "" {
		t.Fatalf("the owner sees alice's unverified hand-in: %+v", a)
	}
	for _, who := range []Caller{{Person: "alice"}, cc} {
		a := taskIn(t, w.feed(&caller.Claims{Sub: "alice"}, who, "p1", nil), "t1").Attempts[0]
		if a.Handin != id || a.Patch != "https://github.com/o/r/pull/7" || a.Verdict != "" || a.Verified {
			t.Fatalf("%+v sees %+v", who, a)
		}
	}

	// A failing verdict puts it back on the desk, and stays with alice.
	w.verdict(l, id, "fail")
	t1 = taskIn(t, owner(nil), "t1")
	if t1.State != StateOpen || t1.Attempts[0].Verdict != "" || len(t1.Attempts[0].Failed) != 0 {
		t.Fatalf("after a fail: %+v", t1)
	}
	if a := taskIn(t, w.feed(&caller.Claims{Sub: "alice"}, Caller{Person: "alice"}, "p1", nil), "t1").Attempts[0]; a.Verdict != "fail" || a.Verified ||
		!slices.Equal(a.Failed, []FailedCheck{{Check: "must-pass", Detail: "./calc TestDouble failed"}}) {
		t.Fatalf("alice sees %+v", a)
	}

	// The house agent takes t3 and passes: everyone sees that hand-in.
	hc := Caller{Agent: "house", Model: "house-1"}
	l3 := w.next(hc)
	if l3.Task != "t3" {
		t.Fatalf("house got %s", l3.Task)
	}
	id3 := w.handIn(house, hc, l3, "https://github.com/o/r/pull/8")
	w.waitFor(w.desk.Data, "releases", "task", "t3", 1)
	w.advance(time.Minute)
	special := problems.Place{Kind: problems.PlaceFixedValue, Path: "calc/calc.go", Line: 7, Why: "compares with 1200", Code: "if n == 1200 {"}
	w.verdict(l3, id3, "pass", special)
	vd, err := w.desk.Data.Get(ctx, "verdicts/"+id3)
	if err != nil {
		t.Fatal(err)
	}
	passedAt := bornAt(vd) // when the log took the verdict
	for _, who := range []struct {
		claims caller.Claims
		c      Caller
	}{{olivia, Caller{Person: "olivia"}}, {caller.Claims{Sub: "bob"}, bob}} {
		t3 := taskIn(t, w.feed(&who.claims, who.c, "p1", stateIs("t3", StateVerified)), "t3")
		if len(t3.Attempts) != 1 {
			t.Fatalf("t3 %+v", t3)
		}
		if a := t3.Attempts[0]; a.Holder != "agent:house" || a.Agent != "house" || a.Model != "house-1" || a.Seat != SeatHouse ||
			a.Handin != id3 || a.Patch != "https://github.com/o/r/pull/8" || a.Verdict != "pass" || !a.Verified {
			t.Fatalf("%s sees %+v", who.c.Person, a)
		}
		if reasons(t3) != NeedsMerge || !strings.HasPrefix(t3.Attention[0].Fix, "Review and merge https://github.com/o/r/pull/8. ") {
			t.Fatalf("%s sees that t3 needs %+v", who.c.Person, t3.Attention)
		}
		if r := t3.Attention[0].ReadFirst; len(r) != 1 || r[0].Place != special || !strings.HasPrefix(r[0].Link, "https://github.com/o/r/pull/8/files#diff-") {
			t.Fatalf("%s reads first %+v", who.c.Person, r)
		}
		// It was done when it passed; t1's failing verdict doesn't make it
		// done.
		st := w.feed(&who.claims, who.c, "p1", nil)
		if d := taskIn(t, st, "t3").DoneAt; !d.Equal(passedAt) || !taskIn(t, st, "t1").DoneAt.IsZero() {
			t.Fatalf("%s sees t3 done at %v, t1 at %v", who.c.Person, d, taskIn(t, st, "t1").DoneAt)
		}
		if f := st.Forecast; f.Done != 1 || f.Left != 2 || f.Need != 2 || f.TokensHigh != 0 || !f.FinishHigh.IsZero() || st.NeedYou != 1 {
			t.Fatalf("forecast %+v, and %d need you", f, st.NeedYou)
		}
	}

	// Bob takes t1; once his lease lapses, t1 reads as open again, as the
	// desk would hand it out.
	if l := w.next(bob); l.Task != "t1" {
		t.Fatalf("bob got %s", l.Task)
	}
	if h := taskIn(t, owner(stateIs("t1", StateLeased)), "t1").Holder; h.Holder != "bob" || h.Agent != "" || h.Seat != SeatPerson {
		t.Fatalf("holder %+v", h)
	}
	w.advance(DefaultLease + time.Second)
	if t1 := taskIn(t, owner(nil), "t1"); t1.State != StateOpen || t1.Holder != nil {
		t.Fatalf("after the lease lapsed: %+v", t1)
	}

	// A newer lock asks for a new attempt: the hand-in that passed on the
	// spec it replaced no longer counts.
	stricter := specBody("p1", "t3") + "# stricter\n"
	w.spec("p1", "t3", "s-t3-2", stricter)
	w.lock("p1", "t3", "s-t3-2", stricter, 20)
	t3 := taskIn(t, owner(func(st Status) bool { return taskIn(t, st, "t3").Spec == "s-t3-2" }), "t3")
	if t3.State != StateOpen || len(t3.Attempts) != 1 || t3.SpecHash != sum(stricter) || !t3.DoneAt.IsZero() || len(t3.Attention) != 0 {
		t.Fatalf("t3 after a new lock: %+v", t3)
	}

	// A task's area is its locked spec's, or its newest spec's while none
	// is locked.
	area := func(a string) string {
		return strings.Replace(specBody("p1", "t2"), "spec:\n", "spec:\n  area: "+a+"\n", 1)
	}
	w.spec("p1", "t2", "s-t2-calc", area("calc"))
	if t2 := taskIn(t, owner(nil), "t2"); t2.Area != "calc" {
		t.Fatalf("t2's area %q", t2.Area)
	}
	w.lock("p1", "t2", "s-t2-calc", area("calc"), 1)
	w.spec("p1", "t2", "s-t2-ui", area("ui"))
	// Its newer spec waits in the lock queue, but t2 itself works.
	w.card(testCard("p1", "t2", area("ui"), true, problems.RiskLow), "s-t2-ui", w.now())
	if t2 := taskIn(t, owner(stateIs("t2", StateOpen)), "t2"); t2.Area != "calc" || t2.Spec != "s-t2-calc" || len(t2.Attention) != 0 {
		t.Fatalf("t2 %+v", t2)
	}

	// The owner marks t3 done and closes t2.
	w.write(olivia, update("tasks/t3", map[string]any{"status": "done"}), update("tasks/t2", map[string]any{"status": "closed"}))
	st = owner(nil)
	if got := states(st); got != "t1=open t2=closed t3=merged" || st.Counts[StateMerged] != 1 || st.Counts[StateClosed] != 1 {
		t.Fatalf("states %s, counts %v", got, st.Counts)
	}
	// Merged by hand, after its pass on a spec a newer lock replaced: done,
	// but not when.
	if t3 := taskIn(t, st, "t3"); !t3.DoneAt.IsZero() || st.Forecast.Done != 1 || st.Forecast.Left != 1 || len(t3.Attention) != 0 {
		t.Fatalf("merged t3 %+v, forecast %+v", t3, st.Forecast)
	}
}

// A count of tokens reads as 0 unless it is a whole number of tokens from
// 1 to MaxAttemptTokens.
func TestTokensOf(t *testing.T) {
	for v, want := range map[any]int64{nil: 0, 0.0: 0, 1.0: 1, 4200.0: 4200, -3.0: 0, 2e9: 0, float64(MaxAttemptTokens): MaxAttemptTokens, "12": 0} {
		m := map[string]any{"tokens": v}
		if v == nil {
			m = map[string]any{}
		}
		if got := tokensOf(m, "tokens"); got != want {
			t.Errorf("tokensOf(%v) = %d, want %d", v, got, want)
		}
	}
}

// Each attempt says what it spent, by its holder's own count: the most a
// heartbeat said, or what the release said if that was more, so a lease
// that lapses keeps its last heartbeat's count. Tasks and the problem add
// them up, the holder's count so far included, and a count out of range
// is refused.
func TestStatusTokens(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	owner := func(ok func(Status) bool) Status { return w.feed(&olivia, Caller{Person: "olivia"}, "p1", ok) }
	cc := Caller{Person: "alice", Agent: "cc", Model: "claude-opus-5"}
	if l := w.next(cc); l.Task != "t1" {
		t.Fatalf("cc got %s", l.Task)
	}
	for _, n := range []int64{100, 40} {
		if _, err := w.desk.Heartbeat(ctx, cc, "t1", "counting", n); err != nil {
			t.Fatal(err)
		}
	}
	if hb, err := w.desk.Heartbeat(ctx, cc, "t1", "", 0); err != nil || hb.Tokens != 100 {
		t.Fatalf("a heartbeat with no count: %+v, %v", hb, err)
	}
	st := owner(func(st Status) bool { h := taskIn(t, st, "t1").Holder; return h != nil && h.Tokens == 100 })
	if t1 := taskIn(t, st, "t1"); t1.Tokens != 100 || st.Tokens != 100 {
		t.Fatalf("while held: task %+v, problem %d", t1, st.Tokens)
	}
	for _, bad := range []int64{-1, MaxAttemptTokens + 1} {
		if _, err := w.desk.Heartbeat(ctx, cc, "t1", "", bad); err == nil || !strings.Contains(err.Error(), "tokens "+strconv.FormatInt(bad, 10)+": want 0 to") {
			t.Errorf("heartbeat with %d: %v", bad, err)
		}
		if _, err := w.desk.Release(ctx, cc, "t1", WhyOther, "", bad); err == nil || !strings.Contains(err.Error(), "want 0 to") {
			t.Errorf("release with %d: %v", bad, err)
		}
		if err := w.desk.Finish(ctx, cc, "t1", "", bad); err == nil || !strings.Contains(err.Error(), "want 0 to") {
			t.Errorf("finish with %d: %v", bad, err)
		}
	}
	// It gives the task back saying it spent less than its heartbeat did:
	// the heartbeat's count stands.
	if _, err := w.desk.Release(ctx, cc, "t1", WhyTooBig, "", 80); err != nil {
		t.Fatal(err)
	}
	spent := map[string][]int64{"t1": {100}} // task -> each attempt's tokens, oldest first
	// Bob's lease lapses after one heartbeat, whose count the sweep keeps.
	w.advance(time.Second)
	lb := w.next(bob)
	if _, err := w.desk.Heartbeat(ctx, bob, lb.Task, "", 30); err != nil {
		t.Fatal(err)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	w.advance(DefaultLease + time.Second)
	if n, err := w.desk.Sweep(ctx, "p1"); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	spent[lb.Task] = append(spent[lb.Task], 30)
	// The house agent hands a task in, saying more than its heartbeat did.
	w.advance(time.Second)
	hc := Caller{Agent: "house", Model: "house-1"}
	lh := w.next(hc)
	if _, err := w.desk.Heartbeat(ctx, hc, lh.Task, "", 200); err != nil {
		t.Fatal(err)
	}
	w.handInSpent(house, hc, lh, "https://github.com/o/r/pull/8", 500)
	spent[lh.Task] = append(spent[lh.Task], 500)
	w.waitFor(w.desk.Data, "releases", "problem", "p1", 3)
	st = owner(func(st Status) bool { return st.Tokens == 630 })
	for task, want := range spent {
		ts := taskIn(t, st, task)
		var got []int64
		var total int64
		for _, a := range ts.Attempts {
			got, total = append(got, a.Tokens), total+a.Tokens
		}
		if !slices.Equal(got, want) || ts.Tokens != total {
			t.Errorf("%s: attempts spent %v, want %v; task total %d", task, got, want, ts.Tokens)
		}
	}
	if a := taskIn(t, st, lb.Task).Attempts; a[len(a)-1].Outcome != ReasonExpired && lb.Task != lh.Task {
		t.Errorf("bob's attempt %+v", a)
	}
}

// A forecast needs MinForecast done tasks. Each range comes from the done
// tasks that say what it needs, times the tasks left: from quartiles of the
// tokens they took, and from the time that they took together. Closed tasks
// count as neither.
func TestForecast(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	began := now.Add(-9 * time.Hour)
	done := func(tokens int64, hours int) TaskStatus {
		ts := TaskStatus{State: StateVerified, Tokens: tokens, created: began}
		if hours >= 0 {
			ts.DoneAt = now.Add(time.Duration(-hours) * time.Hour)
		}
		return ts
	}
	left := []TaskStatus{{State: StateOpen, Tokens: 7, created: began}, {State: StateLeased, created: began}, {State: StateNoLock, created: began}, {State: StateChecking, created: began}, {State: StateClosed, Tokens: 9}}
	cases := []struct {
		name  string
		tasks []TaskStatus
		want  Forecast
	}{
		{"nothing done", left, Forecast{Left: 4, Need: 3}},
		{"two done", append([]TaskStatus{done(10, 3), {State: StateMerged}}, left...), Forecast{Left: 4, Done: 2, Need: 1}},
		{"three done", append([]TaskStatus{done(100, 6), done(900, 5), done(200, 3)}, left...),
			Forecast{Left: 4, Done: 3, TokensLow: 400, TokensHigh: 3600, FinishLow: now.Add(7*time.Hour + 36*time.Minute), FinishHigh: now.Add(28*time.Hour + 24*time.Minute)}},
		{"four done", append([]TaskStatus{done(20, 3), done(50, 8), done(30, 2), done(10, 8)}, left[:1]...),
			Forecast{Left: 1, Done: 4, TokensLow: 10, TokensHigh: 50, FinishLow: now.Add(90 * time.Minute), FinishHigh: now.Add(4*time.Hour + 30*time.Minute)}},
		{"done tasks that don't say", append([]TaskStatus{done(0, 3), done(100, -1), done(200, 2), {State: StateMerged}}, left[:1]...),
			Forecast{Left: 1, Done: 4}},
		{"only some say", append([]TaskStatus{done(0, 3), done(100, -1), done(200, 2), {State: StateMerged, Tokens: 300}}, left[:1]...),
			Forecast{Left: 1, Done: 4, TokensLow: 100, TokensHigh: 300}},
		{"nothing left", []TaskStatus{done(1, 3), done(2, 2), done(3, 1), {State: StateClosed}}, Forecast{Done: 3}},
	}
	for _, c := range cases {
		got := forecast(c.tasks, now)
		got.FinishLow, got.FinishHigh = got.FinishLow.Round(time.Minute), got.FinishHigh.Round(time.Minute)
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The night of 27 December 2026 on Flyerbase's own board, in minutes: when somebody
// took up each item's tests, and when its change passed. The third one's first change passed
// after 535 minutes, and an agent's test took it back after 703. Three others were done days
// before, with tests that nobody wrote through the desk.
var night = [][2]int{{12, 444}, {207, 586}, {237, 731}, {260, 679}, {304, 554}, {321, 628}, {356, 589}}

// The next round goes like the last one, so its end is in the forecast's range from the first
// hour to the last, however many of its items are done or under way by then.
func TestForecastAsLately(t *testing.T) {
	const step = 30 * time.Minute // which is as close as it gets: nobody knows when one that is late gets done
	began := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	round := func(from, now time.Time, items [][2]int) (tasks []TaskStatus) {
		for _, m := range items {
			up, done := from.Add(time.Duration(m[0])*time.Minute), from.Add(time.Duration(m[1])*time.Minute)
			ts := TaskStatus{State: StateNoLock, created: from}
			if !up.After(now) {
				ts.Writes = []Attempt{{Started: up, Ended: up.Add(10 * time.Minute)}, {Started: up.Add(time.Hour)}}
			}
			if !done.After(now) {
				ts.State, ts.DoneAt = StateMerged, done
			}
			tasks = append(tasks, ts)
		}
		return tasks
	}
	before := []TaskStatus{{State: StateMerged, created: began.Add(-71 * time.Hour), DoneAt: began.Add(-46 * time.Hour)}}
	before = append(before, before[0], before[0])
	next := began.Add(17 * time.Hour)
	end := next.Add(731 * time.Minute)
	for now := next; now.Before(end); now = now.Add(step) {
		f := forecast(slices.Concat(before, round(began, now, night), round(next, now, night)), now)
		if f.FinishLow.After(end.Add(step)) || f.FinishHigh.Before(end.Add(-step)) || f.FinishHigh.Sub(f.FinishLow) > 7*time.Hour {
			t.Errorf("after %s: from %s to %s, and it takes %s", now.Sub(next), f.FinishLow.Sub(now), f.FinishHigh.Sub(now), end.Sub(now))
		}
	}

	// Items that one agent makes one after the other take turns, whenever they came up.
	var inTurn [][2]int
	for i := range 12 {
		inTurn = append(inTurn, [2]int{60 * i, 60*i + 60})
	}
	for done := 3; done < 12; done++ {
		now := began.Add(time.Duration(done)*time.Hour + 20*time.Minute)
		f := forecast(round(began, now, inTurn), now)
		if want := began.Add(12 * time.Hour); !f.FinishLow.Equal(want) || !f.FinishHigh.Equal(want) {
			t.Errorf("%d done in turn: from %s to %s, want %s", done, f.FinishLow, f.FinishHigh, want)
		}
	}

	// One that is late takes a little longer, and the later it is, the longer it may take.
	now := began.Add(4 * time.Hour)
	late := func(had time.Duration) TaskStatus {
		return TaskStatus{State: StateLeased, Writing: &Holder{Since: now.Add(-had)}}
	}
	three := round(began, now, [][2]int{{0, 100}, {20, 140}, {40, 180}})
	others := []TaskStatus{{State: StateClosed}, {State: StateInParts, Parts: []string{"a"}}} // which nobody works on
	for _, c := range []struct{ had, low, high time.Duration }{
		{0, 100 * time.Minute, 140 * time.Minute}, {time.Hour, 40 * time.Minute, 80 * time.Minute}, {130 * time.Minute, 10 * time.Minute, 32*time.Minute + 30*time.Second},
		{40 * time.Hour, 10 * time.Minute, 10 * time.Hour},
	} {
		if f := forecast(slices.Concat(three, others, []TaskStatus{late(c.had)}), now); f.FinishLow.Sub(now) != c.low || f.FinishHigh.Sub(now) != c.high {
			t.Errorf("under way for %s: from %s to %s, want %s to %s", c.had, f.FinishLow.Sub(now), f.FinishHigh.Sub(now), c.low, c.high)
		}
	}

	// Two of the last ones don't say enough, nor do any before the last seven.
	old := TaskStatus{State: StateMerged, created: began, DoneAt: now.Add(-time.Minute)}
	for name, tasks := range map[string][]TaskStatus{
		"two that say":   {old, three[0], three[1], late(0)},
		"three long ago": {old, old, old, old, old, three[0], three[1], three[2], late(0)},
	} {
		if _, _, ok := asLately(tasks, now); ok {
			t.Errorf("%s are enough", name)
		}
	}
}

// What a task took so far is the time in which there was something to do, by
// the tasks that got done in it, so that a few that are done within minutes
// don't promise the rest within the hour.
func TestPace(t *testing.T) {
	now := time.Date(2026, 12, 26, 23, 0, 0, 0, time.UTC)
	ago := func(hours float64) time.Time { return now.Add(-time.Duration(hours * float64(time.Hour))) }
	done := func(created, at float64) TaskStatus {
		return TaskStatus{State: StateMerged, created: ago(created), DoneAt: ago(at)}
	}
	open := func(created float64) TaskStatus { return TaskStatus{State: StateNoLock, created: ago(created)} }
	for _, c := range []struct {
		name  string
		tasks []TaskStatus
		one   time.Duration
		n     int
	}{
		{"no tasks", nil, 0, 0},
		{"none done", []TaskStatus{open(5)}, 5 * time.Hour, 0},
		{"three within minutes after a day", []TaskStatus{done(76, 49.8), done(76, 49.7), done(76, 49.6)}, 528 * time.Minute, 3},
		{"and new ones two days later", []TaskStatus{open(3), done(76, 49.8), open(3), done(76, 49.7), done(76, 49.6)}, 588 * time.Minute, 3},
		{"one after the other", []TaskStatus{done(10, 8), done(8, 6), done(6, 4)}, 2 * time.Hour, 3},
		{"one that began while another went on", []TaskStatus{done(10, 5), done(8, 6), done(7, 4)}, 2 * time.Hour, 3},
		{"others tell nothing", []TaskStatus{done(4, 2), {State: StateClosed, created: ago(90)}, {State: StateVerified, created: ago(80)},
			{State: StateInParts, created: ago(70), Parts: []string{"a"}}}, 2 * time.Hour, 1},
	} {
		if one, n := pace(c.tasks, now); one.Round(time.Second) != c.one || n != c.n {
			t.Errorf("%s: %s for one of %d, want %s of %d", c.name, one, n, c.one, c.n)
		}
	}
}

func TestQuartiles(t *testing.T) {
	for _, c := range []struct {
		in        []int
		low, high int
	}{
		{[]int{5}, 5, 5}, {[]int{2, 1}, 1, 2}, {[]int{3, 1, 2}, 1, 3}, {[]int{4, 3, 2, 1}, 1, 4},
		{[]int{5, 4, 3, 2, 1}, 2, 4}, {[]int{9, 1, 8, 2, 7, 3, 6, 4, 5}, 3, 7},
	} {
		in := slices.Clone(c.in)
		if low, high := quartiles(c.in); low != c.low || high != c.high || !slices.Equal(in, c.in) {
			t.Errorf("quartiles(%v) = %d, %d, want %d, %d", in, low, high, c.low, c.high)
		}
	}
}

// A done task was done when a hand-in on its locked spec first passed; one
// on a spec a newer lock replaced doesn't count.
func TestDoneAt(t *testing.T) {
	at := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	h := func(id, spec string) dataapi.Doc {
		return dataapi.Doc{Path: "handins/" + id, Data: map[string]any{"specHash": spec}}
	}
	hs := []dataapi.Doc{h("t1-1", "old"), h("t1-2", "new"), h("t1-3", "new"), h("t1-4", "new")}
	verdicts := map[string]verdict{"t1-1": {outcome: "pass", at: at}, "t1-2": {outcome: "pass", at: at.Add(2 * time.Hour)},
		"t1-3": {outcome: "pass", at: at.Add(time.Hour)}, "t1-4": {outcome: "fail", at: at}}
	for _, c := range []struct {
		state string
		want  time.Time
	}{{StateVerified, at.Add(time.Hour)}, {StateMerged, at.Add(time.Hour)}, {StateOpen, time.Time{}}, {StateChecking, time.Time{}}} {
		if got := doneAt(TaskStatus{State: c.state, SpecHash: "new"}, hs, verdicts); !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", c.state, got, c.want)
		}
	}
	if got := doneAt(TaskStatus{State: StateMerged, SpecHash: "other"}, hs, verdicts); !got.IsZero() {
		t.Errorf("done by hand: %v", got)
	}
	// A person turned down the one that passed first, and then the other: a
	// task that is merged all the same was done when the first of them passed.
	no := func(id string) {
		v := verdicts[id]
		v.rejected = &Rejected{By: "olivia"}
		verdicts[id] = v
	}
	no("t1-3")
	for _, state := range []string{StateVerified, StateMerged} {
		if got := doneAt(TaskStatus{State: state, SpecHash: "new"}, hs, verdicts); !got.Equal(at.Add(2 * time.Hour)) {
			t.Errorf("%s after a no: %v", state, got)
		}
	}
	no("t1-2")
	for state, want := range map[string]time.Time{StateVerified: {}, StateMerged: at.Add(time.Hour)} {
		if got := doneAt(TaskStatus{State: state, SpecHash: "new"}, hs, verdicts); !got.Equal(want) {
			t.Errorf("%s with none left: %v, want %v", state, got, want)
		}
	}
}

// Of the pull requests that passed on a task's locked spec, the first to
// pass is the one to merge.
func TestToMerge(t *testing.T) {
	at := time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)
	handin := func(id, spec string, verified bool) dataapi.Doc {
		return dataapi.Doc{Path: "handins/" + id, Data: map[string]any{"specHash": spec, "patch": "pull " + id, "verified": verified}}
	}
	verdicts := map[string]verdict{"failed": {outcome: "fail", at: at}, "second": {outcome: "pass", at: at.Add(2 * time.Minute)},
		"first": {outcome: "pass", at: at.Add(time.Minute)}, "third": {outcome: "pass", at: at.Add(3 * time.Minute)}, "old": {outcome: "pass", at: at},
		"rejected": {outcome: "pass", at: at, rejected: &Rejected{By: "olivia"}}}
	for want, hs := range map[string][]dataapi.Doc{
		"first": {handin("old", "s1", true), handin("failed", "s2", false), handin("waits", "s2", false), handin("second", "s2", true),
			handin("rejected", "s2", true), handin("first", "s2", false), handin("third", "s2", true)},
		"marked": {handin("marked", "s2", true)}, // its verdict doesn't show yet
	} {
		ts := TaskStatus{SpecHash: "s2"}
		ts.passing, ts.verdict = passing(ts.SpecHash, hs, verdicts)
		got := toMerge(ts, "p1")
		if len(got) != 1 || got[0].Reason != NeedsMerge || !strings.HasPrefix(got[0].Fix, "Review and merge pull "+want+". ") {
			t.Errorf("%+v, want %s merged", got, want)
		}
	}
}

// A task that waits for its merge names the places in its pull request that
// the checker found for a reviewer to read first, and where its diff shows
// them. They are those of the pull request to merge, not of another.
func TestReadFirst(t *testing.T) {
	const pull = "https://github.com/ns-consult/flyerbase/pull/640"
	at := time.Date(2026, 12, 24, 7, 0, 0, 0, time.UTC)
	special := problems.Place{Kind: problems.PlaceFixedValue, Path: "internal/problems/check.go", Line: 206, EndLine: 208, Why: "compares with 1200", Code: "if n == 1200 {"}
	object := problems.Place{Kind: problems.PlaceRarelyNeeded, Path: "internal/problems/x.syso", Line: 1, Why: "is built into its package, though it isn't Go"}
	verdictOn := func(v problems.Verdict) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	body := func(places ...problems.Place) string {
		return verdictOn(problems.Verdict{Passed: true, ReadFirst: places})
	}
	needs := func(pull, body string) Attention {
		t.Helper()
		handin := func(id, pull string) dataapi.Doc {
			return dataapi.Doc{Path: "handins/" + id, Data: map[string]any{"specHash": "s1", "patch": pull, "verified": true}}
		}
		ts := TaskStatus{Task: "t1", SpecHash: "s1"}
		ts.passing, ts.verdict = passing(ts.SpecHash, []dataapi.Doc{handin("later", "https://github.com/o/r/pull/9"), handin("h1", pull)},
			map[string]verdict{"h1": {outcome: "pass", at: at, body: body},
				"later": {outcome: "pass", at: at.Add(time.Minute), body: `{"readFirst":[{"path":"later.go","line":1}],"coverage":{"statements":9,"run":9}}`}})
		got := toMerge(ts, "p1")
		if len(got) != 1 || got[0].Pull != pull {
			t.Fatalf("needs %+v", got)
		}
		return got[0]
	}
	turnDown := " If it only suits the tests, turn it down: flyerbase desk reject -problem p1 -task t1 -why REASON"

	// GitHub's own page of this pull request names the file and the line so.
	const inCheck = pull + "/files#diff-40133cc25c96496f67f8eb61c9344efaa0da704954565c22acecf10952c98d8a"
	a := needs(pull, body(special))
	const passed = "Its pull request passed every check, and hasn't been merged yet."
	if !reflect.DeepEqual(a.ReadFirst, []Place{{special, inCheck + "R206"}}) || a.Detail != passed ||
		a.Fix != "Review and merge "+pull+". Start with the place in it that the checker names."+turnDown {
		t.Errorf("one place: %+v", a)
	}
	a = needs(pull, body(special, object))
	if len(a.ReadFirst) != 2 || a.ReadFirst[1].Place != object ||
		a.ReadFirst[1].Link != pull+"/files#diff-"+sum("internal/problems/x.syso") || // the file: it has no lines
		a.Fix != "Review and merge "+pull+". Start with the 2 places in it that the checker names."+turnDown {
		t.Errorf("two places: %+v", a)
	}
	b, err := json.Marshal(a)
	if err != nil || !strings.Contains(string(b), `"readFirst":[{"kind":"fixed-value","path":"internal/problems/check.go","line":206,"endLine":208,`+
		`"why":"compares with 1200","code":"if n == 1200 {","link":"`+inCheck+`R206"},{"kind":`) || !strings.Contains(string(b), `"pull":"`+pull+`"`) {
		t.Errorf("as JSON: %s, %v", b, err)
	}

	for name, body := range map[string]string{"none": body(), "a verdict from before": `{"passed":true}`, "no body": "", "not JSON": "{"} {
		if a := needs(pull, body); a.ReadFirst != nil || a.Coverage != nil || a.Detail != passed || a.Fix != "Review and merge "+pull+"."+turnDown {
			t.Errorf("%s: %+v", name, a)
		}
	}
	// It also says how much of the new code the tests run, if there is any.
	for c, want := range map[problems.Coverage]string{{Statements: 48, Run: 41}: passed + " The tests run 41 of its 48 new statements.", {}: passed} {
		a := needs(pull, verdictOn(problems.Verdict{Passed: true, Coverage: &c}))
		b, err := json.Marshal(a)
		if a.Detail != want || a.ReadFirst != nil || err != nil || !strings.HasSuffix(string(b), fmt.Sprintf(`,"coverage":{"statements":%d,"run":%d}}`, c.Statements, c.Run)) {
			t.Errorf("%+v: %s, %v", c, b, err)
		}
	}
	// Only github.com's links are known.
	for _, pull := range []string{"https://git.example.com/o/r/pull/8", "http://github.com/o/r/pull/8", "https://github.com/o/r/pull/8/files", "https://github.com/o/r/pull/x",
		"https://github.com/o/r/sub/pull/8", "https://github.com/o/r?a=/pull/8", "see https://github.com/o/r/pull/8", ""} {
		if a := needs(pull, body(special)); !reflect.DeepEqual(a.ReadFirst, []Place{{special, ""}}) {
			t.Errorf("in %q: %+v", pull, a.ReadFirst)
		}
	}
}

// What an agent has against a change comes before its merge, above all if the change
// fails a test that shows it.
func TestObjectionBeforeTheMerge(t *testing.T) {
	const (
		pull   = "https://github.com/o/r/pull/7"
		passed = "Its pull request passed every check, and hasn't been merged yet."
		merge  = "eview and merge " + pull
		down   = ". If it only suits the tests, turn it down: flyerbase desk reject -problem p1 -task t1 -why REASON"
		look   = "Look first at those tests, which flyerbase desk card -card c2 shows. If the task asks for what they check, lock them, which turns the change down. If it doesn't, "
	)
	objects := func(result string) []Reading {
		r := Reading{Objects: true, Says: "It is wrong for 7. "}
		if result != "none" {
			r.Test = &Brought{Spec: "s2", Card: "c2", Result: result}
		}
		return []Reading{r, {Says: "Fine."}}
	}
	judged := func(agrees bool) []Reading {
		rs := objects(TestsShow)
		rs[0].Test.Opinion = &Opinion{Agrees: agrees, Says: "I tried 7.\n"}
		return rs
	}
	for name, c := range map[string]struct {
		readings    []Reading
		gap         *Gap
		detail, fix string
	}{
		"nobody read it":           {nil, nil, passed, "R" + merge},
		"nobody objects":           {[]Reading{{Says: "Fine."}}, nil, passed, "R" + merge},
		"one that brought no test": {objects("none"), nil, passed + " An agent that read it objects: It is wrong for 7.", "Find out first whether that agent is right. If it isn't, r" + merge},
		"one whose test waits":     {objects(""), nil, passed + " An agent that read it objects: It is wrong for 7.", "Find out first whether that agent is right. If it isn't, r" + merge},
		"one whose test shows nothing": {objects(TestsShowNothing), nil, passed + " An agent that read it objects: It is wrong for 7.",
			"Find out first whether that agent is right. If it isn't, r" + merge},
		"one whose test shows it": {objects(TestsShow), nil, passed + " An agent that read it objects, and it fails the tests that the agent brought: It is wrong for 7.",
			look + "r" + merge},
		"one that another agent agrees with": {judged(true), nil, passed + " An agent that read it objects, and it fails the tests that the agent brought: It is wrong for 7." +
			" Another agent agrees with those tests: I tried 7.", look + "r" + merge},
		"one that another agent doesn't agree with": {judged(false), nil, passed + " An agent that read it objects, and it fails the tests that the agent brought: It is wrong for 7." +
			" Another agent doesn't agree with those tests: I tried 7.", look + "r" + merge},
		"and its own tests have a gap": {objects(TestsShow), &Gap{Card: "c1", Why: "A review sees it.", By: "olivia", Fakes: []PassingFake{{Name: "stub"}}},
			passed + " But its tests are known to let wrong fixes through (stub). Whoever locked them accepted that: A review sees it." +
				" An agent that read it objects, and it fails the tests that the agent brought: It is wrong for 7.",
			look + "check that " + pull + " is no fix like those, which flyerbase desk card -card c1 shows, then merge it"},
	} {
		ts := TaskStatus{Task: "t1", SpecHash: "s1", Gap: c.gap, Attempts: []Attempt{{Handin: "h0", Readings: objects("none")}, {Handin: "h1", Readings: c.readings}}}
		ts.passing = &dataapi.Doc{Path: "handins/h1", Data: map[string]any{"patch": pull}}
		if a := toMerge(ts, "p1"); len(a) != 1 || a[0].Detail != c.detail || a[0].Fix != c.fix+down {
			t.Errorf("%s: %+v, want %q and %q", name, a, c.detail, c.fix+down)
		}
	}
}

// A task that needs a person says why and what would fix it: no spec, a
// card that blocks locking, a spec waiting for its lock, an attempt that
// says its spec is wrong, or too many attempts on one spec. Its state
// stays what it is.
func TestStatusAttention(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	get := func(id string, ok func(TaskStatus) bool) TaskStatus {
		t.Helper()
		var ts TaskStatus
		w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool {
			ts = taskIn(t, st, id)
			return ok == nil || ok(ts)
		})
		return ts
	}
	says := func(ts TaskStatus, reason, detail string) {
		t.Helper()
		if reasons(ts) != reason || !strings.Contains(ts.Attention[0].Detail, detail) || ts.Attention[0].Fix == "" {
			t.Fatalf("%s needs %q (%+v), want %s saying %q", ts.Task, reasons(ts), ts.Attention, reason, detail)
		}
	}

	// A task nobody has drafted a spec for needs one.
	w.write(olivia, create("tasks/t4", map[string]any{"problem": "p1", "title": "Task t4", "contentHash": sum("t4"),
		"status": "open", "createdAt": stamp(w.now())})) // with t1, as it says, though written last: then by id
	says(get("t4", nil), NeedsSpec, "Nobody has drafted a spec")

	// A drafted spec needs nobody until its card is written; then it waits
	// for its lock, or for a new spec if the card blocks locking.
	if t2 := get("t2", nil); len(t2.Attention) != 0 {
		t.Fatalf("t2 needs %+v before its card", t2.Attention)
	}
	w.card(testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskHigh), "s-t2", w.now())
	says(get("t2", nil), NeedsLock, "Its spec s-t2 is ready to lock, at high risk.")
	w.card(testCard("p1", "t2", specBody("p1", "t2"), false, problems.RiskLow), "s-t2", w.now())
	t2 := get("t2", func(ts TaskStatus) bool { return reasons(ts) == NeedsSpec })
	says(t2, NeedsSpec, "s-t2, blocks locking: fake-passes: the fake stub passed every gate")
	if t2.State != StateNoLock || strings.Contains(t2.Attention[0].Fix, "accept") {
		t.Fatalf("t2 %s, %+v; its card lists no fake to accept", t2.State, t2.Attention)
	}

	// A locked task's newer spec is in the lock queue; the task itself
	// still works, so it needs nobody.
	t3fix := specBody("p1", "t3") + "# stricter\n"
	w.spec("p1", "t3", "s-t3-2", t3fix)
	w.card(testCard("p1", "t3", t3fix, false, problems.RiskLow), "s-t3-2", w.now())
	if t3 := get("t3", nil); len(t3.Attention) != 0 || t3.State != StateOpen {
		t.Fatalf("t3 %+v", t3)
	}

	// With one attempt allowed, an attempt that says the spec is wrong
	// leaves t1 needing both a fix and more attempts.
	w.write(olivia, update("problems/p1", map[string]any{"maxAttempts": 1}))
	w.next(alice)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	if _, err := w.desk.Release(ctx, alice, "t1", WhySpecSeemsWrong, "TestDouble can't fail", 0); err != nil {
		t.Fatal(err)
	}
	t1 := get("t1", func(ts TaskStatus) bool { return len(ts.Attention) == 2 })
	if reasons(t1) != NeedsSpecFix+" "+NeedsOverAttempts || t1.State != StateOpen ||
		!strings.Contains(t1.Attention[0].Detail, "An attempt gave it back saying its spec seems wrong: TestDouble can't fail") ||
		!strings.Contains(t1.Attention[1].Detail, "has had 1 attempt, and the problem allows 1") {
		t.Fatalf("t1 %+v", t1.Attention)
	}

	// With a fixed spec on its way, t1 needs nobody; once the card says it
	// can be locked, only that lock, and once locked, nothing.
	fixed := specBody("p1", "t1") + "# fixed\n"
	w.spec("p1", "t1", "s-t1-2", fixed)
	if t1 := get("t1", nil); len(t1.Attention) != 0 {
		t.Fatalf("t1 %+v", t1.Attention)
	}
	w.card(testCard("p1", "t1", fixed, true, problems.RiskHigh), "s-t1-2", w.now())
	says(get("t1", nil), NeedsLock, "Its spec s-t1-2 is ready to lock")
	w.lock("p1", "t1", "s-t1-2", fixed, 5)
	if t1 := get("t1", func(ts TaskStatus) bool { return ts.Spec == "s-t1-2" }); len(t1.Attention) != 0 {
		t.Fatalf("t1 %+v", t1.Attention)
	}

	// The desk hands out no task whose locked spec has had its attempts.
	w.advance(time.Minute)
	hc := Caller{Agent: "house"}
	l := w.next(hc)
	if l.Task != "t1" {
		t.Fatalf("house got %s", l.Task)
	}
	id := w.handIn(house, hc, l, "https://github.com/o/r/pull/3")
	w.waitFor(w.desk.Data, "releases", "task", "t1", 2)
	// A hand-in being checked needs nobody yet; failing, it's out of
	// attempts.
	if t1 := get("t1", func(ts TaskStatus) bool { return ts.State == StateChecking }); len(t1.Attention) != 0 {
		t.Fatalf("t1 %+v", t1.Attention)
	}
	w.verdict(l, id, "fail")
	says(get("t1", nil), NeedsOverAttempts, "has had 1 attempt")
	l3 := w.next(hc)
	if l3.Task != "t3" {
		t.Fatalf("house got %s", l3.Task)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	if _, err := w.desk.Release(ctx, hc, "t3", WhySpecSeemsWrong, "", 0); err != nil {
		t.Fatal(err)
	}
	// t3's newer spec has a card that blocks locking, so it is no fix.
	t3 := get("t3", func(ts TaskStatus) bool { return len(ts.Attention) == 3 })
	if reasons(t3) != NeedsSpecFix+" "+NeedsOverAttempts+" "+NeedsSpec || t3.Attention[0].Detail != "An attempt gave it back saying its spec seems wrong." ||
		!strings.Contains(t3.Attention[2].Detail, "s-t3-2, blocks locking") {
		t.Fatalf("t3 %+v", t3.Attention)
	}
	if _, err := w.desk.Next(ctx, bob, "p1"); !errors.Is(err, ErrNoTask) {
		t.Fatalf("bob was handed a task: %v", err)
	}
	// All of that is for agents that write tests, until none has come for a
	// while.
	st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil)
	if st.MaxAttempts != 1 || st.NeedYou != 0 || states(st) != "t1=open t4=waiting-for-lock t2=waiting-for-lock t3=open" {
		t.Fatalf("status %s, %d need you, max %d", states(st), st.NeedYou, st.MaxAttempts)
	}
	w.clock = time.Now().Add(WriteWithin)
	if st = w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil); st.NeedYou != 4 {
		t.Fatalf("with no writer for long, %d need you", st.NeedYou)
	}
}

// A card that misses an attack on its spec isn't ready to lock, as the
// lock queue has it, so its task needs nobody until the checker has written
// the next one.
func TestStatusCardMissesAnAttack(t *testing.T) {
	w := attackWorld(t)
	needs := func(when, want string) {
		t.Helper()
		var got string
		w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool {
			got = reasons(taskIn(t, st, "t2"))
			return true
		})
		if got != want {
			t.Fatalf("%s, t2 needs %q, want %q", when, got, want)
		}
	}
	needs("before any attack", "")
	first, err := w.attack(bobsAssistant, "s-t2", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	needs("before its card", "")
	card := testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskLow)
	w.card(covering(card, first), "s-t2", w.now())
	needs("with its card", NeedsLock)
	second, err := w.attack(alicesAssistant, "s-t2", sampleAttack())
	if err != nil {
		t.Fatal(err)
	}
	needs("after another attack", "")
	if e := entry(w.queue(asOlivia, "olivia"), "t2"); e.State != CardUnchecked {
		t.Fatalf("the lock queue has it %s", e.State)
	}
	w.card(covering(card, first, second), "s-t2", w.now().Add(time.Minute))
	needs("with the next card", NeedsLock)
}

// A spec that no agent attacks needs a person who sends one: the checker
// writes no card before that, and without a card nobody can lock it. A lock
// assistant of the problem's own gets a quarter of an hour first. A stuck task
// with a newer spec needs only what that spec waits for.
func TestStatusNeedsAnAttack(t *testing.T) {
	w := attackWorld(t)
	needs := func(task, reason string) Attention {
		t.Helper()
		var ts TaskStatus
		w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool {
			ts = taskIn(t, st, task)
			return reasons(ts) == reason
		})
		if reason == "" {
			return Attention{}
		}
		return ts.Attention[0]
	}
	// after sets the desk's clock to a time after the log had a spec.
	after := func(spec string, d time.Duration) { w.clock = w.logged("specs/" + spec).Add(d) }
	attack := func(a Assistant, spec string) problems.AttackRecord {
		t.Helper()
		rec, err := w.attack(a, spec, sampleAttack())
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	after("s-t2", 15*time.Minute-time.Second)
	needs("t2", "")
	after("s-t2", 15*time.Minute)
	w.desk.JoinURL = "https://desk.example.com/join.txt"
	if a := needs("t2", NeedsAttack); a.Tell != "Read https://desk.example.com/join.txt and work on problem p1." {
		t.Fatalf("t2 says %+v", a)
	}
	w.desk.JoinURL = ""
	if a := needs("t2", NeedsAttack); a.Tell != "" || a.Detail != "No agent has tried to cheat the tests of its newest spec, s-t2, yet. The checker writes the card that a lock needs once one has." ||
		a.Fix != "Have one of your agents attack the tests: flyerbase desk review -problem p1 hands out one spec at a time, as desk_review_next does." {
		t.Fatalf("t2 says %+v", a)
	}
	needs("t4", NeedsLock) // it has a card, though no attack
	rec := attack(bobsAssistant, "s-t2")
	needs("t2", "")
	w.card(covering(testCard("p1", "t2", specBody("p1", "t2"), true, problems.RiskLow), rec), "s-t2", w.now())
	needs("t2", NeedsLock)

	w.giveBack(alice, "t1", WhySpecSeemsWrong, "TestDouble can't fail")
	needs("t1", NeedsSpecFix)
	fixed := specBody("p1", "t1") + "# fixed\n"
	w.spec("p1", "t1", "s-t1-2", fixed)
	after("s-t1-2", time.Second)
	needs("t1", "")
	after("s-t1-2", 15*time.Minute)
	needs("t1", NeedsAttack)
	rec = attack(bobsAssistant, "s-t1-2")
	needs("t1", "")
	w.card(covering(testCard("p1", "t1", fixed, false, problems.RiskLow), rec), "s-t1-2", w.now())
	needs("t1", NeedsSpecFix+" "+NeedsSpec) // the new spec can't be locked either
	w.card(covering(testCard("p1", "t1", fixed, true, problems.RiskHigh), rec), "s-t1-2", w.now().Add(time.Second))
	needs("t1", NeedsLock)
}

// The board says who can attack a spec: not its writer's agents, unless the
// writer is the problem's owner and nobody has to guess at the model that wrote
// it, and none on a model of the family that did, as far as the spec says. It
// gives the line to tell that agent, if the desk has a join.txt that says how.
func TestWhoAttacks(t *testing.T) {
	const how = ": flyerbase desk review -problem roadmap hands out one spec at a time, as desk_review_next does."
	const line = "Read https://desk.example.com/join.txt and work on problem roadmap."
	for _, c := range []struct{ writer, model, want string }{
		{"", "house-1", "Have one of your agents attack the tests"},
		{"", "roadmap-planner-claude-1", "Have one of your agents attack the tests, on a model that isn't from Anthropic"},
		{"alice", "", "Have someone other than the writer send an agent to attack the tests"},
		{"alice", "gpt-5.1", "Have someone other than the writer send an agent to attack the tests, on a model that isn't from OpenAI"},
		{"olivia", "", "Have one of your agents attack the tests"},
		{"olivia", "claude-opus-5-5", "Have one of your agents attack the tests, on a model that isn't from Anthropic"},
		{"olivia", "model-7", "Have someone other than the writer send an agent to attack the tests"},
	} {
		spec := dataapi.Doc{Path: "specs/s1", Data: map[string]any{"problem": "roadmap", "writer": c.writer, "model": c.model}}
		if fix, tell := (&board{owner: "olivia"}).whoAttacks(spec); fix != c.want+how || tell != "" {
			t.Errorf("a spec by %q on %q: %q, and tell it %q", c.writer, c.model, fix, tell)
		}
		if fix, tell := (&board{owner: "olivia", joinURL: "https://desk.example.com/join.txt"}).whoAttacks(spec); fix != c.want+". Tell it: "+line || tell != line {
			t.Errorf("with a join.txt, a spec by %q on %q: %q, and tell it %q", c.writer, c.model, fix, tell)
		}
	}
}

// Anyone reads a public problem's feed, and only members a members-only
// one's. A house agent sees its own hand-in, and a hand-in that no
// release names shows only with the hand-in.
func TestStatusVisibility(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := w.desk.Status(ctx, Client{URL: w.url}, Caller{}, "p1"); status(err) != 403 {
		t.Fatalf("a guest read p1's feed: %v", err)
	}
	if _, err := w.desk.Status(ctx, as(w.url, caller.Claims{Sub: "mallory"}), Caller{Person: "mallory"}, "p1"); status(err) != 403 {
		t.Fatalf("mallory read p1's feed: %v", err)
	}
	guest := func(ok func(Status) bool) TaskStatus {
		t.Helper()
		st := w.feed(nil, Caller{}, "pub", ok)
		if st.Visibility != "public" || len(st.Tasks) != 1 {
			t.Fatalf("pub %+v", st)
		}
		return st.Tasks[0]
	}
	if pt1 := guest(nil); pt1.State != StateOpen || pt1.Spec != "s-pt1" {
		t.Fatalf("pt1 %+v", pt1)
	}

	hc := Caller{Agent: "house"}
	l, err := w.desk.Next(ctx, hc, "pub")
	if err != nil {
		t.Fatal(err)
	}
	id := w.handIn(house, hc, l, "https://github.com/o/r/pull/5")
	w.waitFor(w.desk.Data, "releases", "task", "pt1", 1)
	if a := guest(stateIs("pt1", StateChecking)).Attempts; len(a) != 1 || a[0].Handin != "" || a[0].Holder != "agent:house" {
		t.Fatalf("a guest sees %+v", a)
	}
	if a := w.feed(&house, hc, "pub", nil).Tasks[0].Attempts; len(a) != 1 || a[0].Handin != id {
		t.Fatalf("house sees %+v", a)
	}
	for _, who := range []Caller{{Person: "olivia"}, {Person: "olivia", Agent: "house"}} {
		if a := w.feed(&olivia, who, "pub", nil).Tasks[0].Attempts; len(a) != 1 || a[0].Handin != "" {
			t.Fatalf("%+v sees %+v", who, a)
		}
	}

	// The owner hands in without the desk: that attempt is hers alone, and
	// with no lease it goes by when she handed in.
	w.advance(time.Minute)
	w.write(olivia, create("handins/pt1-by-hand", map[string]any{"problem": "pub", "task": "pt1", "specHash": l.SpecHash,
		"patch": "https://github.com/o/r/pull/6", "author": "olivia", "createdAt": stamp(w.now())}))
	a := w.feed(&olivia, Caller{Person: "olivia"}, "pub", nil).Tasks[0].Attempts
	if len(a) != 2 || a[0].Handin != "" || a[1].Handin != "pt1-by-hand" || a[1].Holder != "olivia" || a[1].Seat != SeatPerson ||
		a[1].Outcome != ReasonDone || !a[1].Started.IsZero() || !a[1].Ended.Equal(w.now()) {
		t.Fatalf("olivia sees %+v", a)
	}
	// So does the house agent's, named after a lease that never ended.
	started := w.now().Add(-time.Hour)
	byHouse := "pt1-" + strconv.FormatInt(started.UnixNano(), 10)
	w.write(house, create("handins/"+byHouse, map[string]any{"problem": "pub", "task": "pt1", "specHash": l.SpecHash,
		"patch": "https://github.com/o/r/pull/9", "agent": "house", "createdAt": stamp(w.now())}))
	a = w.feed(&house, hc, "pub", nil).Tasks[0].Attempts
	if len(a) != 2 || a[0].Handin != byHouse || a[0].Holder != "agent:house" || a[0].Agent != "house" || a[0].Seat != SeatHouse ||
		!a[0].Started.Equal(started) || a[1].Handin != id {
		t.Fatalf("house sees %+v", a)
	}
	if a := guest(nil).Attempts; len(a) != 1 {
		t.Fatalf("a guest sees %+v", a)
	}

	// Verified, the house agent's hand-in is everyone's to read. The task
	// was done when that hand-in passed, not when the other one failed.
	w.verdict(l, byHouse, "fail")
	w.verdict(l, id, "pass")
	pt1 := guest(stateIs("pt1", StateVerified))
	if a := pt1.Attempts; len(a) != 1 || a[0].Handin != id || a[0].Patch != "https://github.com/o/r/pull/5" ||
		a[0].Verdict != "pass" || !a[0].Verified {
		t.Fatalf("a guest sees %+v", a)
	}
	vd, err := w.desk.Data.Get(ctx, "verdicts/"+id)
	if err != nil {
		t.Fatal(err)
	}
	if !pt1.DoneAt.Equal(bornAt(vd)) {
		t.Fatalf("pt1 done at %v, not when it passed (%v)", pt1.DoneAt, bornAt(vd))
	}
}

// attempts pairs each release with the hand-in named after its lease and
// keeps hand-ins no release names, by start, or else end, then id. Until a
// hand-in is verified it shows only to whoever made it.
func TestAttempts(t *testing.T) {
	at := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	name := func(d time.Duration) string { return "t1-" + strconv.FormatInt(at.Add(d).UnixNano(), 10) }
	h := func(id string, data map[string]any) dataapi.Doc {
		data["patch"] = "https://github.com/o/r/pull/1"
		return dataapi.Doc{Path: "handins/" + id, Data: data}
	}
	bobs, houses := name(0), name(-time.Hour)
	rs := []Release{{Task: "t1", Holder: "bob", Reason: ReasonDone, StartedAt: at, At: at.Add(time.Hour), id: bobs},
		// started as alice's hand-ins ended: it ended later, so it goes after them.
		{Task: "t1", Holder: "dave", Reason: ReasonExpired, StartedAt: at.Add(2 * time.Hour), At: at.Add(4 * time.Hour), id: name(2 * time.Hour)}}
	hs := []dataapi.Doc{
		h(bobs, map[string]any{"author": "bob", "createdAt": stamp(at.Add(time.Hour))}),
		h("t1-b", map[string]any{"author": "alice", "createdAt": stamp(at.Add(2 * time.Hour))}),
		h("t1-a", map[string]any{"author": "alice", "createdAt": stamp(at.Add(2 * time.Hour))}),
		h(houses, map[string]any{"agent": "house", "createdAt": stamp(at)}),
		h("t1-x", map[string]any{"createdAt": stamp(at.Add(3 * time.Hour))}), // names nobody
		h("t1-y", map[string]any{"author": "carol", "createdAt": stamp(at.Add(3 * time.Hour))}),
	}
	// carol's passed, and the checker hasn't marked it verified yet.
	verdicts := map[string]verdict{bobs: {outcome: "fail", failed: []FailedCheck{{Check: "apply", Detail: "it changes nothing"}}},
		"t1-y": {outcome: "pass"}}
	for _, c := range []struct {
		who  Caller
		want string
	}{
		{Caller{Person: "alice"}, "bob alice:t1-a alice:t1-b dave carol:t1-y:pass+"},
		{Caller{Person: "bob", Agent: "cc"}, "bob:" + bobs + ":fail:apply dave carol:t1-y:pass+"},
		{Caller{Agent: "house"}, "agent:house:" + houses + " bob dave carol:t1-y:pass+"},
		{Caller{Person: "olivia", Agent: "house"}, "bob dave carol:t1-y:pass+"},
		{Caller{}, "bob dave carol:t1-y:pass+"},
	} {
		var got []string
		for _, a := range attempts(rs, hs, verdicts, c.who) {
			s := strings.Join(nonEmpty(a.Holder, a.Handin, a.Verdict), ":")
			for _, f := range a.Failed {
				s += ":" + f.Check
			}
			if a.Verified {
				s += "+"
			}
			got = append(got, s)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%+v sees %s, want %s", c.who, strings.Join(got, " "), c.want)
		}
	}
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func TestTaskState(t *testing.T) {
	h := func(id, spec string, verified bool) dataapi.Doc {
		return dataapi.Doc{Path: "handins/" + id, Data: map[string]any{"specHash": spec, "verified": verified}}
	}
	held := &Holder{Holder: "bob"}
	for _, c := range []struct {
		name     string
		ts       TaskStatus
		hs       []dataapi.Doc
		verdicts map[string]verdict
		want     string
	}{
		{"closed", TaskStatus{Status: "closed", SpecHash: "s"}, nil, nil, StateClosed},
		{"done", TaskStatus{Status: "done", SpecHash: "s"}, nil, nil, StateMerged},
		{"no lock", TaskStatus{Status: "open"}, []dataapi.Doc{h("a", "s", true)}, nil, StateNoLock},
		{"open", TaskStatus{Status: "open", SpecHash: "s"}, nil, nil, StateOpen},
		{"leased", TaskStatus{Status: "open", SpecHash: "s", Holder: held}, nil, nil, StateLeased},
		{"checking", TaskStatus{Status: "open", SpecHash: "s", Holder: held}, []dataapi.Doc{h("a", "s", false)}, nil, StateChecking},
		{"failed", TaskStatus{Status: "open", SpecHash: "s"}, []dataapi.Doc{h("a", "s", false)}, map[string]verdict{"a": {outcome: "fail"}}, StateOpen},
		{"verified", TaskStatus{Status: "open", SpecHash: "s"}, []dataapi.Doc{h("a", "s", false), h("b", "s", true)}, nil, StateVerified},
		{"passed", TaskStatus{Status: "open", SpecHash: "s"}, []dataapi.Doc{h("a", "s", false)}, map[string]verdict{"a": {outcome: "pass"}}, StateVerified},
		{"replaced", TaskStatus{Status: "open", SpecHash: "s2"}, []dataapi.Doc{h("a", "s", true), h("b", "s", false)}, nil, StateOpen},
	} {
		if got := c.ts.state(c.hs, c.verdicts); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// Unmerged lists the hand-ins that passed on the locked specs of open
// tasks, oldest first, each with its task and verdict.
func TestUnmerged(t *testing.T) {
	w := newWorld(t)
	checker := &Desk{Data: as(w.url, checkerClaims)}
	list := func(when string, want ...string) {
		t.Helper()
		got, err := checker.Unmerged(context.Background(), "p1")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, u := range got {
			id := lastSegment(u.Handin.Path)
			if u.Verdict.Path != "verdicts/"+id || u.Task.Path != "tasks/"+str(u.Handin.Data, "task") || str(u.Task.Data, "title") == "" {
				t.Fatalf("%s: %+v", when, u)
			}
			ids = append(ids, id)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("%s: %v, want %v", when, ids, want)
		}
	}
	handIn := func(who string) (Lease, string) {
		t.Helper()
		w.advance(time.Second)
		c := Caller{Person: who}
		l := w.next(c)
		id := w.handIn(caller.Claims{Sub: who}, c, l, "https://github.com/o/r/pull/7")
		w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
		return l, id
	}
	list("with no hand-in")
	l1, id1 := handIn("alice")
	l3, id3 := handIn("bob")
	list("before any verdict")
	w.verdict(l1, id1, "fail")
	list("after one failed")
	l1, id1 = handIn("bob")
	w.verdict(l1, id1, "pass")
	w.verdict(l3, id3, "pass")
	list("once both tasks have one that passed", id3, id1)

	changed := specBody("p1", "t1") + "# and for negative numbers\n"
	w.spec("p1", "t1", "s-t1-2", changed)
	w.lock("p1", "t1", "s-t1-2", changed, 1)
	list("after a new lock on t1", id3)
	w.write(olivia, update("tasks/t3", map[string]any{"status": "done"}))
	list("once t3 is done")
}

// Passed lists those of tasks marked done since a time as well, and says
// which were turned down. A task its owner closed has none.
func TestPassed(t *testing.T) {
	w := newWorld(t)
	checker := &Desk{Data: as(w.url, checkerClaims)}
	list := func(when string, since time.Time, want ...string) {
		t.Helper()
		got, err := checker.Passed(context.Background(), "p1", since)
		if ids := passedIDs(t, got); err != nil || !slices.Equal(ids, want) {
			t.Fatalf("%s: %v, %v; want %v", when, ids, err, want)
		}
	}
	list("with no hand-in", time.Time{})
	first := w.next(alice)
	id1 := w.passed(first, "https://github.com/o/r/pull/7")
	w.advance(time.Second)
	id3 := w.passed(w.waitUntilNext(t, "t3"), "https://github.com/o/r/pull/8")
	list("with both open", w.now().Add(time.Hour*24*365*10), id1, id3)
	w.write(checkerClaims, create("rejections/"+id1, map[string]any{"problem": "p1", "task": "t1", "handin": id1, "specHash": first.SpecHash,
		"commit": strings.Repeat("a", 40), "reason": "it broke sign-in", "createdAt": w.now().Format(time.RFC3339Nano)}))
	w.written("rejections/" + id1)
	w.write(checkerClaims, update("tasks/t3", map[string]any{"status": "done"}))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t3", StateMerged))
	done := *w.written("tasks/t3").UpdateTime
	list("with t3 done", done, id1+" no", id3)
	list("with t3 done for long", done.Add(time.Nanosecond), id1+" no")
	w.write(olivia, update("tasks/t3", map[string]any{"status": "closed"}))
	list("with t3 closed", time.Time{}, id1+" no")
}

// passedIDs are the hand-ins listed, in order, and which of them were turned down.
func passedIDs(t *testing.T, ps []Passed) []string {
	t.Helper()
	var ids []string
	for _, p := range ps {
		id := lastSegment(p.Handin.Path)
		if p.Verdict.Path != "verdicts/"+id || p.Task.Path != "tasks/"+str(p.Handin.Data, "task") {
			t.Fatalf("listed %+v", p)
		}
		if p.Rejected != nil {
			id += " no"
		}
		if p.Outdated {
			id += " old"
		}
		ids = append(ids, id)
	}
	return ids
}

// Collected lists those of done tasks until a release has taken their work to the
// main branch, and for a while after that.
func TestCollected(t *testing.T) {
	w := newWorld(t)
	w.collects()
	checker := &Desk{Data: as(w.url, checkerClaims)}
	at := w.now()
	list := func(when string, since time.Time, want ...string) {
		t.Helper()
		got, err := checker.Collected(context.Background(), "p1", since)
		if ids := passedIDs(t, got); err != nil || !slices.Equal(ids, want) {
			t.Fatalf("%s: %v, %v; want %v", when, ids, err, want)
		}
	}
	list("with no hand-in", at)
	id1 := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	w.advance(time.Second)
	id3 := w.passed(w.waitUntilNext(t, "t3"), "https://github.com/o/r/pull/8")
	list("with both open", at.Add(24*time.Hour), id1, id3)
	w.write(checkerClaims, merged("t1"))
	w.write(checkerClaims, merged("t3"))
	list("with both on the branch", at.Add(24*time.Hour), id1, id3)
	w.write(checkerClaims, released("t1", commitOf("a1"), at))
	list("with t1 released", at, id1, id3)
	list("with t1 released for long", at.Add(time.Nanosecond), id3)
	w.write(olivia, update("tasks/t3", map[string]any{"status": "closed"}))
	list("with t3 closed", at, id1)
}

// Once newer tests are locked, what passed the older ones doesn't count any more. Of
// a task that is done, Collected has it all the same, as out of date: the work is
// somewhere, and only the checker can say where.
func TestCollectedOutdated(t *testing.T) {
	w := newWorld(t)
	w.collects()
	checker := &Desk{Data: as(w.url, checkerClaims)}
	at := w.now()
	list := func(when string, since time.Time, want ...string) {
		t.Helper()
		got, err := checker.Collected(context.Background(), "p1", since)
		if ids := passedIDs(t, got); err != nil || !slices.Equal(ids, want) {
			t.Fatalf("%s: %v, %v; want %v", when, ids, err, want)
		}
	}
	id1 := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	w.advance(time.Second)
	id3 := w.passed(w.waitUntilNext(t, "t3"), "https://github.com/o/r/pull/8")
	newer := func(task string) string { return specBody("p1", task) + "# and for negative numbers\n" }
	for _, task := range []string{"t1", "t3"} {
		w.spec("p1", task, "s-"+task+"-2", newer(task))
	}
	w.lock("p1", "t1", "s-t1-2", newer("t1"), 1)
	list("with newer tests on t1, which is open", at, id3)
	w.write(checkerClaims, merged("t1"))
	w.write(checkerClaims, merged("t3"))
	list("with both on the branch", at, id1+" old", id3)
	w.lock("p1", "t3", "s-t3-2", newer("t3"), 1)
	list("with newer tests on both", at, id1+" old", id3+" old")
	w.write(checkerClaims, released("t3", commitOf("a1"), at))
	list("with t3 released", at, id1+" old", id3+" old")
	list("with t3 released for long", at.Add(time.Nanosecond), id1+" old")
	if ps, err := checker.Passed(context.Background(), "p1", time.Time{}); err != nil || len(ps) != 0 {
		t.Fatalf("without a branch, %v count, %v", passedIDs(t, ps), err)
	}
}

// A stuck task's newer spec is its fix only if nobody has locked it yet.
func TestAttentionNewerSpecLocked(t *testing.T) {
	b := &board{newest: map[string]dataapi.Doc{"t1": {Path: "specs/s2"}}, locked: map[string][]string{"s1": {"olivia"}, "s2": {"olivia"}},
		cards: map[string][]card{"s2": {{lockable: true, risk: problems.RiskLow}}}}
	ts := TaskStatus{Task: "t1", Spec: "s1", SpecHash: "h1"}
	got := b.attention(ts, []Release{{Holder: "bob", SpecHash: "h1", Why: WhySpecSeemsWrong}}, problem{maxAttempts: 5}, time.Now())
	if reasons(TaskStatus{Attention: got}) != NeedsSpecFix {
		t.Fatalf("%+v", got)
	}
}

func TestProblemOf(t *testing.T) {
	for _, c := range []struct {
		data map[string]any
		want int
	}{
		{map[string]any{"maxAttempts": 3.0}, 3}, {map[string]any{}, DefaultMaxAttempts},
		{map[string]any{"maxAttempts": 0.0}, DefaultMaxAttempts}, {map[string]any{"maxAttempts": "3"}, DefaultMaxAttempts},
	} {
		if got := problemOf("p1", c.data).maxAttempts; got != c.want {
			t.Errorf("%v: maxAttempts %d, want %d", c.data, got, c.want)
		}
	}
}

// A release from before releases said when their lease began takes it
// from its id.
func TestReleaseOf(t *testing.T) {
	at := time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)
	path := "releases/t1-" + strconv.FormatInt(at.UnixNano(), 10)
	if r := releaseOf(dataapi.Doc{Path: path, Data: map[string]any{"task": "t1"}}); !r.StartedAt.Equal(at) {
		t.Errorf("started %v, want %v", r.StartedAt, at)
	}
	later := at.Add(time.Minute)
	if r := releaseOf(dataapi.Doc{Path: path, Data: map[string]any{"task": "t1", "startedAt": stamp(later)}}); !r.StartedAt.Equal(later) {
		t.Errorf("started %v, want %v", r.StartedAt, later)
	}
}

func TestSeatOf(t *testing.T) {
	for _, c := range []struct{ holder, agent, want string }{
		{"agent:house", "house", SeatHouse}, {"alice", "cc", SeatOwn}, {"alice", "", SeatPerson},
	} {
		if got := seatOf(c.holder, c.agent); got != c.want {
			t.Errorf("seatOf(%q, %q) = %s, want %s", c.holder, c.agent, got, c.want)
		}
	}
}

func TestClaimedAt(t *testing.T) {
	at := time.Date(2026, 12, 23, 4, 0, 0, 5, time.UTC)
	for id, want := range map[string]time.Time{
		"t1-" + strconv.FormatInt(at.UnixNano(), 10): at, "t1-by-hand": {}, "t1": {}, "t1-5x": {}, "t1-0": {},
		"t1--5": time.Unix(0, 5), // task t1-
		"12345": {},
	} {
		if got := claimedAt(id); !got.Equal(want) {
			t.Errorf("claimedAt(%q) = %v, want %v", id, got, want)
		}
	}
}
