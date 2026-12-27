package desk

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// bobsAgent is bob's Claude Code, as the desk's endpoint verifies it.
var bobsAgent = Caller{Person: "bob", Agent: bobsClaude.Sub, Model: bobsClaude.AgentRev}

// agentIs waits until the status feed of a problem says of c's agent what ok
// asks for, and returns that.
func (w *world) agentIs(problem string, c Caller, ok func(AgentStatus) bool) AgentStatus {
	w.t.Helper()
	var got AgentStatus
	w.feed(&olivia, Caller{Person: "olivia"}, problem, func(st Status) bool {
		for _, a := range st.Agents {
			if a.Holder == c.holder() && a.Agent == c.Agent {
				got = a
				return ok(a)
			}
		}
		return false
	})
	return got
}

// did waits until what c's agent last did is what, for task.
func (w *world) did(c Caller, what, task string) AgentStatus {
	w.t.Helper()
	return w.agentIs("p1", c, func(a AgentStatus) bool { return a.Last.Did == what && a.Last.Task == task && a.Seen.Equal(w.now()) })
}

// The status feed says where an agent is from what it asks the desk for, and
// from nothing it says itself: attacking a task's tests, waiting for more, at
// work on a task, or when it was last there and what it did then.
func TestAgents(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &bobsClaude)
	ask := func(name string, in, out any) {
		t.Helper()
		must(t, cs, name, in, out)
	}
	is := func(a AgentStatus, want AgentStatus) {
		t.Helper()
		want.ID, want.Holder, want.Agent, want.Model, want.Seat = presenceID("p1", "bob", bobsClaude.Sub), "bob", bobsClaude.Sub, bobsClaude.AgentRev, SeatOwn
		if !reflect.DeepEqual(a, want) {
			t.Fatalf("bob's agent is\n%s\nwant\n%s", mustJSON(t, a), mustJSON(t, want))
		}
	}
	start := w.now()
	if st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil); len(st.Agents) != 0 {
		t.Fatalf("agents nobody has seen: %+v", st.Agents)
	}

	ask(ToolStatus, ProblemIn{Problem: "p1"}, nil)
	is(w.did(bobsAgent, DidLook, ""), AgentStatus{Last: LastVisit{Did: DidLook, At: start}, Seen: start})

	// It attacks t2's tests. That takes it a while, and it looks at the board
	// meanwhile.
	w.advance(time.Minute)
	took := w.now()
	var r ReviewOut
	ask(ToolReviewNext, ReviewIn{Problem: "p1"}, &r)
	is(w.did(bobsAgent, DidTakeTests, "t2"), AgentStatus{Doing: DoingAttack, Task: "t2", Since: took,
		Last: LastVisit{Did: DidTakeTests, Task: "t2", At: took}, Seen: took})
	w.advance(20 * time.Minute)
	ask(ToolLocks, ProblemIn{Problem: "p1"}, nil)
	is(w.did(bobsAgent, DidTakeTests, "t2"), AgentStatus{Doing: DoingAttack, Task: "t2", Since: took,
		Last: LastVisit{Did: DidTakeTests, Task: "t2", At: took}, Seen: w.now()})
	atk := sampleAttack()
	ask(ToolAttack, AttackIn{Problem: "p1", Spec: r.Review.Spec, Fakes: atk.Fakes, Flags: atk.Flags, Risk: atk.Risk}, nil)
	is(w.did(bobsAgent, DidAttack, "t2"), AgentStatus{Last: LastVisit{Did: DidAttack, Task: "t2", At: w.now()}, Seen: w.now()})

	// It waits for more, as long as it says that it will.
	w.advance(time.Minute)
	waits, until := w.now(), w.now().Add(15*time.Minute)
	for range 3 {
		refused(t, cs, ToolReviewNext, ReviewIn{Problem: "p1", Until: until}, "no spec waits")
		is(w.did(bobsAgent, DidFindNoTests, ""), AgentStatus{Doing: DoingWaitTests, Since: waits, Until: until,
			Last: LastVisit{Did: DidFindNoTests, At: waits}, Seen: w.now()})
		w.advance(5 * time.Minute)
	}
	st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil)
	is(st.Agents[0], AgentStatus{Last: LastVisit{Did: DidFindNoTests, At: waits}, Seen: w.now().Add(-5 * time.Minute)})

	// It takes a task, keeps it, and loses it.
	takes := w.now()
	var n NextOut
	ask(ToolNext, NextIn{Problem: "p1"}, &n)
	is(w.did(bobsAgent, DidTakeTask, "t1"), AgentStatus{Doing: DoingTask, Task: "t1", Since: takes,
		Last: LastVisit{Did: DidTakeTask, Task: "t1", At: takes}, Seen: takes})
	w.advance(4 * time.Minute)
	beat := w.now()
	ask(ToolHeartbeat, HeartbeatIn{Task: "t1", Note: "writing Double"}, nil)
	is(w.agentIs("p1", bobsAgent, func(a AgentStatus) bool { return a.Seen.Equal(beat) }), AgentStatus{Doing: DoingTask, Task: "t1", Since: takes,
		Last: LastVisit{Did: DidTakeTask, Task: "t1", At: takes}, Seen: beat})
	w.advance(DefaultLease)
	if n, err := w.desk.SweepAll(context.Background()); n != 1 || err != nil {
		t.Fatalf("%d lapsed leases, %v", n, err)
	}
	is(w.agentIs("p1", bobsAgent, func(a AgentStatus) bool { return a.Last.Did == DidLapse }), AgentStatus{
		Last: LastVisit{Did: DidLapse, Task: "t1", At: beat.Add(DefaultLease)}, Seen: beat})

	// It takes the next, gives that back, and hands another in.
	ask(ToolNext, NextIn{Problem: "p1"}, &n)
	task := n.Lease.Task
	w.did(bobsAgent, DidTakeTask, task)
	ask(ToolRelease, ReleaseIn{Task: task, Why: WhyOutOfTime}, nil)
	is(w.did(bobsAgent, DidGiveBack, task), AgentStatus{Last: LastVisit{Did: DidGiveBack, Task: task, At: w.now()}, Seen: w.now()})
	w.advance(time.Minute)
	ask(ToolNext, NextIn{Problem: "p1"}, &n)
	task = n.Lease.Task
	ask(ToolHandin, HandinIn{Task: task, PullRequest: pubRepo + "/pull/1"}, nil)
	is(w.did(bobsAgent, DidHandIn, task), AgentStatus{Last: LastVisit{Did: DidHandIn, Task: task, At: w.now()}, Seen: w.now()})

	// After a week without a word, nobody waits for it any more.
	w.advance(AgentGone - time.Second)
	if st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil); len(st.Agents) != 1 {
		t.Fatalf("within a week: %+v", st.Agents)
	}
	w.advance(time.Second)
	if st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil); len(st.Agents) != 0 {
		t.Fatalf("after a week: %+v", st.Agents)
	}
	for _, d := range w.waitFor(w.desk.Data, "presence", "problem", "p1", 1) {
		checkSchema(t, "presence", d.Data)
	}
}

// While an agent attacks a spec's tests, the spec needs nobody. When the agent
// hasn't been back for too long, it needs somebody again.
func TestAttackedSpecNeedsNobody(t *testing.T) {
	w := newWorld(t)
	w.clock = w.logged("specs/s-t2").Add(AttackWithin)
	t2 := func(want string) {
		t.Helper()
		w.feed(&olivia, Caller{Person: "olivia"}, "p1", func(st Status) bool { return reasons(taskIn(t, st, "t2")) == want })
	}
	t2(NeedsAttack)
	must(t, connect(t, w.mcpURL(), &bobsClaude), ToolReviewNext, ReviewIn{Problem: "p1"}, nil)
	t2("")
	w.advance(QuietAttack)
	t2("")
	w.advance(time.Second)
	t2(NeedsAttack)
}

// Tests that wait for an attack need nobody either while an agent that may attack them is at
// work on the problem: the desk gives it those next, or once it is through with the ones that
// waited longer.
func TestAttackComesByItself(t *testing.T) {
	w := autoWorld(t)
	ctx := context.Background()
	w.draft("a1", "one")
	w.draft("a2", "two")
	claude, soon := oliviasClaude.caller(), func() time.Time { return w.now().Add(time.Hour) }
	mystery := Caller{Agent: "client:mystery:bob", Person: "bob", Model: "model-7"}
	needs := func(when, task, want string) {
		t.Helper()
		ts, _ := w.auto(task)
		if reasons(ts) != want {
			t.Fatalf("%s, %s needs %q, want %q", when, task, reasons(ts), want)
		}
	}
	w.clock = w.logged("specs/two").Add(AttackWithin)
	needs("with nobody there", "a2", NeedsAttack)

	w.desk.Visited(ctx, codex.caller(), "auto", Visit{Did: DidTakeTests, Task: "a1", Spec: "one"})
	needs("while codex attacks it", "a1", "")
	needs("while codex attacks others", "a2", "")
	w.advance(QuietAttack + time.Second)
	needs("once codex is gone", "a2", NeedsAttack)
	for _, v := range []Visit{{Did: DidTakeChange, Task: "a1", Handin: "h"}, {Did: DidTakeProof, Task: "a1", Spec: "one"}, {Did: DidTakeSplit, Task: "a1"},
		{Did: DidFindNoTests, Until: soon()}, {Did: DidFindNoWork, Until: soon()}} {
		w.desk.Visited(ctx, codex.caller(), "auto", v)
		needs("when codex "+v.Did, "a2", "")
	}
	// These look for something else, or for nothing.
	for _, v := range []Visit{{Did: DidFindNoTask, Until: soon()}, {Did: DidFindNoItem, Until: soon()}, {Did: DidAttack, Task: "a1", Spec: "one"}} {
		w.desk.Visited(ctx, codex.caller(), "auto", v)
		needs("when codex "+v.Did, "a2", NeedsAttack)
	}

	// Nor does one help whose attack the desk wouldn't take, or the rules wouldn't count.
	w.desk.Visited(ctx, claude, "auto", Visit{Did: DidFindNoWork, Until: soon()})
	needs("while one of the writer's family waits", "a2", NeedsAttack)
	w.desk.Visited(ctx, mystery, "auto", Visit{Did: DidFindNoWork, Until: soon()})
	needs("while one waits whose family nobody knows", "a2", NeedsAttack)
}

func TestPresenceDoing(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, c := range []struct {
		name string
		p    presence
		want string
	}{
		{"it took tests", presence{Visit: Visit{Did: DidTakeTests}, since: ago(time.Hour), at: ago(time.Hour)}, DoingAttack},
		{"too long ago", presence{Visit: Visit{Did: DidTakeTests}, since: ago(2 * time.Hour), at: ago(time.Hour + 1)}, ""},
		{"it attacked them", presence{Visit: Visit{Did: DidAttack}, at: now}, ""},
		{"it asked once", presence{Visit: Visit{Did: DidFindNoTests}, since: now, at: now}, ""},
		{"it asked once, and says that it goes on", presence{Visit: Visit{Did: DidFindNoTests, Until: now.Add(1)}, since: now, at: now}, DoingWaitTests},
		{"until now", presence{Visit: Visit{Did: DidFindNoTests, Until: now}, since: ago(time.Minute), at: now}, ""},
		{"it asked again", presence{Visit: Visit{Did: DidFindNoTests}, since: ago(QuietWait + 1), at: ago(QuietWait)}, DoingWaitTests},
		{"it asked again, and no more", presence{Visit: Visit{Did: DidFindNoTests}, since: ago(time.Hour), at: ago(QuietWait + 1)}, ""},
		{"it says that it goes on, and doesn't", presence{Visit: Visit{Did: DidFindNoTask, Until: now.Add(time.Hour)}, since: ago(time.Hour), at: ago(QuietWait + 1)}, ""},
		{"it waits for a task", presence{Visit: Visit{Did: DidFindNoTask, Until: now.Add(time.Hour)}, since: now, at: now}, DoingWaitTask},
		{"it took a task", presence{Visit: Visit{Did: DidTakeTask}, since: now, at: now}, ""}, // its lease says so
		{"it looked", presence{Visit: Visit{Did: DidLook}, since: now, at: now}, ""},
	} {
		c.p.seen = now // a look at the board doesn't make it wait
		if got := c.p.doing(now); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Only the problem's own agents are noted: not a person, and not somebody
// else's agent that reads a public problem's board. One whose person has left
// the problem isn't shown any more.
func TestAgentsAreTheProblems(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	eves := caller.Claims{Sub: "client:cli:eve", Kind: "agent", AgentRev: "gpt-5.1", ActOnBehalf: "eve", Scope: "desk", Hops: 1}
	for _, c := range []*caller.Claims{nil, &eves, &asOlivia, &asBob} {
		must(t, connect(t, url, c), ToolStatus, ProblemIn{Problem: "pub"}, nil)
	}
	must(t, connect(t, url, &asBob), ToolNext, NextIn{Problem: "p1"}, nil)
	refused(t, connect(t, url, &eves), ToolReviewNext, ReviewIn{Problem: "pub", Until: w.now().Add(time.Hour)}, "doesn't work on problem pub")
	w.waitFor(w.desk.Data, "presence", "problem", "pub", 0)
	w.waitFor(w.desk.Data, "presence", "problem", "p1", 0)

	// A house agent is, as itself.
	must(t, connect(t, url, &house), ToolStatus, ProblemIn{Problem: "pub"}, nil)
	a := w.agentIs("pub", houseCaller, func(AgentStatus) bool { return true })
	if a.Holder != "agent:house" || a.Seat != SeatHouse || a.Last.Did != DidLook {
		t.Fatalf("the house agent: %+v", a)
	}

	must(t, connect(t, url, &bobsClaude), ToolStatus, ProblemIn{Problem: "p1"}, nil)
	w.did(bobsAgent, DidLook, "")
	w.write(olivia, update("problems/p1", map[string]any{"members": []any{"alice"}}))
	if st := w.feed(&olivia, Caller{Person: "olivia"}, "p1", nil); len(st.Agents) != 0 {
		t.Fatalf("bob is no member any more: %+v", st.Agents)
	}
}

// A lease says who works on its task also when the desk noted nothing of its
// agent, and the agent that was there last comes first.
func TestAgentsByTheirLeases(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	ps := []presence{
		{id: "p1-b", holder: "bob", agent: "b", Visit: Visit{Did: DidAttack, Task: "t9"}, since: ago(30), at: ago(30), seen: ago(30)},
		{id: presenceID("p1", "alice", "a"), holder: "alice", agent: "a", model: "old", Visit: Visit{Did: DidTakeTests, Task: "t9", Spec: "s"},
			since: ago(5), at: ago(5), seen: ago(5)},
	}
	tasks := []TaskStatus{
		{Task: "t1", Holder: &Holder{Holder: "alice", Agent: "a", Model: "new", Seat: SeatOwn, Since: ago(50)}, beat: ago(1)},
		{Task: "t2", Holder: &Holder{Holder: "agent:h", Agent: "h", Seat: SeatHouse, Since: ago(3)}, beat: ago(2)},
		{Task: "t3", Holder: &Holder{Holder: "olivia", Seat: SeatPerson, Since: ago(1)}, beat: ago(0)},
		{Task: "t4"},
		{Task: "t5", Writing: &Holder{Holder: "carol", Agent: "c", Model: "new", Seat: SeatOwn, Since: ago(9)}, beat: ago(4)},
	}
	want := []AgentStatus{
		{ID: ps[1].id, Holder: "alice", Agent: "a", Model: "new", Seat: SeatOwn, Doing: DoingTask, Task: "t1", Since: ago(50),
			Last: LastVisit{Did: DidTakeTests, Task: "t9", At: ago(5)}, Seen: ago(1)},
		{ID: presenceID("p1", "agent:h", "h"), Holder: "agent:h", Agent: "h", Seat: SeatHouse, Doing: DoingTask, Task: "t2", Since: ago(3),
			Last: LastVisit{Did: DidTakeTask, Task: "t2", At: ago(3)}, Seen: ago(2)},
		{ID: presenceID("p1", "carol", "c"), Holder: "carol", Agent: "c", Model: "new", Seat: SeatOwn, Doing: DoingWrite, Task: "t5", Since: ago(9),
			Last: LastVisit{Did: DidTakeItem, Task: "t5", At: ago(9)}, Seen: ago(4)},
		{ID: "p1-b", Holder: "bob", Agent: "b", Seat: SeatOwn, Last: LastVisit{Did: DidAttack, Task: "t9", At: ago(30)}, Seen: ago(30)},
	}
	if got := agents("p1", ps, tasks, now); !reflect.DeepEqual(got, want) {
		t.Fatalf("agents\n%s\nwant\n%s", mustJSON(t, got), mustJSON(t, want))
	}
}

// A lapsed lease is what its agent did last, unless it has done something
// since, or another agent took the task.
func TestLapseIsNoted(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	cs := connect(t, w.mcpURL(), &bobsClaude)
	must(t, cs, ToolNext, NextIn{Problem: "p1"}, nil)
	w.did(bobsAgent, DidTakeTask, "t1")
	w.advance(time.Minute)
	must(t, cs, ToolReviewNext, ReviewIn{Problem: "p1"}, nil)
	w.did(bobsAgent, DidTakeTests, "t2")
	w.advance(DefaultLease)
	if n, err := w.desk.SweepAll(ctx); n != 1 || err != nil {
		t.Fatalf("%d lapsed leases, %v", n, err)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
	if a := w.agentIs("p1", bobsAgent, func(AgentStatus) bool { return true }); a.Doing != DoingAttack || a.Task != "t2" {
		t.Fatalf("it attacks t2's tests: %+v", a)
	}

	// A person's lease is nobody's agent's, and neither is one that lapsed
	// before the desk noted anything.
	w.advance(time.Minute)
	w.next(alice)
	w.next(houseCaller)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 2)
	w.advance(DefaultLease)
	if n, err := w.desk.SweepAll(ctx); n != 2 || err != nil {
		t.Fatalf("%d lapsed leases, %v", n, err)
	}
	w.waitFor(w.desk.Data, "presence", "problem", "p1", 1)
}

// An agent that is back within a minute, for nothing new, costs no write. A
// desk that can't note where an agent is answers it all the same.
func TestVisitsAreCheap(t *testing.T) {
	w := newWorld(t)
	var down bool
	seen := &tap{refuse: func(r *http.Request, body []byte) bool {
		return down && (strings.Contains(r.URL.Path, "presence") || bytes.Contains(body, []byte(`"path":"presence/`)))
	}}
	w.desk = w.through(seen)
	writes := func() int {
		seen.mu.Lock()
		defer seen.mu.Unlock()
		n := 0
		for _, s := range seen.sent {
			if s == "POST /v1/batch" {
				n++
			}
		}
		seen.sent = nil
		return n
	}
	var moved int
	w.desk.Moved = func(string) { moved++ }
	cs := connect(t, w.mcpURL(), &bobsClaude)
	look := func(n, told int) {
		t.Helper()
		must(t, cs, ToolStatus, ProblemIn{Problem: "p1"}, nil)
		if got := writes(); got != n || moved != told {
			t.Fatalf("%d writes and %d moves, want %d and %d", got, moved, n, told)
		}
		w.waitFor(w.desk.Data, "presence", "problem", "p1", 1)
		writes()
	}
	look(1, 1) // the live feed has a new agent
	look(0, 1)
	w.advance(seenEvery - time.Second)
	look(0, 1)
	w.advance(time.Second)
	look(1, 1)

	down = true
	w.advance(time.Hour)
	must(t, cs, ToolStatus, ProblemIn{Problem: "pub"}, nil)
	var n NextOut
	must(t, cs, ToolNext, NextIn{Problem: "p1"}, &n)
	must(t, cs, ToolRelease, ReleaseIn{Task: n.Lease.Task, Why: WhyOther}, nil)
	must(t, cs, ToolNext, NextIn{Problem: "p1"}, &n)
	down = false
	w.advance(time.Hour)
	down = true
	if n, err := w.desk.SweepAll(context.Background()); n != 1 || err != nil {
		t.Fatalf("%d lapsed leases, %v", n, err)
	}
}

// The live feed has each agent too, and is written when one starts or stops
// something, not each time that it is seen. One that just stops coming goes
// quiet there with the desk's sweep.
func TestLiveAgents(t *testing.T) {
	w := newWorld(t)
	id := presenceID("p1", "bob", bobsClaude.Sub)
	cs := connect(t, w.mcpURL(), &bobsClaude)
	f, version := w.track()
	if f.Agents != nil {
		t.Fatalf("agents nobody has seen: %+v", f.Agents)
	}
	moved := func(step string, now FeedAgent) {
		t.Helper()
		got, v := w.track()
		if v == version {
			t.Fatalf("%s: the live feed wasn't written", step)
		}
		version = v
		now.Holder, now.Agent, now.Seat = "bob", bobsClaude.Sub, SeatOwn
		if want := map[string]FeedAgent{id: now}; !reflect.DeepEqual(got.Agents, want) {
			t.Fatalf("%s: the live feed has\n%s\nwant\n%s", step, mustJSON(t, got.Agents), mustJSON(t, want))
		}
	}
	stays := func(step string) {
		t.Helper()
		if got, v := w.track(); v != version {
			t.Fatalf("%s wrote the live feed: %s", step, mustJSON(t, got))
		}
	}
	must(t, cs, ToolStatus, ProblemIn{Problem: "p1"}, nil)
	moved("it reads the board", FeedAgent{})
	must(t, cs, ToolReviewNext, ReviewIn{Problem: "p1"}, nil)
	moved("it takes t2's tests", FeedAgent{Doing: DoingAttack, Task: "t2", Since: w.now()})
	w.advance(10 * time.Minute)
	must(t, cs, ToolStatus, ProblemIn{Problem: "p1"}, nil)
	stays("a look at the board")
	refused(t, cs, ToolReviewNext, ReviewIn{Problem: "p1", Skip: []string{"s-t2"}, Until: w.now().Add(time.Hour)}, "no spec waits")
	waits := FeedAgent{Doing: DoingWaitTests, Since: w.now(), Until: w.now().Add(time.Hour)}
	moved("it waits for more", waits)
	w.advance(5 * time.Minute)
	refused(t, cs, ToolReviewNext, ReviewIn{Problem: "p1", Skip: []string{"s-t2"}, Until: waits.Until}, "no spec waits")
	stays("it still waits")
	w.advance(QuietWait)
	stays("it was there minutes ago")
	w.advance(time.Second)
	moved("it has stopped asking", FeedAgent{})
	var n NextOut
	must(t, cs, ToolNext, NextIn{Problem: "p1"}, &n)
	moved("it takes a task", FeedAgent{Doing: DoingTask, Task: "t1", Since: w.now()})
	w.advance(time.Minute)
	must(t, cs, ToolHeartbeat, HeartbeatIn{Task: "t1", Note: "at it"}, nil)
	stays("a heartbeat")
	must(t, cs, ToolRelease, ReleaseIn{Task: "t1", Why: WhyOutOfTime}, nil)
	moved("it gives the task back", FeedAgent{})
	w.advance(AgentGone)
	got, _ := w.track()
	if got.Agents != nil {
		t.Fatalf("a week later the live feed still has %+v", got.Agents)
	}
}

// An agent that says until when it waits says it as a time.
func TestUntilIsATime(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &bobsClaude)
	for _, tool := range []string{ToolNext, ToolReviewNext} {
		refused(t, cs, tool, map[string]any{"problem": "p1", "until": "in an hour"}, "until of type time.Time")
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
}

// Something goes to an agent unless another one has it by then, whatever the board says
// from which it was chosen, and for as long as that one counts as being on it.
func TestGives(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	gemini, bobs := oliviasGemini.caller(), codex.caller()
	tests := Visit{Did: DidTakeTests, Task: "a1", Spec: "one"}
	is := func(when string, c Caller, v Visit, since time.Time, want bool) {
		t.Helper()
		if got := w.desk.gives(ctx, c, "auto", v, since); got != want {
			t.Fatalf("%s: %v, want %v", when, got, want)
		}
	}
	start := w.now()
	is("nobody has it", bobs, tests, time.Time{}, true)
	w.agentIs("auto", bobs, func(a AgentStatus) bool { return a.Doing == DoingAttack && a.Task == "a1" })
	is("bob's agent has it", gemini, tests, time.Time{}, false)
	if docs := w.docs("presence", "auto"); len(docs) != 1 {
		t.Fatalf("who got nothing is noted as well: %s", mustJSON(t, docs))
	}
	is("bob's agent asks again", bobs, tests, time.Time{}, true)
	is("another version", gemini, Visit{Did: DidTakeTests, Task: "a1", Spec: "two"}, time.Time{}, true)
	is("to read the change", gemini, Visit{Did: DidTakeChange, Task: "a1", Handin: "h"}, time.Time{}, true)
	is("named anew since", gemini, tests, start, true)
	is("both have it now", bobs, tests, time.Time{}, false)
	w.advance(attackTurn)
	is("after its turn", bobs, tests, time.Time{}, true)

	w.write(olivia, update("problems/auto", map[string]any{"members": []any{"alice"}}))
	is("bob has left the problem", gemini, tests, time.Time{}, true)
}

// Agents that ask at the same moment get a thing one after the other, so the second one
// finds that the first has it.
func TestGivesOneAtATime(t *testing.T) {
	w := itemWorld(t)
	w.desk = w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		if bytes.Contains(body, []byte(`"path":"presence/`)) {
			time.Sleep(50 * time.Millisecond) // in which the others look at who has what
		}
		return false
	}})
	var got atomic.Int32
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			c := own{fmt.Sprintf("codex-%d", i), "bob", "gpt-5.1"}.caller()
			if w.desk.gives(context.Background(), c, "auto", Visit{Did: DidTakeTests, Task: "a1", Spec: "one"}, time.Time{}) {
				got.Add(1)
			}
		})
	}
	wg.Wait()
	if n := got.Load(); n != 1 || len(w.docs("presence", "auto")) != 1 {
		t.Fatalf("%d agents got it, and noted are %s", n, mustJSON(t, w.docs("presence", "auto")))
	}
}

// An agent gets what was found for it also when the desk can't read who has what, as it
// does when the desk can't write that down.
func TestGivesWithTheDataAPIDown(t *testing.T) {
	w := itemWorld(t)
	ctx := context.Background()
	tests := Visit{Did: DidTakeTests, Task: "a1", Spec: "one"}
	if !w.desk.gives(ctx, codex.caller(), "auto", tests, time.Time{}) {
		t.Fatal("nobody has it")
	}
	for _, down := range []string{"problems", "presence"} {
		d := w.through(&tap{refuse: func(r *http.Request, body []byte) bool {
			return strings.HasSuffix(r.URL.Path, "/problems/auto") && down == "problems" || bytes.Contains(body, []byte(`"collection":"`+down+`"`))
		}})
		if !d.gives(ctx, oliviasGemini.caller(), "auto", tests, time.Time{}) {
			t.Fatalf("it gets nothing without %s", down)
		}
	}
}
