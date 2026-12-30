package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// reviewedTasks are the tasks of the stand-in desk's problem reviewed: v1
// has one hand-in to merge or turn down, v2 has two, and v3 to v5 none.
func reviewedTasks() []desk.TaskStatus {
	at := func(id, spec, pr string, verified bool, no *desk.Rejected) desk.Attempt {
		a := desk.Attempt{Holder: "alice", Model: "claude-\x1bopus-5", Seat: desk.SeatOwn, Outcome: desk.ReasonDone, SpecHash: spec, Handin: id,
			Patch: "https://github.com/o/r/pull/" + pr, Verdict: "fail"}
		if verified {
			a.Verified, a.Verdict, a.Rejected = true, "pass", no
		}
		return a
	}
	no := func(by, reason string) *desk.Rejected { return &desk.Rejected{By: by, Reason: reason} }
	return []desk.TaskStatus{
		{Task: "v1", Title: "One \x1b[2J", State: desk.StateVerified, SpecHash: "new", Attempts: []desk.Attempt{
			at("h0", "old", "0", true, nil), at("h1", "new", "1", false, nil),
			at("h14", "new", "14", true, &desk.Rejected{ConflictsWith: "5762dea0c1b2", Reason: "It conflicts with main."}), at("h2", "new", "2", true, nil)},
			Attention: []desk.Attention{{Reason: desk.NeedsMerge, Detail: "It hasn't been merged yet.", Fix: "Review and merge it.",
				ReadFirst: placesToRead("calc.go", 2)}}},
		{Task: "v2", Title: "Two", State: desk.StateVerified, SpecHash: "new", Attempts: []desk.Attempt{
			at("h3", "new", "3", true, no("carol", "no")), at("h4", "new", "4", true, nil), at("h5", "new", "5", true, nil)},
			Attention: []desk.Attention{{Reason: desk.NeedsMerge, Detail: "It hasn't been merged yet.", Fix: "Review and merge it.",
				ReadFirst: placesToRead("two \x1b[2J.go", 8)}}},
		{Task: "v3", Title: "Three", State: desk.StateLeased, SpecHash: "new", AddsTo: []string{"before", "first"}, Attempts: []desk.Attempt{
			at("h6", "new", "6", true, no("olivia", "it only suits\nthe \x1b[2Jtests")), at("h7", "old", "7", true, no("olivia", "an older spec")),
			at("h15", "before", "15", true, &desk.Rejected{Opinion: "h15-a", Reason: "It fails tests\nthat two agree on."}), at("h16", "first", "16", true, no("carol", "It fails a test.")),
			{Holder: "bob", Outcome: desk.ReasonGaveUp, SpecHash: "new"}}},
		{Task: "v4", Title: "Four", State: desk.StateMerged, SpecHash: "new", Attempts: []desk.Attempt{
			at("h8", "new", "8", true, no("olivia", "before it merged")), at("h9", "new", "9", true, nil),
			at("h13", "new", "13", true, &desk.Rejected{ConflictsWith: "5762dea0c1b2", Reason: "It conflicts with main."})}},
		{Task: "v5", Title: "Five", State: desk.StateOpen, SpecHash: "new", StartsFrom: "h12", Attempts: []desk.Attempt{
			at("h10", "new", "10", true, &desk.Rejected{Commit: "5762dea0c1b2a39485f6e7d8c9b0a1f2e3d4c5b6", Reason: "it broke\nsign-in"}),
			at("h11", "new", "11", true, &desk.Rejected{Commit: "5762dea", Reason: "it did again"}),
			at("h12", "new", "12", true, &desk.Rejected{ConflictsWith: "5762dea0c1b2", Reason: "It conflicts with main in \x1b[2Jcalc.go."})}},
	}
}

// placesToRead are n places in a file that a reviewer reads first.
func placesToRead(file string, n int) []desk.Place {
	out := make([]desk.Place, n)
	for i := range out {
		out[i] = desk.Place{Place: problems.Place{Path: file, Line: 10 * (i + 1), EndLine: 10*(i+1) + i, Why: "compares with \x1b\"" + strconv.Itoa(i) + "\"",
			Code: "a line of code"}, Link: "https://github.com/o/r/pull/2/files"}
	}
	return out
}

// rejectTool gives a stand-in desk server desk_reject. The reason "late"
// gets the desk's refusal.
func (w *deskWorld) rejectTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolReject}, func(_ context.Context, req *mcp.CallToolRequest, in desk.RejectIn) (*mcp.CallToolResult, desk.TurnedDown, error) {
		who := w.record(req, desk.ToolReject, in)
		if in.Reason == "late" {
			return nil, desk.TurnedDown{}, fmt.Errorf("hand-in %s has been turned down already", in.Handin)
		}
		for _, ts := range append(reviewedTasks(), collectedTasks()...) {
			for _, a := range ts.Attempts {
				if a.Handin == in.Handin && (in.Problem == "collected") == strings.HasPrefix(ts.Task, "c") {
					return nil, desk.TurnedDown{Handin: a.Handin, Task: ts.Task, Patch: a.Patch,
						Rejected: desk.Rejected{By: who, Reason: in.Reason, At: time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)}}, nil
				}
			}
		}
		return nil, desk.TurnedDown{}, errors.New("no such hand-in")
	})
}

// take-back sends the agent's own no, by the hand-in's id however it was printed.
func TestDeskTakeBack(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const again = "Taken back. Task t1 goes back to the agents. To make the mended change yourself, take it with flyerbase desk next -problem pilot -task t1.\n"
	for _, handin := range []string{"t1-7", "handins/t1-7", "board:t1-7"} {
		if out := w.must("take-back", "-handin", handin, "-why", " its docs\nare wrong "); out != again {
			t.Fatalf("take-back of %s says %q", handin, out)
		}
		if c := w.lastCall(); c.tool != desk.ToolTakeBack || c.in != (desk.TakeBackIn{Handin: "t1-7", Reason: "its docs\nare wrong"}) {
			t.Fatalf("call %+v", c)
		}
	}
	if out := w.must("take-back", "-handin", "t1-8", "-why", "no"); out != again+"The desk doesn't close pull requests, so close this one: https://github.com/acme/app/pull/8\n" {
		t.Fatalf("with a pull request it says %q", out)
	}
	var got desk.TurnedDown
	if err := json.Unmarshal([]byte(w.must("take-back", "-handin", "t1-7", "-why", "no", "-json")), &got); err != nil || got.Handin != "t1-7" || !got.TakenBack {
		t.Fatalf("as JSON %+v, %v", got, err)
	}
	n := w.count(desk.ToolTakeBack)
	for want, args := range map[string][]string{"-handin is required": {"-why", "no"}, "say what is wrong with it, with -why": {"-handin", "t1-7", "-why", " "}} {
		if _, _, err := w.run(append([]string{"take-back"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("take-back %q: %v, want %q", args, err, want)
		}
	}
	if w.count(desk.ToolTakeBack) != n {
		t.Error("the desk was asked all the same")
	}
}

// upholdTool gives a stand-in desk server desk_uphold.
func (w *deskWorld) upholdTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolUphold}, func(_ context.Context, req *mcp.CallToolRequest, in desk.UpholdIn) (*mcp.CallToolResult, desk.TestsUpheld, error) {
		who := w.record(req, desk.ToolUphold, in)
		up := desk.Upheld{TakenBack: true, Reason: in.Reason}
		if who == "olivia" {
			up = desk.Upheld{By: who, Reason: in.Reason}
		}
		return nil, desk.TestsUpheld{Problem: "pilot", Task: in.Task, Upheld: up}, nil
	})
}

// uphold says that a task's tests are right, as the agent that called them wrong or as
// the problem's owner.
func TestDeskUphold(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const holds = "The tests hold. Task t1 goes back to the agents with them. To take it: flyerbase desk next -problem pilot -task t1\n"
	in := desk.UpholdIn{Task: "t1", Reason: "beta was missing\na change"}
	if out := w.must("uphold", "-task", "t1", "-why", " beta was missing\na change "); out != holds {
		t.Fatalf("it says %q", out)
	}
	if c := w.lastCall(); c.tool != desk.ToolUphold || c.in != in || c.who == "olivia" {
		t.Fatalf("call %+v", c)
	}
	var got desk.TestsUpheld
	if err := json.Unmarshal([]byte(w.must("uphold", "-task", "t1", "-why", in.Reason, "-token-file", w.userToken("olivia"), "-json")), &got); err != nil || got.By != "olivia" || got.TakenBack {
		t.Fatalf("as the owner %+v, %v", got, err)
	}
	if c := w.lastCall(); c.tool != desk.ToolUphold || c.in != in || c.who != "olivia" {
		t.Fatalf("the owner's call %+v", c)
	}
	n := w.count(desk.ToolUphold)
	for want, args := range map[string][]string{"-task is required": {"-why", "no"}, "say why its tests are right": {"-task", "t1", "-why", " "}, "-desk goes with -token-file": {"-task", "t1", "-why", "no", "-desk", "https://desk.example"}} {
		if _, _, err := w.run(append([]string{"uphold"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("uphold %q: %v, want %q", args, err, want)
		}
	}
	if w.count(desk.ToolUphold) != n {
		t.Error("the desk was asked all the same")
	}
}

// reject shows a person the hand-in that waits for their merge, asks, and
// turns it down as them, with what is wrong with it.
func TestDeskReject(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	args := func(more ...string) []string {
		return append([]string{"reject", "-problem", "reviewed", "-token-file", olivia}, more...)
	}

	out, errOut, err := w.runIn("n\n", args("-task", "v1", "-why", "it only suits the tests")...)
	if err != nil || out != "Turned down nothing.\n" || w.callsTo(desk.ToolReject) != 0 {
		t.Fatalf("a no: %v %q, %d calls", err, out, w.callsTo(desk.ToolReject))
	}
	if want := "Turn down the hand-in of task v1 of problem reviewed (One \uFFFD[2J) as olivia:\n" +
		"  https://github.com/o/r/pull/2, by alice (own, claude-\uFFFDopus-5)\n  Why: it only suits the tests\nTurn it down? [y/N] "; errOut != want {
		t.Fatalf("asked %q, want %q", errOut, want)
	}
	out, errOut, err = w.runIn("y\n", args("-task", "v1", "-why", " it only suits\nthe tests \n")...)
	if err != nil || !strings.Contains(errOut, "\n  Why: it only suits\n  the tests\nTurn it down?") {
		t.Fatalf("a yes: %v, asked %q", err, errOut)
	}
	if want := "Turned down. Task v1 goes back to the agents, and the next one reads why.\n" +
		"The desk doesn't close pull requests, and merging this one would still finish the task, so close it: https://github.com/o/r/pull/2\n"; out != want {
		t.Fatalf("said %q, want %q", out, want)
	}
	if c := w.lastCall(); c.tool != desk.ToolReject || c.who != "olivia" || c.in != (desk.RejectIn{Problem: "reviewed", Handin: "h2", Reason: "it only suits\nthe tests"}) {
		t.Fatalf("call %+v", c)
	}

	// With two that passed, the person says which. -yes doesn't ask.
	if out, errOut, err := w.run(args("-task", "v2", "-handin", "h5", "-why", "no", "-yes")...); err != nil || strings.Contains(errOut, "[y/N]") ||
		!strings.HasPrefix(out, "Turned down. Task v2 has 1 more hand-in that passed, so it still waits for a merge.\n") || !strings.HasSuffix(out, "pull/5\n") {
		t.Fatalf("one of two: %v %q, asked %q", err, out, errOut)
	}
	if in := w.lastCall().in.(desk.RejectIn); in.Handin != "h5" {
		t.Fatalf("turned down %+v", in)
	}
	// One that no longer merges can be wrong besides.
	if out, _, err := w.run(args("-task", "v5", "-why", "no", "-yes")...); err != nil ||
		!strings.HasPrefix(out, "Turned down. Task v5 was back with the agents already. The next one reads why, instead of starting from it.\n") || !strings.HasSuffix(out, "pull/12\n") {
		t.Fatalf("one in conflict: %v %q", err, out)
	}
	var got desk.TurnedDown
	if err := json.Unmarshal([]byte(w.must(args("-task", "v1", "-why", "no", "-yes", "-json")...)), &got); err != nil ||
		got.Handin != "h2" || got.By != "olivia" || got.Reason != "no" {
		t.Fatalf("as JSON %+v, %v", got, err)
	}
	if _, _, err := w.run(args("-task", "v1", "-why", "late", "-yes")...); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "turned down already") {
		t.Fatalf("the desk's refusal: %v", err)
	}
}

func TestDeskRejectRefuses(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia, agent := w.userToken("olivia"), w.file("agent", w.saved().AccessToken)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-task", "v1", "-why", "no"}, "-problem is required"},
		{[]string{"-problem", "reviewed", "-why", "no"}, "-task is required"},
		{[]string{"-problem", "reviewed", "-task", "v1", "-why", " \n"}, "say what is wrong with it, with -why"},
		{[]string{"-problem", "reviewed", "-task", "v1", "-why", "no", "more"}, `unexpected argument "more"`},
		{[]string{"-problem", "reviewed", "-task", "v1", "-why", "no", "-token-file", agent}, "only a person does this"},
		{[]string{"-problem", "reviewed", "-task", "v9", "-why", "no"}, "problem reviewed has no task v9"},
		{[]string{"-problem", "reviewed", "-task", "v3", "-why", "no"}, "task v3 is leased, so no hand-in of it waits for a merge"},
		{[]string{"-problem", "reviewed", "-task", "v5", "-handin", "h10", "-why", "no"}, "1 hand-in of task v5 passed, and none of them is h10:\n  h12  "},
		{[]string{"-problem", "reviewed", "-task", "v4", "-why", "no"}, "task v4 is merged, so no hand-in of it waits for a merge; to take merged work back, revert its pull request"},
		{[]string{"-problem", "reviewed", "-task", "v2", "-why", "no"}, "2 hand-ins of task v2 passed, and say which one with -handin:\n" +
			"  h4  https://github.com/o/r/pull/4, by alice (own, claude-\uFFFDopus-5)\n  h5  https://github.com/o/r/pull/5, by"},
		{[]string{"-problem", "reviewed", "-task", "v1", "-handin", "h0", "-why", "no"}, "1 hand-in of task v1 passed, and none of them is h0:\n  h2  "},
	} {
		// A later -token-file wins, so olivia's is only the default.
		_, _, err := w.run(append([]string{"reject", "-yes", "-token-file", olivia}, c.args...)...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("reject %q: %v, want %q", c.args, err, c.want)
		}
	}
	if n := w.callsTo(desk.ToolReject); n != 0 {
		t.Fatalf("%d calls to %s", n, desk.ToolReject)
	}
}
