package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// statusTool gives a stand-in desk server desk_status.
func (w *deskWorld) statusTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolStatus}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ProblemIn) (*mcp.CallToolResult, desk.Status, error) {
		w.record(req, desk.ToolStatus, in)
		at := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
		st := desk.Status{Problem: in.Problem, Title: "Flyerbase \x1b[2Jroadmap", Visibility: "public", MaxAttempts: 5,
			Counts: map[string]int{}, Tasks: []desk.TaskStatus{}, At: at}
		switch in.Problem {
		case "pilot":
			if w.last != nil {
				st.Agents = []desk.AgentStatus{{ID: "pilot-1", Holder: "alice", Agent: "client:claude-code:alice", Last: desk.LastVisit{Did: desk.DidLapse, Task: "t1"}},
					{ID: "pilot-2", Holder: "bob", Agent: "client:claude-code:bob", Last: w.last()}}
				return nil, st, nil
			}
		case "budgeted":
			st.Budget, st.Untold, st.Counts[desk.StateOpen], st.NeedYou = 50000, 1, 1, 1
			st.Tasks = []desk.TaskStatus{{Task: "b1", Title: "First", Status: "open", State: desk.StateOpen,
				Attention: []desk.Attention{{Reason: desk.NeedsLock, Detail: "Its spec is ready to lock."}}}}
			return nil, st, nil
		case "weekly", "weekly-full", "weekly-busy", "quarterly", "owners":
			st.Budget, st.BudgetPer, st.BudgetSpent, st.Tokens, st.Untold = 50000, "week", 49999, 1234567, 2
			st.Counts[desk.StateOpen], st.Tasks = 1, []desk.TaskStatus{{Task: "b1", Title: "First", Status: "open", State: desk.StateOpen}}
			switch in.Problem {
			case "weekly-full":
				st.BudgetSpent, st.BudgetFreeAt = 50000, at.Add(26*time.Hour)
			case "weekly-busy":
				st.BudgetSpent = 50001
			case "quarterly":
				st.BudgetPer, st.Untold = "quarter\x1b", 0
			case "owners":
				st.BudgetPer, st.BudgetCounts, st.Untold = "", "owner", 0
			}
			return nil, st, nil
		case "followed":
			st.Live = "v1/listen?doc=feeds%2Ffollowed"
			w.mu.Lock()
			st.Notes = w.notes
			w.mu.Unlock()
			st.Counts[desk.StateOpen], st.Counts[desk.StateLeased], st.Counts[desk.StateNoLock] = 1, 1, 2
			st.Checking = &desk.Checking{Task: "f2", For: desk.ForHandin, Since: at.Add(-5 * time.Minute), At: at.Add(-5 * time.Minute)}
			st.Tasks = []desk.TaskStatus{{Task: "f1", Title: "One", State: desk.StateOpen},
				{Task: "f2", Title: "Two", State: desk.StateLeased, Holder: &desk.Holder{Holder: "alice", Seat: desk.SeatOwn, Since: at}},
				{Task: "f3", Title: "Three", State: desk.StateNoLock, Attention: []desk.Attention{{Reason: desk.NeedsLock, Detail: "Its spec is ready to lock."}}},
				{Task: "f0", Title: "Zero", State: desk.StateNoLock, Attention: []desk.Attention{{Reason: desk.NeedsSpec, Turn: desk.TurnWriter, Detail: "It has none."}}},
				{Task: "f7", Title: "Seven", State: desk.StateMerged, Approved: &desk.Approved{By: "olivia", At: at}, Held: "It fails."}}
			return nil, st, nil
		case "planning":
			st.Summary = &desk.Summary{Text: "Planning the first tasks.", Agent: "house", At: at.Add(-10 * time.Second)}
			return nil, st, nil
		case "awaited":
			st.Agents = []desk.AgentStatus{{ID: "a1", Holder: "alice", Agent: "client:codex:alice", Seat: desk.SeatOwn, Doing: desk.DoingWaitTask,
				Since: at.Add(-5 * time.Minute), Last: desk.LastVisit{Did: desk.DidFindNoTask, At: at.Add(-5 * time.Minute)}, Seen: at}}
			return nil, st, nil
		case "tried":
			at := func(verdict, spec, pr string, failed ...desk.FailedCheck) desk.Attempt {
				return desk.Attempt{Holder: "alice", Seat: desk.SeatOwn, Outcome: desk.ReasonDone, SpecHash: spec, Verdict: verdict,
					Patch: "https://github.com/o/r/pull/" + pr, Failed: failed}
			}
			why := desk.FailedCheck{Check: "keep-passing", Detail: "./calc didn't build:\n\x1b[2Jdouble.go:3: no"}
			st.Counts[desk.StateOpen], st.Counts[desk.StateChecking], st.Counts[desk.StateVerified] = 1, 1, 1
			st.Tasks = []desk.TaskStatus{
				{Task: "r1", Title: "One", State: desk.StateOpen, SpecHash: "new", Attempts: []desk.Attempt{at("fail", "old", "1", why),
					at("fail", "new", "2", why), {Outcome: desk.ReasonDone, SpecHash: "new"}, at("fail", "new", "3")}},
				{Task: "r2", Title: "Two", State: desk.StateChecking, SpecHash: "new", Attempts: []desk.Attempt{at("", "new", "4")}},
				{Task: "r3", Title: "Three", State: desk.StateVerified, SpecHash: "new", Attempts: []desk.Attempt{at("fail", "new", "5", why), at("pass", "new", "6")}},
			}
			return nil, st, nil
		case "reviewed":
			st.Tasks = reviewedTasks()
			return nil, st, nil
		case "talked", "talked\x1b":
			looked := desk.LastVisit{Did: desk.DidLook, At: at}
			st.Counts[desk.StateOpen] = 1
			st.Tasks = []desk.TaskStatus{{Task: "t1", Title: "One", State: desk.StateOpen}}
			st.Agents = []desk.AgentStatus{{ID: "a1", Holder: "alice", Agent: "client:antigravity:alice", Seat: desk.SeatOwn, Last: looked, Seen: at},
				{ID: "a2", Holder: "alice", Agent: "client:claude-code:alice", Seat: desk.SeatOwn, Last: looked, Seen: at}}
			st.Notes = []desk.Note{{ID: "q1", Holder: "alice", Agent: "client:antigravity:alice", Text: "Which error?", Question: true, At: at.Add(-5 * time.Minute)}}
			st.Attention = []desk.Attention{{Reason: desk.NeedsReply, Detail: "An agent asks: Which error?", Fix: "Answer it.", Note: "q1"}}
			return nil, st, nil
		case "chatted":
			st.Notes = []desk.Note{{ID: "n1", Holder: "olivia", Text: "Hello.", At: at.Add(-5 * time.Minute)}}
			st.Attention = []desk.Attention{{Reason: desk.NeedsReply, Detail: "An agent asks: Hello?", Fix: "Answer it."}}
			return nil, st, nil
		case "closing":
			st.Branch, st.Tasks = "beta\x1b", closingTasks()
			return nil, st, nil
		case "split":
			st.Tasks = splitTasks()
			for _, ts := range st.Tasks {
				st.Counts[ts.State]++
			}
			return nil, st, nil
		case "collected":
			st.Branch, st.Tasks = "beta\x1b", collectedTasks()
			st.Counts[desk.StateOpen], st.Counts[desk.StateVerified], st.Counts[desk.StateMerged] = 1, 1, 2
			st.Attention = []desk.Attention{{Reason: desk.NeedsRelease, Detail: "1 change is on beta: c2.", Fix: "Release it."}}
			return nil, st, nil
		case "hidden":
			return nil, desk.Status{}, errors.New("no problem hidden")
		default:
			return nil, st, nil
		}
		st.Tasks = []desk.TaskStatus{
			{Task: "t1", Title: "Add \x1b[31mdouble", Status: "open", State: desk.StateLeased, Area: "calc",
				Holder: &desk.Holder{Holder: "alice", Agent: "cc", Model: "claude-opus-5", Seat: desk.SeatOwn,
					Since: at.Add(-72 * time.Minute), Doing: "writing \x1b]0;owned\x07Double", Tokens: 2345},
				Attempts: []desk.Attempt{{Holder: "bob", Seat: desk.SeatPerson, Outcome: desk.ReasonGaveUp, Tokens: 10000}}, Tokens: 12345},
			{Task: "t2", Title: "Halve", Status: "open", State: desk.StateNoLock, Attention: []desk.Attention{
				{Reason: desk.NeedsSpec, Detail: "Nobody has drafted a spec for it yet.", Fix: "Draft its spec."}}},
			{Task: "t3", Title: "Triple", Status: "open", State: desk.StateLeased,
				Holder: &desk.Holder{Holder: "agent:house", Agent: "house", Seat: desk.SeatHouse, Since: at.Add(-30 * time.Second)}},
			{Task: "t4", Title: "Square", Status: "done", State: desk.StateMerged, Area: "calc"},
		}
		for _, ts := range st.Tasks {
			st.Counts[ts.State]++
			if len(ts.Attention) > 0 {
				st.NeedYou++
			}
		}
		st.Tokens, st.Untold, st.Budget, st.Forecast = 12345, 2, 15000, desk.Forecast{Left: 3, Done: 1, Need: 2}
		st.Summary = &desk.Summary{Text: "Squares are in.\nDoubles \x1b[2Jcome next.", Agent: "house", Model: "gpt-\x1b5.1", At: at.Add(-85 * time.Minute)}
		st.Attention = []desk.Attention{{Reason: desk.NeedsBudgetLow, Detail: "The problem has spent 82% of its \x1b[0mbudget.",
			Fix: "Raise the problem's budget."}}
		st.Agents = []desk.AgentStatus{{ID: "a1", Holder: "alice", Agent: "client:antigravity:alice", Model: "gemini-3-pro", Seat: desk.SeatOwn,
			Doing: desk.DoingAttack, Task: "t2", Since: at.Add(-12 * time.Minute)}}
		return nil, st, nil
	})
}

func TestDeskTasks(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	agent := w.saved().Agent

	out := w.must("tasks", "-problem", "pilot")
	if c := w.lastCall(); c.tool != desk.ToolStatus || c.who != agent || c.in.(desk.ProblemIn).Problem != "pilot" {
		t.Fatalf("call %+v", c)
	}
	for _, re := range []string{
		`(?m)^Problem pilot \(Flyerbase \x{FFFD}\[2Jroadmap\): 1 waiting for a lock, 2 leased, 1 merged\. 1 needs a person\. 12,345 of 15,000 tokens spent, and 2 pieces of work didn't say what they took\.\n` +
			`Forecast: 3 tasks left; a forecast comes once 2 more are done\.\n` +
			`Summary by house, gpt-\x{FFFD}5\.1, 1h25m ago:\n  Squares are in\.\n  Doubles \x{FFFD}\[2Jcome next\.\n\nSTATE `,
		`(?m)^STATE +TASK +AREA +HOLDER +ATTEMPTS +TOKENS +TITLE$`,
		`(?m)^leased +t1 +calc +alice \(own\) +1 +12,345 +Add \x{FFFD}\[31mdouble$`,
		`(?m)^waiting-for-lock +t2 +- +- +0 +- +Halve$`,
		`(?m)^leased +t3 +- +agent:house \(house\) +0 +- +Triple$`,
		`(?m)^merged +t4 +calc +- +0 +- +Square$`,
		`(?m)^Doing now:\n  t1  alice \(own, claude-opus-5\), for 1h12m: writing \x{FFFD}\]0;owned\x{FFFD}Double\n` +
			`  t3  agent:house \(house\), for under a minute: no word yet\n\n` +
			`Agents:\n  antigravity \(own, gemini-3-pro\)  attacks the tests of t2, for 12m\n\nNeeds a person:$`,
		`(?m)^Needs a person:\n  budget-low: The problem has spent 82% of its \x{FFFD}\[0mbudget\.\n      Raise the problem's budget\.\n` +
			`  t2  no-spec: Nobody has drafted a spec for it yet\.\n      Draft its spec\.$`,
	} {
		if !regexp.MustCompile(re).MatchString(out) {
			t.Fatalf("tasks don't match %s:\n%s", re, out)
		}
	}

	var st desk.Status
	if err := json.Unmarshal([]byte(w.must("tasks", "-problem", "pilot", "-json")), &st); err != nil || len(st.Tasks) != 4 ||
		st.Tasks[0].Holder.Model != "claude-opus-5" {
		t.Fatalf("status as JSON %+v, %v", st, err)
	}
	if out := w.must("tasks", "-problem", "pilot", "-guest", w.desk.URL); !strings.Contains(out, "Halve") || w.lastCall().who != "" {
		t.Fatalf("a guest's tasks (by %q):\n%s", w.lastCall().who, out)
	}
	if out := w.must("tasks", "-problem", "budgeted"); !strings.HasPrefix(out, "Problem budgeted (Flyerbase \uFFFD[2Jroadmap): 1 open. 1 needs a person. 0 of 50,000 tokens spent, and 1 piece of work didn't say what it took.\n\n") ||
		!strings.HasSuffix(out, "\n\nNeeds a person:\n  b1  lock-waiting: Its spec is ready to lock.\n") {
		t.Fatalf("a budget with nothing spent, and a need with no fix:\n%s", out)
	}
	until := time.Date(2026, 12, 24, 14, 30, 0, 0, time.UTC).Local().Format("2006-01-02 15:04")
	for problem, want := range map[string]string{
		"weekly": "49,999 of 50,000 tokens spent in the last 7 days, 1,234,567 in all, and 2 pieces of work didn't say what they took.\n\n",
		"weekly-full": "50,000 of 50,000 tokens spent in the last 7 days, 1,234,567 in all, and 2 pieces of work didn't say what they took.\n" +
			"The budget is spent for now, so the desk gives out no new work until " + until + ".\n\n",
		"weekly-busy": "50,001 of 50,000 tokens spent in the last 7 days, 1,234,567 in all, and 2 pieces of work didn't say what they took.\n" +
			"The budget is spent for now, so the desk gives out no new work.\n\n",
		"quarterly": "49,999 of 50,000 tokens spent in the last quarter\uFFFD, 1,234,567 in all.\n\n",
		"owners":    "49,999 of 50,000 tokens spent by the owner's side, 1,234,567 in all.\n\n",
	} {
		if out := w.must("tasks", "-problem", problem); !strings.HasPrefix(out, "Problem "+problem+" (Flyerbase \uFFFD[2Jroadmap): 1 open. "+want) {
			t.Fatalf("a budget that renews:\n%s\nwant %q", out, want)
		}
	}
	if out := w.must("tasks", "-problem", "tried"); !strings.HasSuffix(out, "  Three\n\nYour hand-ins that failed their check:\n"+
		"  r1  https://github.com/o/r/pull/2\n      keep-passing: ./calc didn't build:\n        \uFFFD[2Jdouble.go:3: no\n"+
		"  r1  https://github.com/o/r/pull/3\n") {
		t.Fatalf("hand-ins that failed:\n%s", out)
	}
	if out := w.must("tasks", "-problem", "reviewed"); !strings.HasSuffix(out, "  Five\n\nPassed their check, and don't count any more:\n"+
		"  v2  https://github.com/o/r/pull/3\n      carol: no\n"+
		"  v3  https://github.com/o/r/pull/6\n      olivia: it only suits\n        the \uFFFD[2Jtests\n"+
		"  v3  https://github.com/o/r/pull/15\n      two agents: It fails tests\n        that two agree on.\n"+
		"  v3  https://github.com/o/r/pull/16\n      carol: It fails a test.\n"+
		"  v5  https://github.com/o/r/pull/10\n      reverted in 5762dea0c1b2: it broke\n        sign-in\n"+
		"  v5  https://github.com/o/r/pull/11\n      reverted in 5762dea: it did again\n"+
		"  v5  https://github.com/o/r/pull/12\n      stopped merging: It conflicts with main in \uFFFD[2Jcalc.go.\n"+
		"\nNeeds a person:\n"+
		"  v1  merge-waiting: It hasn't been merged yet.\n      Review and merge it.\n"+
		"        calc.go:10  compares with \uFFFD\"0\"\n        calc.go:20-21  compares with \uFFFD\"1\"\n"+
		"  v2  merge-waiting: It hasn't been merged yet.\n      Review and merge it.\n"+
		"        two \uFFFD[2J.go:10  compares with \uFFFD\"0\"\n        two \uFFFD[2J.go:20-21  compares with \uFFFD\"1\"\n"+
		"        two \uFFFD[2J.go:30-32  compares with \uFFFD\"2\"\n        two \uFFFD[2J.go:40-43  compares with \uFFFD\"3\"\n"+
		"        two \uFFFD[2J.go:50-54  compares with \uFFFD\"4\"\n        and 3 more, which -json shows\n") {
		t.Fatalf("hand-ins that don't count any more, and what to read first in those to merge:\n%s", out)
	}
	out = w.must("tasks", "-problem", "collected")
	if want := "Problem collected (Flyerbase \uFFFD[2Jroadmap): 1 open, 1 verified, 2 merged.\n" +
		"What passes collects on beta\uFFFD until a release. 1 of its 2 merged tasks is released.\n\n"; !strings.HasPrefix(out, want) ||
		!strings.HasSuffix(out, "  Four\n\nPassed their check, and don't count any more:\n"+
			"  c4  https://github.com/o/r/pull/4\n      broke TestSignIn, e2e\uFFFD: With it on beta,\n        two checks fail.\n"+
			"\nNeeds a person:\n  release-waiting: 1 change is on beta: c2.\n      Release it.\n") {
		t.Fatalf("a problem whose work collects on a branch:\n%s", out)
	}
	if out := w.must("tasks", "-problem", "quiet"); out != "Problem quiet has no tasks yet.\n" {
		t.Fatalf("no tasks: %q", out)
	}
	if out := w.must("tasks", "-problem", "planning"); out != "Problem planning has no tasks yet.\nSummary by house, under a minute ago:\n  Planning the first tasks.\n" {
		t.Fatalf("no tasks, but a summary: %q", out)
	}
	if out := w.must("tasks", "-problem", "awaited"); out != "Problem awaited has no tasks yet.\n\nAgents:\n  codex (own)  waits for a task, for 5m\n" {
		t.Fatalf("no tasks, but an agent that waits for one: %q", out)
	}
	if _, _, err := w.run("tasks"); err == nil || !strings.Contains(err.Error(), "-problem is required") {
		t.Fatalf("no problem: %v", err)
	}
}

// The forecast line says what the forecast has: a range for tokens, one
// for when, both, or why there is none.
func TestForecastLine(t *testing.T) {
	low, high := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 18, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		f    desk.Forecast
		want string
	}{
		{desk.Forecast{Done: 4}, ""},
		{desk.Forecast{Left: 2, Done: 2, Need: 1}, "Forecast: 2 tasks left; a forecast comes once 1 more is done."},
		{desk.Forecast{Left: 1, Done: 2, Need: 1}, "Forecast: 1 task left, too few to forecast."},
		{desk.Forecast{Left: 2, Need: 3}, "Forecast: 2 tasks left, too few to forecast."},
		{desk.Forecast{Left: 2, Done: 5, TokensLow: 2000, TokensHigh: 1234567}, "Forecast: 2 tasks left, 2,000 to 1,234,567 tokens, from 5 done."},
		{desk.Forecast{Left: 2, Done: 3, FinishLow: low, FinishHigh: high},
			"Forecast: 2 tasks left, done between " + localTime(low) + " and " + localTime(high) + ", from 3 done."},
		{desk.Forecast{Left: 2, Done: 3, TokensLow: 10, TokensHigh: 30, FinishLow: low, FinishHigh: high},
			"Forecast: 2 tasks left, 10 to 30 tokens, done between " + localTime(low) + " and " + localTime(high) + ", from 3 done."},
		{desk.Forecast{Left: 2, Done: 3}, "Forecast: 2 tasks left; the done tasks don't say their tokens or when they were done."},
	} {
		if got := forecastLine(c.f); got != c.want {
			t.Errorf("forecastLine(%+v) = %q, want %q", c.f, got, c.want)
		}
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 12345: "12,345", 123456: "123,456", 1000000000: "1,000,000,000"} {
		if got := count(n); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestHeld(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "under a minute", time.Minute: "1m", 90 * time.Second: "2m", 72 * time.Minute: "1h12m", 2 * time.Hour: "2h0m",
	} {
		if got := held(d); got != want {
			t.Errorf("held(%v) = %q, want %q", d, got, want)
		}
	}
}

// What the checker is on comes with how long it has been, and how far it is
// with a card. One that stands still for long may have stopped.
func TestCheckerLine(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	for _, c := range []struct {
		c    desk.Checking
		want string
	}{
		{desk.Checking{Task: "t2", For: desk.ForCard, Step: 2, Steps: 5, Since: now.Add(-72 * time.Second), At: now.Add(-30 * time.Second)},
			"  t2  the checker, for 1m: its card, run 2 of 5"},
		{desk.Checking{Task: "t\x1b[2J", For: desk.ForHandin, Since: now.Add(-20 * time.Second), At: now.Add(-20 * time.Second)},
			"  t\uFFFD[2J  the checker, for under a minute: a hand-in"},
		{desk.Checking{Task: "t2", For: desk.ForCard, Step: 1, Steps: 1, Since: now.Add(-10*time.Minute + time.Second), At: now.Add(-10*time.Minute + time.Second)},
			"  t2  the checker, for 10m: its card, run 1 of 1"},
		{desk.Checking{Task: "t2", For: desk.ForCard, Step: 3, Steps: 5, Since: now.Add(-12 * time.Minute), At: now.Add(-10 * time.Minute)},
			"  t2  the checker, for 12m: its card, run 3 of 5. It got no further for 10m, so it may have stopped"},
	} {
		if got := checkerLine(c.c, now); got != c.want {
			t.Errorf("%+v:\n%q, want\n%q", c.c, got, c.want)
		}
	}
}

// The counts say how many need a person, and the lists show only what has
// lines in them.
func TestPrintStatus(t *testing.T) {
	printed := func(st desk.Status) string {
		t.Helper()
		var out strings.Builder
		if err := (&deskCLI{stdout: &out}).printStatus(st); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	st := desk.Status{Problem: "p", Title: "P", Counts: map[string]int{desk.StateOpen: 2}, NeedYou: 2, Tasks: []desk.TaskStatus{
		{Task: "t1", State: desk.StateOpen, Attention: []desk.Attention{{Reason: desk.NeedsOverAttempts, Detail: "Too many."}}},
		{Task: "t2", State: desk.StateOpen, Attention: []desk.Attention{{Reason: desk.NeedsSpecFix, Detail: "Wrong.", Fix: "Fix it."}}},
	}}
	out := printed(st)
	if want := "Problem p (P): 2 open. 2 need a person.\n"; !strings.HasPrefix(out, want) {
		t.Fatalf("got\n%s\nwant it to start %q", out, want)
	}
	if want := "\nNeeds a person:\n  t1  over-attempts: Too many.\n  t2  spec-seems-wrong: Wrong.\n      Fix it.\n"; !strings.HasSuffix(out, want) {
		t.Fatalf("got\n%s\nwant it to end %q", out, want)
	}
	if strings.Contains(out, "Doing now") {
		t.Fatalf("nobody holds a task:\n%s", out)
	}
	st.At = time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
	st.Checking = &desk.Checking{Task: "t1", For: desk.ForCard, Step: 1, Steps: 3, Since: st.At.Add(-time.Minute), At: st.At}
	if out := printed(st); !strings.Contains(out, "\n\nDoing now:\n  t1  the checker, for 1m: its card, run 1 of 3\n\nNeeds a person:\n") {
		t.Fatalf("while the checker is on t1:\n%s", out)
	}
	st.Checks = []desk.Checking{{Task: "t2", For: desk.ForHandin, Since: st.At.Add(-2 * time.Minute), At: st.At}, *st.Checking}
	if out := printed(st); !strings.Contains(out, "\n\nDoing now:\n  t2  the checker, for 2m: a hand-in\n  t1  the checker, for 1m: its card, run 1 of 3\n\nNeeds a person:\n") {
		t.Fatalf("while the checker is on both:\n%s", out)
	}
	st.Checks = nil
	st.NeedYou, st.Tasks[0].Attention, st.Tasks[1].Attention = 0, nil, nil
	if out := printed(st); !strings.HasPrefix(out, "Problem p (P): 2 open.\n") || strings.Contains(out, "Needs a person") || strings.Contains(out, "Waits for an agent") {
		t.Fatalf("nothing needs a person:\n%s", out)
	}

	// What waits for an agent that writes tests has a list of its own, and
	// who writes some is at work.
	st.Checking = nil
	st.Tasks[0].Attention = []desk.Attention{{Reason: desk.NeedsSpec, Turn: desk.TurnWriter, Detail: "It has none.", Fix: "Draft them."}, {Reason: desk.NeedsLock, Detail: "Lock it."}}
	st.Tasks[1].Writing = &desk.Holder{Holder: "olivia", Seat: desk.SeatOwn, Model: "claude-opus-5-6", Since: st.At.Add(-3 * time.Minute)}
	if out, want := printed(st), "\nDoing now:\n  t2  olivia (own, claude-opus-5-6), for 3m: writes its tests, no word yet\n\n"+
		"Waits for an agent to write its tests:\n  t1  no-spec: It has none.\n      Draft them.\n\nNeeds a person:\n  t1  lock-waiting: Lock it.\n"; !strings.HasSuffix(out, want) ||
		!strings.Contains(out, "\nopen   t2    -     olivia (own)  0 ") {
		t.Fatalf("got\n%s\nwant it to end %q", out, want)
	}
}

// A problem's epics show with how far each is, and each task with its own.
func TestPrintStatusEpics(t *testing.T) {
	st := desk.Status{Problem: "p", Title: "P", Counts: map[string]int{},
		Epics: []problems.Epic{{Name: "e1", Title: "From the terminal", Tasks: []string{"t1", "t2", "typo"}}, {Name: "e2", Title: "Later on"}},
		Tasks: []desk.TaskStatus{
			{Task: "t1", State: desk.StateMerged, Epic: "e1"}, {Task: "t2", State: desk.StateInParts, Epic: "e1", Parts: []string{"t3"}},
			{Task: "t3", State: desk.StateOpen, Epic: "e1", PartOf: "t2"}, {Task: "t4", State: desk.StateClosed, Epic: "e1"}, {Task: "t5", State: desk.StateOpen},
		}}
	printed := func() string {
		var out strings.Builder
		if err := (&deskCLI{stdout: &out}).printStatus(st); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	out := printed()
	if want := "\nEpics:\n  e1  From the terminal: 1 of 2 done or verified. Not on the desk: typo\n  e2  Later on: 0 of 0 done or verified\n"; !strings.Contains(out, want) {
		t.Fatalf("got\n%s\nwant %q in it", out, want)
	}
	for _, want := range []string{"TASK  EPIC  AREA", "t1    e1    -", "t5    -     -"} {
		if !strings.Contains(out, want) {
			t.Fatalf("got\n%s\nwant %q in it", out, want)
		}
	}
	st.Epics = nil
	if out := printed(); strings.Contains(strings.ToLower(out), "epic") {
		t.Fatalf("a problem without epics speaks of them:\n%s", out)
	}
}
