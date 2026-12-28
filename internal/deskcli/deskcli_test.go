package deskcli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/version"
)

// command is one of the two.
type command func(args []string, stdin io.Reader, stdout, stderr io.Writer) int

// mayBeTooOld ends what a command says when it meets something that it doesn't know.
var mayBeTooOld = "If that isn't a mistake, this flyerbase (" + version.String() + ") is too old to know it. " +
	"Get the newest one: go install github.com/ns-consult/flyerbase/cmd/flyerbase@latest\n"

// Both commands say on stderr what went wrong, and exit with 3 where the answer is a no.
func TestExitCodes(t *testing.T) {
	w := newDeskWorld(t)
	repo, spec := problemsFixture(t)
	const outside = "diff --git a/README b/README\nnew file mode 100644\n--- /dev/null\n+++ b/README\n@@ -0,0 +1 @@\n+Hello.\n"
	for name, c := range map[string]struct {
		run  command
		args []string
		code int
		says string // the last line on stderr
	}{
		"the desk answers":        {Desk, []string{"brief", "-problem", "pilot", "-task", "t1", "-guest", w.desk.URL}, 0, ""},
		"the desk refuses":        {Desk, []string{"brief", "-problem", "gone", "-task", "t1", "-guest", w.desk.URL}, 3, "flyerbase desk: the desk refused: not allowed: no problem gone"},
		"nothing to do there":     {Desk, nil, 1, "flyerbase desk: want a command: " + strings.Join(deskCommands(), ", ") + "; flyerbase desk help says what each does"},
		"a hand-in that is wrong": {Problems, []string{"check", "-spec", spec, "-repo", repo, "-patch", "-"}, 3, "flyerbase problems: the hand-in failed"},
		"nothing to do":           {Problems, nil, 1, "flyerbase problems: want a subcommand: check, add-tests, pin, spec-check, weak-spots, task or beta"},
	} {
		var out, errb bytes.Buffer
		code := c.run(c.args, strings.NewReader(outside), &out, &errb)
		lines := strings.Split(strings.TrimSuffix(errb.String(), "\n"), "\n")
		if last := lines[len(lines)-1]; code != c.code || last != c.says {
			t.Errorf("%s: it exits with %d and says %q, want %d and %q", name, code, last, c.code, c.says)
		}
	}
}

// Where no program can connect to another one on the same machine, a check that says no says
// that too: a test that starts a server of its own can't pass there.
func TestProblemsCodeWithoutLoopback(t *testing.T) {
	refused := func(string, string) (net.Listener, error) { return nil, errors.New("operation not permitted") }
	closed := func(network, address string) (net.Listener, error) { // one that takes no connection
		l, err := net.Listen(network, address)
		if err == nil {
			_ = l.Close()
		}
		return l, err
	}
	const says = "\nNothing here can connect to 127.0.0.1 ("
	for name, c := range map[string]struct {
		err    error
		listen listener
		code   int
		says   bool
	}{
		"it can't listen":                    {errHandInFailed, refused, 3, true},
		"it can't connect":                   {errNotLockable, closed, 3, true},
		"the tests refuse a right fix":       {errFixRefused, refused, 3, true},
		"it can do both":                     {errHandInFailed, net.Listen, 3, false},
		"the check couldn't be done":         {errors.New("no such file"), refused, 1, false},
		"it can't connect, and doesn't care": {nil, closed, 0, false},
	} {
		var errb bytes.Buffer
		if code := problemsCode(c.err, &errb, c.listen); code != c.code || strings.Contains(errb.String(), says) != c.says {
			t.Errorf("%s: it exits with %d and says %q", name, code, errb.String())
		}
	}
	var errb bytes.Buffer
	problemsCode(errHandInFailed, &errb, refused)
	if want := "flyerbase problems: the hand-in failed\nNothing here can connect to 127.0.0.1 (operation not permitted). A test that starts a server of\n" +
		"its own fails here for that alone, whatever the change is. The desk's checker lets it connect.\n"; errb.String() != want {
		t.Errorf("it says %q, want %q", errb.String(), want)
	}
}

// What this flyerbase doesn't know may be newer than it is, and then it says how to get the
// newest one. An agent that nobody watches would take that for a mistake in the task.
func TestMayBeTooOld(t *testing.T) {
	repo, spec := problemsFixture(t)
	file := func(name, text string) string {
		t.Helper()
		path := filepath.Join(filepath.Dir(spec), name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	b, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	task := string(b)
	later := file("later.yaml", strings.Replace(task, "\nspec:\n", "\nspec:\n  later: true\n", 1))
	runner := file("runner.yaml", strings.Replace(task, "\n  tests:\n", "\n  tests:\n    runner: later\n", 1))
	attack := file("attack.json", `{"fakes": [], "later": true}`)
	dir := filepath.Join(t.TempDir(), "problems", "app")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "problem.yaml"), []byte("apiVersion: flyerbase.dev/v1alpha1\nkind: Problem\nspec:\n  later: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		run  command
		args []string
		says string // the end of the line before
	}{
		"a task's field":         {Problems, []string{"check", "-spec", later, "-repo", repo, "-head", "HEAD"}, `: json: unknown field "later"`},
		"a task's, to put tests": {Problems, []string{"add-tests", "-spec", later, "-repo", repo}, `: json: unknown field "later"`},
		"what runs the tests":    {Problems, []string{"spec-check", "-spec", runner, "-repo", repo}, `spec.tests.runner "later": want go or node`},
		"a problem's field":      {Desk, []string{"open", "-problem", "app", "-repo", filepath.Dir(filepath.Dir(dir))}, `: json: unknown field "later"`},
		"an attack's field":      {Desk, []string{"attack", "-problem", "app", "-spec", "s", "-file", attack}, `attack.json: json: unknown field "later"`},
		"a command":              {Problems, []string{"judge"}, `flyerbase problems: unknown command "judge": want check, add-tests, pin, spec-check, weak-spots, task or beta`},
		"a command of the desk":  {Desk, []string{"sit"}, `flyerbase desk: unknown command "sit": want ` + strings.Join(deskCommands(), ", ") + "; flyerbase desk help says what each does"},
		"a flag":                 {Problems, []string{"check", "-later"}, "flyerbase problems: flag provided but not defined: -later"},
		"a flag of the desk":     {Desk, []string{"next", "-later"}, "flyerbase desk: flag provided but not defined: -later"},
	} {
		var out, errb bytes.Buffer
		code := c.run(c.args, nil, &out, &errb)
		if code != 1 || !strings.HasSuffix(errb.String(), c.says+"\n"+mayBeTooOld) {
			t.Errorf("%s: it exits with %d and says %q", name, code, errb.String())
		}
	}
	// The desk knows what is new, so what it doesn't know is a mistake.
	var errb bytes.Buffer
	exitCode("desk", fmt.Errorf(`%w: task spec task.yaml: json: unknown field "later"`, errDeskRefused), &errb)
	if strings.Contains(errb.String(), "too old") {
		t.Errorf("it says %q of what the desk doesn't know", errb.String())
	}
}
