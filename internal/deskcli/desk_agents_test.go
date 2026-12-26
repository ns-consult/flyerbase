package deskcli

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// Each agent goes by its name, with what it does now, or what it did last
// and when it was last there.
func TestAgentLines(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	ago := func(minutes int) time.Time { return now.Add(-time.Duration(minutes) * time.Minute) }
	antigravity := desk.AgentStatus{ID: "a1", Holder: "alice", Agent: "client:antigravity:alice", Model: "gemini-3-pro", Seat: desk.SeatOwn}
	does := func(doing, task string, since, until time.Time) desk.AgentStatus {
		a := antigravity
		a.Doing, a.Task, a.Since, a.Until, a.Seen = doing, task, since, until, now
		return a
	}
	did := func(did, task string, at, seen time.Time) desk.AgentStatus {
		a := antigravity
		a.Last, a.Seen = desk.LastVisit{Did: did, Task: task, At: at}, seen
		return a
	}
	for _, c := range []struct {
		a    desk.AgentStatus
		want string
	}{
		{does(desk.DoingTask, "t1", ago(72), time.Time{}), "works on t1, for 1h12m"},
		{does(desk.DoingAttack, "t1", ago(12), time.Time{}), "attacks the tests of t1, for 12m"},
		{does(desk.DoingRead, "t1", ago(12), time.Time{}), "reads the change for t1, for 12m"},
		{does(desk.DoingJudge, "t1", ago(12), time.Time{}), "judges the objection to the change for t1, for 12m"},
		{does(desk.DoingSplit, "t1", ago(12), time.Time{}), "judges the parts that an agent would make t1 in, for 12m"},
		{does(desk.DoingWrite, "t1", ago(12), time.Time{}), "writes the tests of t1, for 12m"},
		{does(desk.DoingWaitTask, "", ago(5), time.Time{}), "waits for a task, for 5m"},
		{does(desk.DoingWaitItem, "", ago(5), time.Time{}), "waits for a task that needs tests, for 5m"},
		{does(desk.DoingWaitTests, "", ago(0), now.Add(time.Hour)), "waits for tests to attack, for under a minute, until " + localTime(now.Add(time.Hour))},
		{does(desk.DoingWaitWork, "", ago(5), time.Time{}), "waits for work, for 5m"},
		{does("sleeping\x1b[2J", "t1", ago(5), time.Time{}), "sleeping\uFFFD[2J t1, for 5m"},
		{did(desk.DidTakeTask, "t1", ago(20), ago(20)), "took t1 20m ago"},
		{did(desk.DidHandIn, "t1", ago(20), ago(19)), "handed t1 in 20m ago, last here 19m ago"},
		{did(desk.DidGiveBack, "t1", ago(20), ago(20)), "gave t1 back 20m ago"},
		{did(desk.DidLapse, "t1", ago(20), ago(25)), "lost its lease on t1 20m ago"},
		{did(desk.DidTakeItem, "t1", ago(20), ago(20)), "took t1 to write its tests 20m ago"},
		{did(desk.DidPublish, "t1", ago(20), ago(20)), "published tests for t1 20m ago"},
		{did(desk.DidTakeTests, "t1", ago(90), ago(90)), "took the tests of t1 to attack them 1h30m ago"},
		{did(desk.DidAttack, "t1", ago(20), ago(0)), "attacked the tests of t1 20m ago, last here under a minute ago"},
		{did(desk.DidTakeChange, "t1", ago(90), ago(90)), "took the change for t1 to read it 1h30m ago"},
		{did(desk.DidRead, "t1", ago(20), ago(20)), "read the change for t1 20m ago"},
		{did(desk.DidTakeProof, "t1", ago(90), ago(90)), "took the objection to the change for t1 to judge it 1h30m ago"},
		{did(desk.DidJudge, "t1", ago(20), ago(20)), "judged the objection to the change for t1 20m ago"},
		{did(desk.DidTakeSplit, "t1", ago(90), ago(90)), "took the parts of t1 to judge them 1h30m ago"},
		{did(desk.DidSplit, "t1", ago(20), ago(20)), "judged the parts of t1 20m ago"},
		{did(desk.DidFindNoTask, "", ago(20), ago(20)), "found no task to take 20m ago"},
		{did(desk.DidFindNoItem, "", ago(20), ago(20)), "found no task that needs tests 20m ago"},
		{did(desk.DidFindNoTests, "", ago(20), ago(20)), "found no tests to attack 20m ago"},
		{did(desk.DidFindNoWork, "", ago(20), ago(20)), "found nothing to do 20m ago"},
		{did(desk.DidLook, "", ago(20), ago(20)), "looked at the board 20m ago"},
		{did("slept", "", ago(20), ago(20)), "slept 20m ago"},
	} {
		if got := agentLines([]desk.AgentStatus{c.a}, now); !slices.Equal(got, []string{"  antigravity (own, gemini-3-pro)  " + c.want}) {
			t.Errorf("%+v:\n%q, want\n%q", c.a, got, c.want)
		}
	}
}

// An agent that a person runs goes by its client, and by whose it is only
// where that tells two apart.
func TestAgentNames(t *testing.T) {
	names := agentNames(map[string]desk.FeedAgent{
		"a1": {Holder: "alice", Agent: "client:claude-code:alice", Seat: desk.SeatOwn},
		"a2": {Holder: "bob", Agent: "client:claude-code:bob", Seat: desk.SeatOwn},
		"a3": {Holder: "bob", Agent: "client:antigravity:bob", Seat: desk.SeatOwn},
		"a4": {Holder: "agent:lead", Agent: "lead", Seat: desk.SeatHouse},
		"a5": {Holder: "agent:codex", Agent: "codex", Seat: desk.SeatHouse},
		"a6": {Holder: "carol", Agent: "client:codex:carol", Seat: desk.SeatOwn},
		"a7": {Holder: "carol", Agent: "own\x1b[2J", Seat: desk.SeatOwn},
	})
	for id, want := range map[string]string{"a1": "claude-code of alice", "a2": "claude-code of bob", "a3": "antigravity", "a4": "lead",
		"a5": "codex", "a6": "codex of carol", "a7": "own\uFFFD[2J"} {
		if names[id] != want {
			t.Errorf("%s goes by %q, want %q", id, names[id], want)
		}
	}
}

// tasks -follow says what the agents start on and stop, each once, and not
// what the table said already.
func TestPrintAgents(t *testing.T) {
	table := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	at := func(minute int) time.Time { return table.Add(time.Duration(minute) * time.Minute) }
	clock := func(at time.Time) string { return at.Local().Format(time.TimeOnly) }
	var out strings.Builder
	d := &deskCLI{stdout: &out, now: func() time.Time { return at(59) }}
	is := map[string]desk.FeedAgent{}
	shown := desk.FeedAgents([]desk.AgentStatus{
		{ID: "a1", Holder: "alice", Agent: "client:antigravity:alice", Seat: desk.SeatOwn, Doing: desk.DoingAttack, Task: "t1", Since: at(-9)},
		{ID: "a2", Holder: "alice", Agent: "client:codex:alice", Seat: desk.SeatOwn}})
	does := func(id, doing, task string, since, until time.Time) {
		is[id] = desk.FeedAgent{Holder: "alice", Agent: map[string]string{"a1": "client:antigravity:alice", "a2": "client:codex:alice"}[id],
			Seat: desk.SeatOwn, Doing: doing, Task: task, Since: since, Until: until}
	}
	says := func(since time.Time, want ...string) {
		t.Helper()
		out.Reset()
		if err := d.printAgents(shown, desk.Feed{Agents: is}, since); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != strings.Join(want, "") {
			t.Errorf("printed %q, want %q", got, want)
		}
	}
	// The feed's first word trails the table: a1 waits by it, as before the
	// table, and a2 has started since.
	does("a1", desk.DoingWaitTests, "", at(-20), time.Time{})
	does("a2", desk.DoingWaitTask, "", at(1), at(61))
	says(table, clock(at(1))+"  codex (own) waits for a task until "+localTime(at(61))+"\n")
	does("a1", desk.DoingAttack, "t1", at(-9), time.Time{}) // as the table has it
	does("a2", desk.DoingWaitTask, "", at(1), at(90))       // it only waits longer
	says(time.Time{})
	does("a1", desk.DoingAttack, "t2", at(5), time.Time{})
	does("a2", desk.DoingTask, "t1", at(4), time.Time{}) // the task's move says so
	says(time.Time{}, clock(at(5))+"  antigravity (own) attacks the tests of t2\n")
	does("a1", "", "", time.Time{}, time.Time{})
	does("a2", "", "", time.Time{}, time.Time{}) // so does this
	says(time.Time{}, clock(at(59))+"  antigravity (own) no longer attacks the tests of t2\n")
	does("a1", desk.DoingWaitTests, "", at(8), time.Time{})
	does("a2", desk.DoingWaitTask, "", at(7), time.Time{})
	says(time.Time{}, clock(at(7))+"  codex (own) waits for a task\n", clock(at(8))+"  antigravity (own) waits for tests to attack\n")
	delete(is, "a2")
	says(time.Time{})
}

// An agent that waits asks again in time to count as waiting all along.
func TestWaitingIsSeen(t *testing.T) {
	if most := askAgain + callTime; most > desk.QuietWait {
		t.Errorf("asks again after up to %s, and counts as waiting for %s", most, desk.QuietWait)
	}
}
