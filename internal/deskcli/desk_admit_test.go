package deskcli

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// waitingFor are the changes of the stand-in desk's problem newcomers, whose owner is
// olivia: the first two of approving wait for a look.
func waitingFor(who string, at time.Time) desk.Changes {
	out := approving("newcomers", who, at)
	out.Waiting, out.Changes, out.CanAdmit = out.Changes[:2], out.Changes[2:3], who == "olivia"
	for i := range out.Waiting {
		out.Waiting[i].OnBranch, out.Waiting[i].Needs = false, nil
	}
	out.Waiting[0].Hold, out.Waiting[1].Hold = &desk.Hold{Maker: "alice\x1b"}, &desk.Hold{Writers: []string{"bob", "carol"}}
	return out
}

func (w *deskWorld) admitTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolAdmit}, func(_ context.Context, req *mcp.CallToolRequest, in desk.AdmitIn) (*mcp.CallToolResult, desk.Admissions, error) {
		w.record(req, desk.ToolAdmit, in)
		out := desk.Admissions{Problem: in.Problem}
		for _, s := range in.Changes {
			out.Changes = append(out.Changes, desk.Admission{Task: "a" + strings.TrimPrefix(s.Handin, "h"), Handin: s.Handin})
		}
		return nil, out, nil
	})
}

// The owner reads whose change it is and what it does before it goes where everybody's
// agents start.
func TestDeskAdmit(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	looks := deskCall{desk.ToolChanges, "olivia", desk.ProblemIn{Problem: "newcomers"}}
	const (
		one = "\na1  One \uFFFD[2J\n  https://github.com/o/r/pull/1, by alice (own), passed 1h0m ago\n" +
			"  Not on beta: it waits for the problem's owner to look at it, since it is by the member alice\uFFFD.\n"
		two = "\na2  Two\n  https://github.com/o/r/pull/2, by alice (own), passed 1h0m ago\n" +
			"  Not on beta: it waits for the problem's owner to look at it, since it brings tests by bob and carol.\n"
	)
	w.sent()
	for _, c := range []struct {
		args       []string
		shows, yes string
		sends      []desk.Seen
	}{
		{[]string{"a1"}, "Let 1 change of problem newcomers on beta, as olivia. Everybody's agents then start from it and run it:\n" + one +
			"\nHave you read it, and does it go on beta? [y/N] ", "Let on: a1. It goes on beta once the repository's own checks pass with it.\n", []desk.Seen{{Handin: "h1", View: "view1"}}},
		{[]string{"a1", "a2", "a1"}, "Let 2 changes of problem newcomers on beta, as olivia. Everybody's agents then start from them and run them:\n" + one + two +
			"\nHave you read them, and does each go on beta? [y/N] ", "Let on: a1, a2. They go on beta once the repository's own checks pass with them.\n",
			[]desk.Seen{{Handin: "h1", View: "view1"}, {Handin: "h2", View: "view2"}}},
	} {
		args := append([]string{"admit", "-problem", "newcomers"}, c.args...)
		out, shown, err := w.runIn("n\n", args...)
		if err != nil || out != "Let nothing on.\n" || shown != c.shows {
			t.Fatalf("%v: %v, %q, and it showed\n%s\nwant\n%s", c.args, err, out, shown, c.shows)
		}
		if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks}) {
			t.Fatalf("%v: the desk got %+v", c.args, got)
		}
		if out, _, err = w.runIn("y\n", args...); err != nil || out != c.yes {
			t.Fatalf("%v: %v, %q, want %q", c.args, err, out, c.yes)
		}
		if got := w.sent(); !reflect.DeepEqual(got, []deskCall{looks, {desk.ToolAdmit, "olivia", desk.AdmitIn{Problem: "newcomers", Changes: c.sends}}}) {
			t.Fatalf("%v: the desk got %+v", c.args, got)
		}
	}
	for want, args := range map[string][]string{
		"-problem is required":                                {"a1"},
		"name the tasks whose changes you looked at":          {"-problem", "newcomers"},
		"no change for task a3 waits for a yes on problem ne": {"-problem", "newcomers", "a1", "a3"},
	} {
		if out, _, err := w.run(append([]string{"admit"}, args...)...); err == nil || !strings.HasPrefix(err.Error(), want) || out != "" {
			t.Errorf("%v: %q, %v; want %q", args, out, err, want)
		}
	}
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("bob")))
	if _, _, err := w.run("admit", "-problem", "newcomers", "-yes", "a1"); err == nil || !strings.HasPrefix(err.Error(), "only the owner of problem newcomers lets changes that wait on beta") {
		t.Errorf("somebody else: %v", err)
	}
	for _, c := range w.sent() {
		if c.tool == desk.ToolAdmit {
			t.Fatalf("after refusals the desk got %+v", c)
		}
	}
	out := w.must("changes", "-problem", "newcomers")
	if want := "\n2 more changes passed and wait for the problem's owner to look at them before they go on beta:\n" + one + two +
		"\nTo let one on, once you have read it: flyerbase desk admit -problem newcomers TASK\n"; !strings.Contains(out, want) || strings.Index(out, "\na3  Three") > strings.Index(out, want) {
		t.Errorf("changes prints\n%s\nwant in it\n%s", out, want)
	}
}

// What a change lets through comes before whose it is.
func TestChangeLinesOfAFault(t *testing.T) {
	c := desk.Change{Task: "a1", Title: "One", Pull: "https://github.com/o/r/pull/1", Hold: &desk.Hold{Maker: "alice",
		Fault: &desk.Fault{Agent: "client:codex:bob", Says: "Lets in: a guest\x1b.", Card: "c7"}}}
	got := strings.Join(changeLines(c, "beta", true, time.Now()), "\n")
	for _, want := range []string{"  Not on beta: client:codex:bob has shown that it lets something through: Lets in: a guest\uFFFD.\n", "  The test and what it saw: flyerbase desk card -card c7"} {
		if !strings.Contains(got, want) {
			t.Errorf("it shows\n%s\nwant %q", got, want)
		}
	}
}
