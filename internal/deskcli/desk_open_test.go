package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// openTool gives a stand-in desk server desk_open. A problem named taken is
// someone else's, the ones named changed are open with another title and
// budget, the ones named renews with a budget that renews another way, and the
// ones named same are up to date.
func (w *deskWorld) openTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolOpen}, func(_ context.Context, req *mcp.CallToolRequest, in desk.OpenIn) (*mcp.CallToolResult, desk.Opened, error) {
		w.record(req, desk.ToolOpen, in)
		p, err := problems.ParseProblem(problems.ProblemFile, []byte(in.File))
		if err != nil {
			return nil, desk.Opened{}, err
		}
		out := desk.Opened{Problem: p.Metadata.Name, Title: p.Spec.Title, Checked: in.Check}
		switch p.Metadata.Name {
		case "taken":
			return nil, desk.Opened{}, fmt.Errorf("%w: the name taken is taken by a problem that someone else owns", desk.ErrNotAllowed)
		case "changed":
			out.Changed = []string{"title", "budget"}
		case "renews":
			out.Changed = []string{"budgetPer"}
		case "counts":
			out.Changed = []string{"budgetCounts"}
		case "closes":
			out.Changed = []string{"closeGaps"}
		case "holds":
			out.Changed = []string{"holdMembers"}
		case "grouped":
			out.Changed = []string{"epics"}
		case "same":
		default:
			out.New = true
		}
		return nil, out, nil
	})
}

func problemYAML(name, spec string) string {
	return "apiVersion: flyerbase.dev/v1alpha1\nkind: Problem\nmetadata:\n  name: " + name + "\nspec:\n  title: The roadmap\n" + spec
}

// problemRepo is a repository with one problem file.
func problemRepo(t *testing.T, name, file string) string {
	t.Helper()
	repo := t.TempDir()
	dir := filepath.Join(repo, "problems", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "problem.yaml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestDeskOpen(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("bob")))
	full := problemYAML("roadmap", `  description: |
    What is left to build,
    tests first.
  repository: https://github.com/acme/app
  branch: beta
  visibility: public
  houseAgents: [planner, lock-assistant]
  maxLeases: 3
  maxAttempts: 4
  budget: 2000000
  lockAfterAttacks: 2
`)
	repo := problemRepo(t, "roadmap", full)
	checked := deskCall{desk.ToolOpen, "bob", desk.OpenIn{File: full, Check: true}}
	opened := deskCall{desk.ToolOpen, "bob", desk.OpenIn{File: full}}
	calls := func() []deskCall {
		w.mu.Lock()
		defer w.mu.Unlock()
		c := w.calls
		w.calls = nil
		return c
	}

	// It shows what it opens, asks, and takes no for an answer.
	for _, answer := range []string{"n\n", "", "\n"} {
		out, shown, err := w.runIn(answer, "open", "-problem", "roadmap", "-repo", repo)
		if err != nil || out != "Changed nothing.\n" {
			t.Fatalf("answered %q: %q, %v", answer, out, err)
		}
		want := "Open problem roadmap as bob, on " + w.saved().Desk + ":\n" +
			"  title          The roadmap\n" +
			"  description    What is left to build, tests first.\n" +
			"  repository     https://github.com/acme/app\n" +
			"  branch         beta: what passes collects there by itself, and goes to the main branch only when a person releases it\n" +
			"  visibility     public: anyone reads it, signed in or not\n" +
			"  house agents   planner, lock-assistant\n" +
			"  tasks at once  3 for each person\n" +
			"  attempts       4 on each locked spec\n" +
			"  budget         2,000,000 tokens for all the work on it\n" +
			"  locks          no person has to lock a task's tests: the problem's rules do, once an attack finds nothing that gets past them, or after 2 attacks at the latest\n" +
			"You will own it, and you will be the only person who can lock its specs. Its repository never changes.\nGo ahead? [y/N] "
		if shown != want {
			t.Fatalf("it showed\n%s\nwant\n%s", shown, want)
		}
		if c := calls(); !reflect.DeepEqual(c, []deskCall{checked}) {
			t.Fatalf("the desk got %+v", c)
		}
	}
	out, _, err := w.runIn("y\n", "open", "-problem", "roadmap", "-repo", repo)
	if err != nil || out != "Opened problem roadmap. You own it, and you can lock its specs. Its tasks come next: flyerbase desk publish.\n" {
		t.Fatalf("opened: %q, %v", out, err)
	}
	if c := calls(); !reflect.DeepEqual(c, []deskCall{checked, opened}) {
		t.Fatalf("the desk got %+v", c)
	}

	// What a file leaves out is shown as what the desk makes of it, and
	// here is the repository by default.
	t.Chdir(problemRepo(t, "small", problemYAML("small", "")))
	_, shown, err := w.run("open", "-problem", "small", "-yes")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"  description    none\n", "  repository     none\n",
		"  branch         none: a person merges each pull request that passes into the main branch\n", "  visibility     its members read it\n", "  house agents   none\n",
		"  tasks at once  5 for each person\n", "  attempts       5 on each locked spec\n", "  budget         no limit on the tokens that the work on it takes\n",
		"  locks          a person locks each task's tests\n"} {
		if !strings.Contains(shown, line) {
			t.Errorf("it showed\n%s\nwithout %q", shown, line)
		}
	}
	if strings.Contains(shown, "Go ahead?") || len(calls()) != 2 {
		t.Errorf("with -yes it showed\n%s", shown)
	}
}

// A problem that is open already changes only where its file does.
func TestDeskOpenAgain(t *testing.T) {
	w := newDeskWorld(t)
	token := w.userToken("bob")
	args := func(name string, more ...string) []string {
		return append([]string{"open", "-problem", name, "-repo", problemRepo(t, name, problemYAML(name, "  budget: 5\n")), "-token-file", token, "-desk", w.desk.URL}, more...)
	}
	out, shown, err := w.runIn("yes\n", args("changed")...)
	if err != nil || out != "Changed problem changed: title, budget.\n" {
		t.Fatalf("changed: %q, %v", out, err)
	}
	if want := "Change problem changed as bob, on " + w.desk.URL + "/mcp:\n  title   The roadmap\n  budget  5 tokens for all the work on it\n" +
		"The rest stays as it is, its members and lockers too.\nGo ahead? [y/N] "; shown != want {
		t.Fatalf("it showed\n%s\nwant\n%s", shown, want)
	}
	if n := w.callsTo(desk.ToolOpen); n != 2 {
		t.Fatalf("the desk got %d calls, want a check and the change", n)
	}
	out, shown, err = w.run(args("same")...)
	if err != nil || out != "Problem same is open and up to date with its file.\n" || shown != "" {
		t.Fatalf("up to date: %q, %q, %v", out, shown, err)
	}
	if n := w.callsTo(desk.ToolOpen); n != 3 {
		t.Fatalf("the desk got %d calls, want one more", n)
	}
	var o desk.Opened
	if err := json.Unmarshal([]byte(w.must(args("changed", "-json", "-yes")...)), &o); err != nil || !reflect.DeepEqual(o, desk.Opened{Problem: "changed", Title: "The roadmap", Changed: []string{"title", "budget"}}) {
		t.Fatalf("as JSON %+v, %v", o, err)
	}
	out, shown, err = w.run("open", "-problem", "renews", "-repo", problemRepo(t, "renews", problemYAML("renews", "  budget: 5000\n  budgetPer: week\n")), "-token-file", token, "-desk", w.desk.URL, "-yes")
	if err != nil || out != "Changed problem renews: budgetPer.\n" || !strings.Contains(shown, "/mcp:\n  budget  5,000 tokens for the work on it in any 7 days\nThe rest stays") {
		t.Fatalf("a budget that renews now: %q, %v, and it showed\n%s", out, err, shown)
	}
	out, shown, err = w.run("open", "-problem", "counts", "-repo", problemRepo(t, "counts", problemYAML("counts", "  budget: 5000\n  budgetCounts: owner\n")), "-token-file", token, "-desk", w.desk.URL, "-yes")
	if err != nil || out != "Changed problem counts: budgetCounts.\n" || !strings.Contains(shown, "/mcp:\n  budget  5,000 tokens for all the work on it, counting only yours, your agents' and the house agents'\nThe rest stays") {
		t.Fatalf("a budget that counts the owner's side: %q, %v, and it showed\n%s", out, err, shown)
	}
	out, shown, err = w.run("open", "-problem", "closes", "-repo", problemRepo(t, "closes", problemYAML("closes", "  lockAfterAttacks: 1\n  closeGaps: true\n")), "-token-file", token, "-desk", w.desk.URL, "-yes")
	if err != nil || out != "Changed problem closes: closeGaps.\n" || !strings.Contains(shown, "/mcp:\n  locks  no person has to lock a task's tests: the problem's rules do, once an attack finds nothing that gets past them, "+
		"or after 1 attack the version that follows, which nobody attacks\nThe rest stays") {
		t.Fatalf("gaps that are closed now: %q, %v, and it showed\n%s", out, err, shown)
	}
	out, shown, err = w.run("open", "-problem", "holds", "-repo", problemRepo(t, "holds", problemYAML("holds", "  repository: https://github.com/acme/app\n  branch: beta\n  holdMembers: true\n")), "-token-file", token, "-desk", w.desk.URL, "-yes")
	if err != nil || out != "Changed problem holds: holdMembers.\n" || !strings.Contains(shown, "/mcp:\n  branch  beta: what passes collects there by itself, and goes to the main branch only when a person releases it. "+
		"What members did waits for your yes before it goes there\nThe rest stays") {
		t.Fatalf("members' changes that wait now: %q, %v, and it showed\n%s", out, err, shown)
	}
	out, shown, err = w.run("open", "-problem", "grouped", "-repo", problemRepo(t, "grouped", problemYAML("grouped", "  epics:\n  - {name: e1, title: From the terminal, tasks: [a]}\n  - {name: e2, title: Later on}\n")), "-token-file", token, "-desk", w.desk.URL, "-yes")
	if err != nil || out != "Changed problem grouped: epics.\n" || !strings.Contains(shown, "/mcp:\n  epics  From the terminal (1 task), Later on (0 tasks)\nThe rest stays") {
		t.Fatalf("tasks under epics: %q, %v, and it showed\n%s", out, err, shown)
	}
	if _, _, err := w.run(args("taken", "-yes")...); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "someone else owns") {
		t.Fatalf("someone else's: %v", err)
	}
}

func TestDeskOpenMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	agent := w.file("agent.token", w.saved().AccessToken)
	repo := problemRepo(t, "roadmap", problemYAML("roadmap", ""))
	bob := w.userToken("bob")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-repo", repo}, "-problem is required"},
		{[]string{"-problem", "roadmap", "-repo", repo, "more"}, `unexpected argument "more"`},
		{[]string{"-problem", "none", "-repo", repo, "-token-file", bob}, "no such file"},
		{[]string{"-problem", "bad", "-repo", problemRepo(t, "bad", problemYAML("bad", "  budget: 0\n")), "-token-file", bob}, "spec.budget is 0"},
		{[]string{"-problem", "roadmap", "-repo", repo}, "where open asks before it acts"},
		{[]string{"-problem", "roadmap", "-repo", repo, "-token-file", agent, "-yes"}, "only a person does this"},
		{[]string{"-problem", "roadmap", "-repo", repo, "-token-file", bob, "-desk", "http://desk.example.com"}, "want https"},
	} {
		if out, _, err := w.run(append([]string{"open"}, c.args...)...); err == nil || !strings.Contains(err.Error(), c.want) || out != "" {
			t.Errorf("open %q: %q, %v, want an error saying %q", c.args, out, err, c.want)
		}
	}
	if n := w.callCount(); n != 0 {
		t.Errorf("mistakes reached the desk %d times", n)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
