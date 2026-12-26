package deskcli

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// Both commands say on stderr what went wrong, and exit with 3 where the answer is a no.
func TestExitCodes(t *testing.T) {
	type command func(args []string, stdin io.Reader, stdout, stderr io.Writer) int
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
		"no such command":         {Desk, []string{"sit"}, 1, `flyerbase desk: unknown command "sit": want ` + strings.Join(deskCommands(), ", ") + "; flyerbase desk help says what each does"},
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
