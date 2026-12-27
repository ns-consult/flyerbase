package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// closingTasks are the tasks of the stand-in desk's problem closing: an agent
// works on k1, the work of k2 is on the problem's branch, k3 is closed, nobody
// has begun with k4, and k5 is on the main branch.
func closingTasks() []desk.TaskStatus {
	at := func(id, verdict string) desk.Attempt {
		return desk.Attempt{Holder: "alice", Seat: desk.SeatOwn, Outcome: desk.ReasonDone, Handin: "h" + id, Patch: "https://github.com/o/r/pull/" + id + "\x1b", Verdict: verdict}
	}
	return []desk.TaskStatus{
		{Task: "k1", Title: "One \x1b[2J", Wants: "It says so.\n\x1b[2JTwice.", State: desk.StateLeased,
			Holder:   &desk.Holder{Holder: "alice", Agent: "client:claude-code:alice", Model: "claude-\x1bopus-5", Seat: desk.SeatOwn},
			Attempts: []desk.Attempt{{Holder: "bob", Seat: desk.SeatPerson, Outcome: desk.ReasonGaveUp}, at("1", "fail")}},
		{Task: "k2", Title: "Two", State: desk.StateMerged, Attempts: []desk.Attempt{at("2", "fail"), at("2", "pass"), at("3", "pass")}},
		{Task: "k3", Title: "Three", State: desk.StateClosed, Attempts: []desk.Attempt{at("4", "fail")}},
		{Task: "k4", Title: "Four", State: desk.StateNoLock},
		{Task: "k5", Title: "Five", State: desk.StateMerged, Released: &desk.Released{Commit: "5762dea0c1b2"}},
	}
}

// closeTool gives a stand-in desk server desk_close.
func (w *deskWorld) closeTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolClose}, func(_ context.Context, req *mcp.CallToolRequest, in desk.CloseIn) (*mcp.CallToolResult, desk.Closed, error) {
		w.record(req, desk.ToolClose, in)
		all := append(closingTasks(), splitTasks()...)
		ts := all[slices.IndexFunc(all, func(ts desk.TaskStatus) bool { return ts.Task == in.Task })]
		if ts.Released != nil {
			return nil, desk.Closed{}, fmt.Errorf("task %s is done, and %w", in.Task, desk.ErrOver)
		}
		out := desk.Closed{Problem: in.Problem, Task: in.Task, Status: "closed", Changed: in.Open == (ts.State == desk.StateClosed)}
		if in.Open {
			out.Status = "open"
		}
		switch in.Task {
		case "s0":
			out.Parts = []string{"s2", "s3\x1b", "s4", "s5"}
		case "s8":
			out.Parts = []string{"s9"}
		}
		return nil, out, nil
	})
}

// A person reads which task it is, who has to stop and what is left for them to
// do, and says yes or no.
func TestDeskClose(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	looks := deskCall{desk.ToolStatus, "olivia", desk.ProblemIn{Problem: "closing"}}
	w.sent()
	for _, c := range []struct {
		name      string
		args      []string
		shows     string
		no, yes   string
		wantsOpen bool
	}{
		{"one that an agent works on", []string{"-task", "k1"},
			"Close task k1 of problem closing as olivia:\n  One \uFFFD[2J\n\n  It says so.\n  \uFFFD[2JTwice.\n\n" +
				"alice (own, claude-\uFFFDopus-5) works on it, and has to stop.\n\n" +
				"The desk doesn't close pull requests, so this one is yours to close: https://github.com/o/r/pull/1\uFFFD\nClose it? [y/N] ",
			"Closed nothing.\n", "Closed task k1. Nobody gets it any more. To open it again, use -open.\n", false},
		{"one whose work is on the branch", []string{"-task", "k2"},
			"Close task k2 of problem closing as olivia:\n  Two\n\nIts work is on beta\uFFFD, and comes off when that is built next.\n\n" +
				"The desk doesn't close pull requests, so these are yours to close: https://github.com/o/r/pull/2\uFFFD, https://github.com/o/r/pull/3\uFFFD\nClose it? [y/N] ",
			"Closed nothing.\n", "Closed task k2. Nobody gets it any more. To open it again, use -open.\n", false},
		{"one that nobody has begun with", []string{"-task", "k4"},
			"Close task k4 of problem closing as olivia:\n  Four\nClose it? [y/N] ",
			"Closed nothing.\n", "Closed task k4. Nobody gets it any more. To open it again, use -open.\n", false},
		{"opening one again", []string{"-task", "k3", "-open"},
			"Open task k3 of problem closing as olivia:\n  Three\nOpen it? [y/N] ",
			"Opened nothing.\n", "Opened task k3. It goes on from where it stood.\n", true},
	} {
		args := append([]string{"close", "-problem", "closing"}, c.args...)
		for _, answer := range []string{"n\n", ""} {
			out, shown, err := w.runIn(answer, args...)
			if err != nil || out != c.no || shown != c.shows {
				t.Fatalf("%s, answered %q: %v, %q, and it showed\n%s\nwant\n%s", c.name, answer, err, out, shown, c.shows)
			}
			if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks}) {
				t.Fatalf("%s: the desk got %+v", c.name, got)
			}
		}
		does := deskCall{desk.ToolClose, "olivia", desk.CloseIn{Problem: "closing", Task: c.args[1], Open: c.wantsOpen}}
		for answer, more := range map[string][]string{"y\n": nil, "": {"-yes"}} {
			out, shown, err := w.runIn(answer, append(slices.Clone(args), more...)...)
			if err != nil || out != c.yes || strings.Contains(shown, "[y/N]") != (more == nil) {
				t.Fatalf("%s, %q %v: %v, %q, and it showed\n%s", c.name, answer, more, err, out, shown)
			}
			if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks, does}) {
				t.Fatalf("%s: the desk got %+v", c.name, got)
			}
		}
	}

	// There is nothing to ask about a task that is so already.
	for task, c := range map[string]struct {
		args []string
		want string
	}{
		"k3": {nil, "Task k3 is closed already.\n"},
		"k1": {[]string{"-open"}, "Task k1 is open already.\n"},
	} {
		if out, shown, err := w.runIn("", append([]string{"close", "-problem", "closing", "-task", task}, c.args...)...); err != nil || out != c.want || shown != "" {
			t.Errorf("%s: %v, %q, and it showed %q", task, err, out, shown)
		}
	}
	var got desk.Closed
	if out, _, err := w.run("close", "-problem", "closing", "-task", "k1", "-yes", "-json"); err != nil || json.Unmarshal([]byte(out), &got) != nil ||
		!reflect.DeepEqual(got, desk.Closed{Problem: "closing", Task: "k1", Status: "closed", Changed: true}) {
		t.Errorf("-json gave %q, %v", out, err)
	}
	if out, _, err := w.run("close", "-problem", "closing", "-task", "k5", "-yes"); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "its work is on the main branch") || out != "" {
		t.Errorf("one that is on the main branch: %q, %v", out, err)
	}
}

func TestDeskCloseMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia, agent := w.userToken("olivia"), w.file("agent", w.saved().AccessToken)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-task", "k1"}, "-problem is required"},
		{[]string{"-problem", "closing"}, "-task is required"},
		{[]string{"-problem", "closing", "-task", "k1", "k2"}, `unexpected argument "k2"`},
		{[]string{"-problem", "closing", "-task", "k1", "-token-file", agent}, "only a person does this"},
		{[]string{"-problem", "closing", "-task", "k9"}, "problem closing has no task k9"},
	} {
		// A later -token-file wins, so olivia's is only the default.
		if _, _, err := w.run(append([]string{"close", "-yes", "-token-file", olivia}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("close %q: %v, want %q", c.args, err, c.want)
		}
	}
	if n := w.callsTo(desk.ToolClose); n != 0 {
		t.Fatalf("%d calls to %s", n, desk.ToolClose)
	}
}

// A desk that takes the token for somebody else's doesn't offer the tools that
// are for people, and "unknown tool" wouldn't tell them why.
func TestDeskToolsForPeople(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.strangers = true
	olivia := w.userToken("olivia")
	for tool, args := range map[string][]string{
		desk.ToolClose:   {"close", "-problem", "closing", "-task", "k1"},
		desk.ToolMembers: {"members", "-problem", "closing"},
		desk.ToolReject:  {"reject", "-problem", "reviewed", "-task", "v1", "-why", "no"},
		desk.ToolApprove: {"approve", "-problem", "approving", "-take-back", "-all"},
	} {
		want := "the desk offers " + tool + " only to a person signed in as themselves, and took this token for someone else's"
		if out, _, err := w.run(append(args, "-yes", "-token-file", olivia)...); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%s: %q, %v; want %q", args[0], out, err, want)
		}
	}
}
