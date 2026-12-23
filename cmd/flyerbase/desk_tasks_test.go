package main

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// statusTool gives a stand-in desk server desk_status.
func (w *deskWorld) statusTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolStatus}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ProblemIn) (*mcp.CallToolResult, desk.Status, error) {
		w.record(req, desk.ToolStatus, in)
		at := time.Date(2026, 12, 23, 12, 30, 0, 0, time.UTC)
		st := desk.Status{Problem: in.Problem, Title: "Flyerbase \x1b[2Jroadmap", Visibility: "public", MaxAttempts: 5,
			Counts: map[string]int{}, Tasks: []desk.TaskStatus{}, At: at}
		if in.Problem != "pilot" {
			return nil, st, nil
		}
		st.Tasks = []desk.TaskStatus{
			{Task: "t1", Title: "Add \x1b[31mdouble", Status: "open", State: desk.StateLeased, Area: "calc",
				Holder: &desk.Holder{Holder: "alice", Agent: "cc", Model: "claude-opus-5", Seat: desk.SeatOwn,
					Since: at.Add(-72 * time.Minute), Doing: "writing \x1b]0;owned\x07Double"},
				Attempts: []desk.Attempt{{Holder: "bob", Seat: desk.SeatPerson, Outcome: desk.ReasonGaveUp}}},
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
		`(?m)^Problem pilot \(Flyerbase \x{FFFD}\[2Jroadmap\): 1 waiting for a lock, 2 leased, 1 merged\. 1 needs a person\.$`,
		`(?m)^STATE +TASK +AREA +HOLDER +ATTEMPTS +TITLE$`,
		`(?m)^leased +t1 +calc +alice \(own\) +1 +Add \x{FFFD}\[31mdouble$`,
		`(?m)^waiting-for-lock +t2 +- +- +0 +Halve$`,
		`(?m)^leased +t3 +- +agent:house \(house\) +0 +Triple$`,
		`(?m)^merged +t4 +calc +- +0 +Square$`,
		`(?m)^Doing now:\n  t1  alice \(own, claude-opus-5\), for 1h12m: writing \x{FFFD}\]0;owned\x{FFFD}Double\n` +
			`  t3  agent:house \(house\), for under a minute: no word yet$`,
		`(?m)^Needs a person:\n  t2  no-spec: Nobody has drafted a spec for it yet\.\n      Draft its spec\.$`,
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
	if out := w.must("tasks", "-problem", "quiet"); out != "Problem quiet has no tasks yet.\n" {
		t.Fatalf("no tasks: %q", out)
	}
	if _, _, err := w.run("tasks"); err == nil || !strings.Contains(err.Error(), "-problem is required") {
		t.Fatalf("no problem: %v", err)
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
	st.NeedYou, st.Tasks[0].Attention, st.Tasks[1].Attention = 0, nil, nil
	if out := printed(st); !strings.HasPrefix(out, "Problem p (P): 2 open.\n") || strings.Contains(out, "Needs a person") {
		t.Fatalf("nothing needs a person:\n%s", out)
	}
}
