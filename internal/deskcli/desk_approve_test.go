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
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// approving are the changes of the stand-in desk's problem approving, whose owner is
// olivia, and of moving and manual. a1 waits for the owner's yes, a2 does and doesn't
// merge without a1, a3 is approved, and a4 is too but waits for a2. On manual a person
// merges a pull request instead.
func approving(problem, who string, at time.Time) desk.Changes {
	yes := &desk.Approved{By: "olivia\x1b", At: at.Add(-5 * time.Minute)}
	change := func(n, title string, yes *desk.Approved, needs, waits []string) desk.Change {
		return desk.Change{Task: "a" + n, Title: title, Handin: "h" + n, Pull: "https://github.com/o/r/pull/" + n, PassedAt: at.Add(-time.Hour),
			By: desk.Maker{Holder: "alice", Seat: desk.SeatOwn}, OnBranch: true, Needs: needs, View: "view" + n, Approved: yes, Waits: waits}
	}
	out := desk.Changes{Problem: problem, Title: "Approving", Branch: "beta", Releases: true, CanApprove: who == "olivia", At: at, Request: "https://github.com/o/r/compare/beta-release",
		Changes: []desk.Change{change("1", "One \x1b[2J", nil, nil, nil), change("2", "Two", nil, []string{"a1"}, nil),
			change("3", "Three", yes, nil, nil), change("4", "Four", yes, []string{"a2", "a3"}, []string{"a2\x1b"})}}
	switch problem {
	case "manual":
		out.Releases, out.CanApprove = false, false
	case "holding":
		out.Changes[2].Held, out.Changes[3].Held = "Without the rest\x1b this fails: Go tests.", "It doesn't merge without the rest."
	case "back":
		out.Changes = out.Changes[1:3]
		out.Changes[0].TakenBack = &desk.TakenBack{Commit: "5762dea0c1b2c3d4", At: at.Add(-2 * time.Hour), Reason: "The total\x1b\nwas wrong."}
		out.Changes[1].TakenBack = &desk.TakenBack{Commit: "c0de", At: at.Add(-3 * time.Hour)}
	}
	return out
}

// approveTool gives a stand-in desk server desk_approve. On moving there is always
// something new to see on a change.
func (w *deskWorld) approveTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolApprove}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ApproveIn) (*mcp.CallToolResult, desk.Approvals, error) {
		who := w.record(req, desk.ToolApprove, in)
		at := time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)
		out := desk.Approvals{Problem: in.Problem, Changes: []desk.Approval{}}
		for _, c := range approving(in.Problem, who, at).Changes {
			i := slices.IndexFunc(in.Changes, func(s desk.Seen) bool { return s.Handin == c.Handin })
			switch {
			case i < 0 && (!in.TakeBack || len(c.Waits) == 0):
				continue
			case i >= 0 && in.Problem == "moving":
				return nil, desk.Approvals{}, fmt.Errorf("there is something new to see on the change for task %s", c.Task)
			case i >= 0 && in.TakeBack:
				c.Approved = nil
			case i >= 0:
				c.Approved = &desk.Approved{By: who, At: at}
			}
			out.Changes = append(out.Changes, desk.Approval{Task: c.Task, Handin: c.Handin, Approved: c.Approved, Waits: c.Waits})
		}
		return nil, out, nil
	})
}

// The owner of a problem reads what the changes do and what is known against them,
// and says yes or no to them, or takes back what they said.
func TestDeskApprove(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	looks := deskCall{desk.ToolChanges, "olivia", desk.ProblemIn{Problem: "approving"}}
	const (
		one = "\na1  One \uFFFD[2J\n  https://github.com/o/r/pull/1, by alice (own), passed 1h0m ago\n"
		two = "\na2  Two\n  https://github.com/o/r/pull/2, by alice (own), passed 1h0m ago\n  Can't go without: a1.\n"
	)
	w.sent()
	for _, c := range []struct {
		name    string
		args    []string
		shows   string
		no, yes string
		back    bool
		sends   []desk.Seen
	}{
		{"one", []string{"a1"},
			"Approve 1 change of problem approving for the main branch, as olivia:\n" + one + "\nApprove it? [y/N] ",
			"Approved nothing.\n", "Approved: a1. It goes to the main branch by itself, once the repository's own checks pass with it.\n",
			false, []desk.Seen{{Handin: "h1", View: "view1"}}},
		{"two, and one that is approved already", []string{"a2", "a3", "a1", "a2"},
			"Approve 2 changes of problem approving for the main branch, as olivia:\n" + one + two + "\nApprove them? [y/N] ",
			"Approved nothing.\n", "Approved: a1, a2. They go to the main branch by themselves, once the repository's own checks pass with exactly these.\n",
			false, []desk.Seen{{Handin: "h1", View: "view1"}, {Handin: "h2", View: "view2"}}},
		{"all that wait for it", []string{"-all"},
			"Approve 2 changes of problem approving for the main branch, as olivia:\n" + one + two + "\nApprove them? [y/N] ",
			"Approved nothing.\n", "Approved: a1, a2. They go to the main branch by themselves, once the repository's own checks pass with exactly these.\n",
			false, []desk.Seen{{Handin: "h1", View: "view1"}, {Handin: "h2", View: "view2"}}},
		{"taking one back", []string{"-take-back", "a3", "a1"},
			"Take back your approval of 1 change of problem approving, as olivia:\n  a3  Three\nTake it back? [y/N] ",
			"Took nothing back.\n", "Taken back: a3. It stays off the main branch until you approve it again, unless a release has just taken it.\n" +
				"Approved, but waiting: a4. It doesn't merge without a2\uFFFD, which doesn't go out yet.\n",
			true, []desk.Seen{{Handin: "h3", View: "view3"}}},
		{"taking back one that needs another", []string{"-take-back", "a4"},
			"Take back your approval of 1 change of problem approving, as olivia:\n  a4  Four\nTake it back? [y/N] ",
			"Took nothing back.\n", "Taken back: a4. It stays off the main branch until you approve it again, unless a release has just taken it.\n",
			true, []desk.Seen{{Handin: "h4", View: "view4"}}},
		{"taking all back", []string{"-take-back", "-all"},
			"Take back your approval of 2 changes of problem approving, as olivia:\n  a3  Three\n  a4  Four\nTake them back? [y/N] ",
			"Took nothing back.\n", "Taken back: a3, a4. They stay off the main branch until you approve them again, unless a release has just taken them.\n",
			true, []desk.Seen{{Handin: "h3", View: "view3"}, {Handin: "h4", View: "view4"}}},
	} {
		args := append([]string{"approve", "-problem", "approving"}, c.args...)
		for _, answer := range []string{"n\n", ""} {
			out, shown, err := w.runIn(answer, args...)
			if err != nil || out != c.no || shown != c.shows {
				t.Fatalf("%s, answered %q: %v, %q, and it showed\n%s\nwant\n%s", c.name, answer, err, out, shown, c.shows)
			}
			if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks}) {
				t.Fatalf("%s: the desk got %+v", c.name, got)
			}
		}
		does := deskCall{desk.ToolApprove, "olivia", desk.ApproveIn{Problem: "approving", Changes: c.sends, TakeBack: c.back}}
		for answer, more := range map[string][]string{"y\n": nil, "": {"-yes"}} {
			args := append([]string{"approve", "-problem", "approving"}, append(more, c.args...)...) // flags come first
			out, shown, err := w.runIn(answer, args...)
			if err != nil || out != c.yes || strings.Contains(shown, "[y/N]") != (more == nil) {
				t.Fatalf("%s, %q %v: %v, %q, want %q, and it showed\n%s", c.name, answer, more, err, out, c.yes, shown)
			}
			if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks, does}) {
				t.Fatalf("%s: the desk got %+v", c.name, got)
			}
		}
	}

	// There is nothing to ask where nothing changes.
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-problem", "approving", "a4", "a3"}, "Approved already: a3, a4.\n"},
		{[]string{"-problem", "approving", "-take-back", "a2"}, "Not approved anyway: a2.\n"},
		{[]string{"-problem", "idle"}, "Nothing to approve: no change of problem idle waits for that.\n"},
		{[]string{"-problem", "idle", "-all"}, "Nothing to approve: no change of problem idle waits for that.\n"},
		{[]string{"-problem", "idle", "-take-back"}, "Nothing to take back: no change of problem idle is approved.\n"},
		{[]string{"-problem", "idle", "-json"}, "{\n  \"problem\": \"idle\",\n  \"changes\": []\n}\n"},
	} {
		if out, shown, err := w.runIn("", append([]string{"approve"}, c.args...)...); err != nil || out != c.want || shown != "" {
			t.Errorf("approve %q: %v, %q, and it showed %q; want %q", c.args, err, out, shown, c.want)
		}
	}
	var got desk.Approvals
	if err := json.Unmarshal([]byte(w.must("approve", "-problem", "approving", "-yes", "-json", "a1")), &got); err != nil ||
		len(got.Changes) != 1 || got.Changes[0].Task != "a1" || got.Changes[0].Approved == nil || got.Changes[0].Approved.By != "olivia" {
		t.Fatalf("as JSON %+v, %v", got, err)
	}
	// On manual the job doesn't release any more, and a yes from before can be taken back.
	if out, want := w.must("approve", "-problem", "manual", "-yes", "-take-back", "a4", "a3"), "Taken back: a3, a4. They stay off the main branch until "+
		"you approve them again, unless a release has just taken them.\n"; out != want {
		t.Fatalf("taken back without a job that releases it: %q, want %q", out, want)
	}
	if out, _, err := w.run("approve", "-problem", "moving", "-yes", "-all"); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "something new to see on the change for task a1") || out != "" {
		t.Fatalf("the desk's refusal: %q, %v", out, err)
	}
}

// What the desk would refuse, the command says before it asks or sends anything.
func TestDeskApproveMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia, agent := w.userToken("olivia"), w.file("agent", w.saved().AccessToken)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-all"}, "-problem is required"},
		{[]string{"-problem", "approving", "-all", "a1"}, "name the tasks, or pass -all for every one, but not both"},
		{[]string{"-problem", "approving"}, "name the tasks whose changes you mean, or pass -all for every one:\n  a1  One \uFFFD[2J\n  a2  Two"},
		{[]string{"-problem", "approving", "-take-back"}, "name the tasks whose changes you mean, or pass -all for every one:\n  a3  Three\n  a4  Four"},
		{[]string{"-problem", "approving", "a1", "a9\x1b"}, "no change for task a9\uFFFD waits for a release on problem approving"},
		{[]string{"-problem", "approving", "a2"}, "the change for task a2 doesn't merge without a1, which you haven't approved: name that one too, or neither"},
		{[]string{"-problem", "approving", "-token-file", agent, "-all"}, "that is a token for agent, and only a person does this: it takes your own Flyerbase token, not your agent's"},
		{[]string{"-problem", "approving", "-token-file", w.userToken("bob"), "-all"}, "only the owner of problem approving approves its releases, and this token is for somebody else"},
		{[]string{"-problem", "reviewed", "-all"}, "problem reviewed names no branch for its finished work, so each change goes to the main branch when a person merges its pull request"},
		{[]string{"-problem", "reviewed", "-take-back", "-all"}, "problem reviewed names no branch for its finished work, so each change goes to the main branch when a person merges its pull request"},
		{[]string{"-problem", "late", "-all"}, "nothing in the repository takes what you approve on problem late to the main branch: the job that keeps beta up to date isn't told to."},
		{[]string{"-problem", "manual", "a1"}, "nothing in the repository takes what you approve on problem manual to the main branch: the job that keeps beta up to date isn't told to. " +
			"To release what is on beta, open this pull request, or merge it if it is open: https://github.com/o/r/compare/beta-release"},
	} {
		// A later -token-file wins, so olivia's is only the default.
		out, shown, err := w.run(append([]string{"approve", "-yes", "-token-file", olivia}, c.args...)...)
		if err == nil || err.Error() != c.want || out != "" || shown != "" {
			t.Errorf("approve %q: %v, %q, %q; want %q", c.args, err, out, shown, c.want)
		}
	}
	if n := w.callsTo(desk.ToolApprove); n != 0 {
		t.Fatalf("%d calls to %s", n, desk.ToolApprove)
	}
}

// changes says what the owner has approved, and how they approve the rest.
func TestDeskChangesApproved(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	_, out, _ := strings.Cut(w.must("changes", "-problem", "approving"), "\n\na3  ")
	want := "Three\n  https://github.com/o/r/pull/3, by alice (own), passed 1h0m ago\n" +
		"  Approved by olivia\uFFFD 5m ago, so it goes to the main branch by itself.\n" +
		"\na4  Four\n  https://github.com/o/r/pull/4, by alice (own), passed 1h0m ago\n  Can't go without: a2, a3.\n" +
		"  Approved by olivia\uFFFD 5m ago, but it waits for a2\uFFFD, which doesn't go out yet.\n" +
		"\nWhat the problem's owner approves goes to the main branch by itself:\nflyerbase desk approve -problem approving -all\n"
	if out != want {
		t.Errorf("printed\n%s\nwant\n%s", out, want)
	}
	// The job can't release a3 yet, and a4 waits for another anyway.
	held := strings.Replace(want, "so it goes to the main branch by itself.\n", "but it doesn't go out yet. Without the rest\uFFFD this fails: Go tests.\n", 1)
	held = strings.Replace(held, "-problem approving", "-problem holding", 1)
	if _, out, _ := strings.Cut(w.must("changes", "-problem", "holding"), "\n\na3  "); out != held {
		t.Errorf("with one held back it prints\n%s\nwant\n%s", out, held)
	}
	// The main branch had both, and took them back. One is approved again.
	_, back, _ := strings.Cut(w.must("changes", "-problem", "back"), "\n\na2  ")
	if want := "Two\n  https://github.com/o/r/pull/2, by alice (own), passed 1h0m ago\n  Can't go without: a1.\n" +
		"  The main branch had it with others, and commit 5762dea0c1b2 took them back 2h0m ago: The total\uFFFD\n  was wrong.\n" +
		"\na3  Three\n  https://github.com/o/r/pull/3, by alice (own), passed 1h0m ago\n" +
		"  The main branch had it with others, and commit c0de took them back 3h0m ago, and doesn't say why.\n" +
		"  Approved by olivia\uFFFD 5m ago, so it goes to the main branch by itself.\n" +
		"\nWhat the problem's owner approves goes to the main branch by itself:\nflyerbase desk approve -problem back -all\n"; back != want {
		t.Errorf("with two that were taken back it prints\n%s\nwant\n%s", back, want)
	}
	if out := w.must("changes", "-problem", "done"); strings.Contains(out, "To release") || strings.Contains(out, "desk approve") {
		t.Errorf("with all of them approved it prints\n%s", out)
	}
	if out := w.must("changes", "-problem", "manual"); !strings.HasSuffix(out, "\nTo release what is on beta, open this pull request, or merge it if it is open:\nhttps://github.com/o/r/compare/beta-release\n") {
		t.Errorf("without a job that releases it prints\n%s", out)
	}
}
