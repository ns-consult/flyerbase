package deskcli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// The spec of a pull request's task is the one that is locked on the desk, if the desk
// has one. If it hasn't, or doesn't answer, it is the repository's.
func TestProblemsTaskFromTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	repo := t.TempDir()
	// The repository has the tasks of these problems, each in an older version.
	for _, problem := range []string{"calc", "nospec", "gone"} {
		dir := filepath.Join(repo, "problems", problem, "fix-double")
		if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{"task.yaml": "# Older.\n" + cliSpecOf(problem), "tests/double_test.go": cliLockedTest} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	const (
		older = "problems/PROBLEM/fix-double/task.yaml\n"
		note  = "The desk has no spec for problems/PROBLEM/fix-double that this can check against: WHY. So this takes the one in the repository.\n"
	)
	for _, c := range []struct {
		name, problem string
		// down says how often the desk doesn't answer.
		down int
		// newer says that it is the desk's, older that it is the repository's, for
		// this reason, and neither that there is none, with this error.
		newer    bool
		why, err string
		waits    int
	}{
		{name: "the desk has it", problem: "calc", newer: true},
		{name: "only the desk has it", problem: "desk-only", newer: true},
		{name: "the desk restarts", problem: "calc", down: 2, newer: true, waits: 2},
		{name: "the desk is down", problem: "calc", down: 9, why: "connect to the desk at " + w.desk.URL + `/mcp: calling "initialize": rejected by transport: sending "initialize": Bad Gateway`, waits: 3},
		{name: "the desk doesn't know it", problem: "gone", why: "the desk refused: not allowed: no problem gone"},
		{name: "the desk sends none", problem: "nospec", why: "the desk sent no spec file to write"},
		{name: "nobody has it", problem: "gone-too", err: "no spec to check against: from the desk, the desk refused: not allowed: no problem gone-too; from the repository, open "},
		{name: "the desk has another problem's", problem: "mixed-up", err: `names problem "calc" and task "fix-double", but its directory says "mixed-up" and "fix-double"; from the repository, `},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "new")
			down, waits := c.down, 0
			w.down(down > 0)
			out, log, err := w.cli("Task: problems/"+c.problem+"/fix-double\n", func(d *deskCLI) error {
				d.sleep = func(_ context.Context, wait time.Duration) error {
					waits++
					down--
					w.down(down > 0)
					if wait != specAgain {
						t.Errorf("it waits %s", wait)
					}
					return nil
				}
				return d.pullTask([]string{"-repo", repo, "-guest", w.desk.URL, "-dir", dir})
			})
			if waits != c.waits {
				t.Errorf("it waited %d times, want %d", waits, c.waits)
			}
			switch {
			case c.err != "":
				if err == nil || !strings.Contains(err.Error(), c.err) || out != "" {
					t.Fatalf("%v, printed %q; want an error with %q", err, out, c.err)
				}
			case err != nil:
				t.Fatal(err)
			case c.newer:
				want := filepath.Join(dir, "problems", c.problem, "fix-double", "task.yaml")
				if out != want+"\n" || log != "" {
					t.Fatalf("printed %q and %q, want %q", out, log, want)
				}
				if b, err := os.ReadFile(want); err != nil || string(b) != cliSpecOf(c.problem) {
					t.Errorf("the spec is %q: %v", b, err)
				}
			default:
				fill := strings.NewReplacer("PROBLEM", c.problem, "WHY", c.why)
				if out != fill.Replace(older) || log != fill.Replace(note) {
					t.Errorf("printed %q and %q", out, log)
				}
			}
			var asked []deskCall
			if c.waits < specTries-1 {
				asked = []deskCall{{desk.ToolBrief, "", desk.TaskIn{Problem: c.problem, Task: "fix-double", Files: true}}}
			}
			if sent := w.sent(); !slices.Equal(sent, asked) {
				t.Errorf("it asks the desk for %+v", sent)
			}
		})
	}
}
