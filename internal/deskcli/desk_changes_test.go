package deskcli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// collectedTasks are the tasks of the stand-in desk's problem collected, whose
// work collects on a branch: c1 passed and isn't on it yet, c2 is on it, c3 is
// released, and c4 broke something.
func collectedTasks() []desk.TaskStatus {
	at := func(id string, no *desk.Rejected) desk.Attempt {
		return desk.Attempt{Holder: "alice", Seat: desk.SeatOwn, Outcome: desk.ReasonDone, SpecHash: "new", Handin: "h" + id,
			Patch: "https://github.com/o/r/pull/" + id, Verdict: "pass", Verified: true, Rejected: no}
	}
	return []desk.TaskStatus{
		{Task: "c1", Title: "One", State: desk.StateVerified, SpecHash: "new", Attempts: []desk.Attempt{at("1", nil)}},
		{Task: "c2", Title: "Two", State: desk.StateMerged, SpecHash: "new", Attempts: []desk.Attempt{at("2", nil)}},
		{Task: "c3", Title: "Three", State: desk.StateMerged, SpecHash: "new", Attempts: []desk.Attempt{at("3", nil)}, Released: &desk.Released{Commit: "5762dea0c1b2"}},
		{Task: "c4", Title: "Four", State: desk.StateOpen, SpecHash: "new", StartsFrom: "h4", Attempts: []desk.Attempt{
			at("5", &desk.Rejected{Broke: []string{"TestOlder"}, Reason: "An earlier one."}),
			at("4", &desk.Rejected{Broke: []string{"TestSignIn", "e2e\x1b"}, Reason: "With it on beta,\ntwo checks fail."})}},
	}
}

// changesTool gives a stand-in desk server desk_changes.
func (w *deskWorld) changesTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolChanges}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ProblemIn) (*mcp.CallToolResult, desk.Changes, error) {
		who := w.record(req, desk.ToolChanges, in)
		at := time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)
		out := desk.Changes{Problem: in.Problem, Title: "Flyerbase \x1b[2Jroadmap", Changes: []desk.Change{}, At: at}
		full := desk.Change{Task: "c2", Title: "Two \x1b[2J", Objective: "Say what\n\x1b[2Jcame out.\n", DoneWhen: []string{"It is\n  said.", "It is true."}, Handin: "h2",
			Pull: "https://github.com/o/r/pull/2", Head: "c0de", Base: "ba5e", PassedAt: at.Add(-90 * time.Minute),
			By: desk.Maker{Holder: "alice", Agent: "client:claude-code:alice", Model: "claude-opus-5-5", Seat: desk.SeatOwn}, OnBranch: true, Needs: []string{"c0", "c1"},
			Tests:   []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDouble", "TestHalf"}}, {Package: "./say", Tests: []string{"TestSay"}}},
			Drops:   []desk.Dropped{{Path: "calc/calc_test.go", Tests: []string{"TestThird"}, Why: "Nobody \x1b[2Jdoes that."}, {Path: "say_test.go", Tests: []string{"TestHum", "TestSing"}, Why: "It only talks."}},
			Touches: []problems.Touch{{Area: "rules", Words: "access rules", Files: []string{"a.cedar\x1b", "b.cedar", "c.cedar", "d.cedar"}, More: 3}, {Area: "dependencies", Words: "dependencies", Files: []string{"go.mod"}, What: "go.mod adds a \x1b[2Jv1"}},
			Gap:     &desk.Gap{Why: "a review sees it", Fakes: []desk.PassingFake{{Name: "stub"}, {Patch: strings.Repeat("ab", 32)}}}, Coverage: &problems.Coverage{Statements: 4, Run: 3},
			ReadFirst: placesToRead("calc.go", 7)}
		bare := desk.Change{Task: "c1", Title: "One", Pull: "https://github.com/o/r/pull/1", PassedAt: at, By: desk.Maker{Holder: "agent:house", Seat: desk.SeatHouse}}
		switch in.Problem {
		case "collected":
			out.Branch, out.Changes = "beta", []desk.Change{full, bare}
			out.Last = &desk.LastRelease{Commit: "5762dea0c1b2", At: at.Add(-time.Hour), Tasks: []string{"c3", "c9\x1b"}}
			out.Request = "https://github.com/o/r/compare/beta-release\x1b"
		case "late":
			out.Branch, out.Changes = "beta", []desk.Change{bare}
		case "all":
			bare.OnBranch = true
			out.Branch, out.Changes = "beta", []desk.Change{bare}
		case "shown":
			bare.Says, bare.Objective = "Every number \x1b[2Jdoubles.", "For whoever does it."
			bare.Demo = &desk.Demo{Watch: "The 3 becomes\n a 6.", Before: &problems.Shown{Result: "fail", Printed: "> double 3\n3\x1b"}}
			later := bare
			later.Demo = &desk.Demo{Watch: bare.Demo.Watch, Before: bare.Demo.Before, After: &problems.Shown{Result: "pass", Printed: "> double 3\n6", Cut: true}}
			out.Changes = []desk.Change{bare, later}
		case "split":
			part, alone := bare, bare
			part.Whole = []desk.Whole{{Task: "s0", Title: "Read \x1b[2Jlogs", Parts: []desk.PartOf{{Task: "s1", Title: "Read one"}, {Task: "s4", Title: "Four", This: true}, {Task: "s2", Title: "Show \x1bit"}}},
				{Task: "s4", Title: "Four", Parts: []desk.PartOf{{Task: "s5", Title: "Five"}, {Task: "c1", Title: "One", This: true}}}}
			alone.Whole = []desk.Whole{{Task: "s8", Title: "Eight", Parts: []desk.PartOf{{Task: "c1", Title: "One", This: true}}}}
			out.Changes = []desk.Change{part, alone}
		case "reviewed":
			out.Changes = []desk.Change{bare, bare}
		case "read":
			read := bare
			read.Readings = []desk.Reading{{Holder: "alice", Agent: "client:antigravity:alice", Model: "gemini-3-pro", Seat: desk.SeatOwn, Objects: true, Says: "Wrong for -3:\nit \x1b[2Jis 6."},
				{Holder: "agent:house", Agent: "house", Model: "gpt-5.1", Seat: desk.SeatHouse, WroteTests: true, Says: "Fine."}}
			out.Changes, out.GetsRead = []desk.Change{read, bare}, true
		case "tested":
			read := bare
			agrees := &desk.Opinion{Agent: "client:claude-code:bob", Model: "claude-opus-5-6", Seat: desk.SeatOwn, Maker: true, Agrees: true, Says: "Right:\nit \x1b[2Jsays so."}
			doesnt := &desk.Opinion{Agent: "house", Model: "gpt-5.1", Seat: desk.SeatHouse, Says: "Nobody asked for that."}
			for _, brought := range []desk.Brought{{Card: "c7", Result: desk.TestsShow, Detail: "./calc TestThree: got 6\x1b[2J,\nwant -6"}, {Result: desk.TestsShowNothing, Detail: "It passes them."}, {},
				{Card: "c8", Result: desk.TestsShow, Detail: "It fails.", Opinion: agrees}, {Card: "c9", Result: desk.TestsShow, Detail: "It fails.", Opinion: doesnt}} {
				read.Readings = append(read.Readings, desk.Reading{Agent: "client:antigravity:alice", Model: "gemini-3-pro", Seat: desk.SeatOwn, Objects: true, Says: "Wrong for -3.", Test: &brought})
			}
			out.Changes, out.GetsRead = []desk.Change{read}, true
		case "approving", "back", "holding", "moving", "manual":
			out = approving(in.Problem, who, at)
		case "newcomers":
			out = waitingFor(who, at)
		case "done":
			out = approving(in.Problem, who, at)
			out.Changes = out.Changes[2:3]
		case "idle":
			out.Branch, out.Releases, out.CanApprove = "beta", true, true
		case "kept":
			out = w.kept
		}
		return nil, out, nil
	})
}

// changes says what passed and isn't on the main branch, with all that a
// person needs to decide about each: to an agent, or to a guest.
func TestDeskChanges(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("changes", "-problem", "collected")
	if c := w.lastCall(); c.tool != desk.ToolChanges || c.who != w.saved().Agent || c.in != (desk.ProblemIn{Problem: "collected"}) {
		t.Fatalf("call %+v", c)
	}
	released := time.Date(2026, 12, 24, 11, 30, 0, 0, time.UTC).Local().Format(time.RFC3339)
	covered := problems.Coverage{Statements: 4, Run: 3}
	if want := "Problem collected (Flyerbase \uFFFD[2Jroadmap): 2 changes passed and aren't on the main branch yet. 1 of them is on beta, so the next release can bring that one.\n" +
		"The last release, at " + released + ", brought c3, c9\uFFFD.\n" +
		"\nc2  Two \uFFFD[2J\n" +
		"  https://github.com/o/r/pull/2, by alice (own, claude-opus-5-5), passed 1h30m ago\n" +
		"  Can't go without: c0, c1.\n" +
		"  Say what\n  \uFFFD[2Jcame out.\n" +
		"  - It is said.\n  - It is true.\n" +
		"  Passed: ./calc TestDouble, TestHalf\n  Passed: ./say TestSay\n" +
		"  It changes access rules, so look there yourself: a.cedar\uFFFD, b.cedar, c.cedar and 4 more\n  It changes dependencies, so look there yourself: go.mod. go.mod adds a \uFFFD[2Jv1\n" +
		"  TestThird of calc/calc_test.go goes away with it. Nobody \uFFFD[2Jdoes that.\n  TestHum, TestSing of say_test.go go away with it. It only talks.\n" +
		"  " + covered.String() + "\n" +
		"  Its tests are known to let wrong fixes through: stub, abababababab. a review sees it\n" +
		"  Look at first:\n    calc.go:10  compares with \uFFFD\"0\"\n    calc.go:20-21  compares with \uFFFD\"1\"\n    calc.go:30-32  compares with \uFFFD\"2\"\n" +
		"    calc.go:40-43  compares with \uFFFD\"3\"\n    calc.go:50-54  compares with \uFFFD\"4\"\n    and 2 more, which -json shows\n" +
		"\nc1  One\n  https://github.com/o/r/pull/1, by agent:house (house), passed under a minute ago\n  Not on beta yet.\n" +
		"\nTo release what is on beta, open this pull request, or merge it if it is open:\nhttps://github.com/o/r/compare/beta-release\uFFFD\n"; out != want {
		t.Fatalf("printed\n%s\nwant\n%s", out, want)
	}
	for problem, want := range map[string]string{
		"quiet":    "nothing that passed waits for the main branch.\n",
		"late":     "1 change passed and isn't on the main branch yet. It isn't on beta yet, so the next release can't bring it.\n",
		"all":      "1 change passed and isn't on the main branch yet. It is on beta, so the next release can bring it.\n",
		"reviewed": "2 changes passed and aren't on the main branch yet. A person merges each pull request.\n",
	} {
		out := w.must("changes", "-problem", problem, "-guest", w.desk.URL)
		if head, _, _ := strings.Cut(out, "\n\n"); strings.TrimSpace(head)+"\n" != "Problem "+problem+" (Flyerbase \uFFFD[2Jroadmap): "+want || w.lastCall().who != "" {
			t.Errorf("%s, to %q:\n%s\nwant %s", problem, w.lastCall().who, out, want)
		}
		if strings.Contains(out, "Not on") != (problem == "late") || strings.Contains(out, "To release") {
			t.Errorf("%s:\n%s", problem, out)
		}
	}
	// A demo needs both sides: the first one's check didn't keep what it prints.
	byline := "  https://github.com/o/r/pull/1, by agent:house (house), passed under a minute ago\n  Every number \uFFFD[2Jdoubles.\n"
	if _, shown, _ := strings.Cut(w.must("changes", "-problem", "shown"), "\n\n"); shown != "c1  One\n"+byline+"\nc1  One\n"+byline+
		"  Watch: The 3 becomes\uFFFD a 6.\n  Before:\n    > double 3\n    3\uFFFD\n  After:\n    > double 3\n    6\n    …\n" {
		t.Errorf("with a demo it prints\n%s", shown)
	}
	// What agents found that read it, or that none has.
	byline = strings.TrimSuffix(byline, "  Every number \uFFFD[2Jdoubles.\n")
	if _, read, _ := strings.Cut(w.must("changes", "-problem", "read"), "\n\n"); read != "c1  One\n"+byline+
		"  antigravity (own, gemini-3-pro) read it and OBJECTS: Wrong for -3:\n    it \uFFFD[2Jis 6.\n"+
		"  house (house, gpt-5.1), which also wrote its tests, read it and has no objection: Fine.\n"+
		"\nc1  One\n"+byline+"  No other agent has read it yet.\n" {
		t.Errorf("where agents read the changes it prints\n%s", read)
	}
	// And what the checker made of the tests that they brought, and a second agent.
	const objects = "  antigravity (own, gemini-3-pro) read it and OBJECTS: Wrong for -3.\n"
	if _, read, _ := strings.Cut(w.must("changes", "-problem", "tested"), "\n\n"); read != "c1  One\n"+byline+
		objects+"    The change FAILS the tests that it brought, each time that the checker ran them: ./calc TestThree: got 6\uFFFD[2J,\n    want -6\n"+
		"    This shows them, and how to make them the task's own: flyerbase desk card -card c7\n"+
		objects+"    The tests that it brought show nothing: It passes them.\n"+
		objects+"    The checker is yet to run the tests that it brought on the change.\n"+
		objects+"    The change FAILS the tests that it brought, each time that the checker ran them: It fails.\n"+
		"    claude-code (own, claude-opus-5-6), which made the change, agrees with these tests: Right:\n    it \uFFFD[2Jsays so.\n"+
		"    This shows them, and how to make them the task's own: flyerbase desk card -card c8\n"+
		objects+"    The change FAILS the tests that it brought, each time that the checker ran them: It fails.\n"+
		"    house (house, gpt-5.1) DOESN'T agree with these tests: Nobody asked for that.\n"+
		"    This shows them, and how to make them the task's own: flyerbase desk card -card c9\n" {
		t.Errorf("where they brought tests it prints\n%s", read)
	}
	var got desk.Changes
	if err := json.Unmarshal([]byte(w.must("changes", "-problem", "collected", "-json")), &got); err != nil || len(got.Changes) != 2 || len(got.Changes[0].ReadFirst) != 7 || got.Last.Commit != "5762dea0c1b2" {
		t.Fatalf("as JSON %+v, %v", got, err)
	}
	for _, args := range [][]string{{}, {"-problem", "collected", "more"}} {
		if _, _, err := w.run(append([]string{"changes"}, args...)...); err == nil {
			t.Errorf("changes %q worked", args)
		}
	}
}

// Work on the problem's branch can be turned down until it is released.
func TestDeskRejectOnTheBranch(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	reject := func(task string) (string, error) {
		out, _, err := w.run("reject", "-problem", "collected", "-token-file", w.userToken("olivia"), "-why", "no", "-yes", "-task", task)
		return out, err
	}
	for task, want := range map[string]string{
		"c1": "Turned down. Task c1 goes back to the agents, and the next one reads why.\nThe desk doesn't close pull requests, so close this one: https://github.com/o/r/pull/1\n",
		"c2": "Turned down. Task c2 goes back to the agents once beta\uFFFD is built again without this change, and the next one reads why.\n" +
			"The desk doesn't close pull requests, so close this one: https://github.com/o/r/pull/2\n",
		"c4": "Turned down. Task c4 was back with the agents already. The next one reads why, instead of starting from it.\n" +
			"The desk doesn't close pull requests, so close this one: https://github.com/o/r/pull/4\n",
	} {
		if out, err := reject(task); err != nil || out != want {
			t.Errorf("%s: %q, %v, want %q", task, out, err, want)
		}
	}
	if _, err := reject("c3"); err == nil || !strings.Contains(err.Error(), "task c3 is merged, so no hand-in of it waits for a merge; to take merged work back, revert its pull request") {
		t.Errorf("one that is released: %v", err)
	}
	two := collectedTasks()[0]
	if got := afterNo(two, two.Attempts[0], 1, "beta", "URL"); got != "Task c1 has 1 more hand-in that passed, so it goes on beta next.\nThe desk doesn't close pull requests, so close this one: URL" {
		t.Errorf("one of two: %q", got)
	}
}

// The line under the counts says how far the merged work is.
func TestBranchLine(t *testing.T) {
	merged := desk.TaskStatus{State: desk.StateMerged}
	for want, st := range map[string]desk.Status{
		"": {Tasks: []desk.TaskStatus{merged}},
		"What passes collects on beta until a release.":                                     {Branch: "beta", Tasks: []desk.TaskStatus{{State: desk.StateVerified}}},
		"What passes collects on beta until a release. 0 of its 1 merged task is released.": {Branch: "beta", Tasks: []desk.TaskStatus{merged}},
		"What passes collects on beta until a release. 1 more is approved for the main branch.": {Branch: "beta",
			Tasks: []desk.TaskStatus{{State: desk.StateVerified, Approved: &desk.Approved{}}}},
		"What passes collects on beta until a release. 2 of its 2 merged tasks are released.": {Branch: "beta", Tasks: []desk.TaskStatus{
			{State: desk.StateMerged, Released: &desk.Released{}}, {State: desk.StateMerged, Released: &desk.Released{}}}},
		"What passes collects on beta until a release. 1 of its 3 merged tasks is released. 2 more are approved for the main branch.": {Branch: "beta", Tasks: []desk.TaskStatus{
			{State: desk.StateMerged, Approved: &desk.Approved{}, Released: &desk.Released{}}, {State: desk.StateMerged, Approved: &desk.Approved{}}, {State: desk.StateMerged, Approved: &desk.Approved{}}}},
	} {
		if got := branchLine(st); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
