package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	jwt "github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Every command join.txt names runs, in its order, against the CLI and a
// stand-in desk, with its placeholders filled in, so the text can't drift
// from the CLI: an agent that follows it signs in, takes a task, checks
// its fix locally with the files next -dir wrote, and hands in.
func TestJoinTextCommands(t *testing.T) {
	w := newDeskWorld(t)
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	module, _, _ := strings.Cut(strings.TrimPrefix(string(mod), "module "), "\n")
	text, err := desk.JoinText(desk.JoinConfig{Desk: w.desk.URL, Auth: w.auth.URL, Lease: desk.DefaultLease, MaxHold: desk.DefaultMaxHold})
	if err != nil {
		t.Fatal(err)
	}

	// The problem's repository, cloned, with the agent's fix in it.
	repo, _ := problemsFixture(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("remote", "add", "origin", repo)
	git("fetch", "-q", "origin")
	if err := os.WriteFile(filepath.Join(repo, "calc", "calc.go"), []byte("package calc\n\nfunc Double(n int) int { return 2 * n }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	tok, _, err := w.issuer.Mint(auth.Claims{Claims: jwt.Claims{Subject: "bob"}, Kind: auth.KindUser})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "t1")
	fill := strings.NewReplacer("<your model>", "claude-opus-5-5", "<problem>", "pilot", "<task>", "t1", "<new directory>", dir,
		"<what you are doing now>", "doubling it", "<pull request URL>", "https://github.com/acme/app/pull/7",
		"<reason>", desk.WhyTooBig, "<what you found>", "it needs a parser first", "<tokens>", "1200")

	// The lease is there until the agent hands the task in.
	w.beat = func(int) (desk.Lease, error) {
		if w.count(desk.ToolHandin) > 0 {
			return desk.Lease{}, errors.New("not the holder: nobody holds task t1")
		}
		return desk.Lease{ExpiresAt: w.clock().Add(desk.DefaultLease), HoldEndsAt: w.clock().Add(desk.DefaultMaxHold)}, nil
	}
	var keeps *seat

	// A line indented two spaces after a blank line is a command, or the
	// line a pull request carries; indented lines under a list item are
	// the item's.
	var ran []string
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		line, ok := strings.CutPrefix(line, "  ")
		if !ok || i == 0 || lines[i-1] != "" {
			continue
		}
		line = fill.Replace(line)
		if strings.ContainsAny(line, "<>{}") {
			t.Fatalf("join.txt line %q has a placeholder the test doesn't fill", line)
		}
		args := words(t, line)
		switch {
		case args[0] == "Task:":
			// The line a hand-in's pull request carries, as the checker reads it.
			if got, err := problems.TaskFromBody("Body text.\n\n" + line + "\n"); err != nil || got != "problems/pilot/t1" {
				t.Fatalf("the task line %q reads as %q, %v", line, got, err)
			}
			continue
		case args[0] == "go":
			if line != "go install "+module+"/cmd/flyerbase@latest" {
				t.Fatalf("join.txt installs %q, not this CLI", line)
			}
			continue
		case args[0] != "flyerbase" || len(args) < 3:
			t.Fatalf("join.txt names %q, which the test doesn't run", line)
		}
		var out, errOut bytes.Buffer
		switch args[1] {
		case "desk":
			if slices.Contains(args, "-keep") { // in the background, as the text says
				keeps = w.seat(args[2:]...)
				keeps.rest()
				break
			}
			if slices.Contains(args, "-dir") {
				// The agent makes a new directory for each task or spec.
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
			stdin := ""
			if args[2] == "login" {
				stdin = tok // the person pastes it into their own terminal
			}
			o, e, err := w.runIn(stdin, args[2:]...)
			out.WriteString(o)
			errOut.WriteString(e)
			if err != nil {
				t.Fatalf("%s: %v\n%s", line, err, errOut.String())
			}
		case "problems":
			if err := problemsCmd(args[2:], nil, &out, &errOut); err != nil {
				t.Fatalf("%s: %v\n%s", line, err, errOut.String())
			}
			if args[2] == "add-tests" {
				// The agent commits its fix with the tests, as the text says.
				git("add", "-A")
				git("commit", "-q", "-m", "Double doubles")
				break
			}
			var v problems.Verdict
			if err := json.Unmarshal(out.Bytes(), &v); err != nil || !v.Passed {
				t.Fatalf("%s: the fix didn't pass: %+v, %v\n%s", line, v, err, errOut.String())
			}
		default:
			t.Fatalf("join.txt names %q, which the test doesn't run", line)
		}
		cmd := strings.Join(args[:3], " ")
		for _, f := range []string{"-keep", "-wait"} { // which make it another step
			if slices.Contains(args, f) {
				cmd += " " + f
			}
		}
		ran = append(ran, cmd)
	}

	want := []string{"flyerbase desk help", "flyerbase desk login", "flyerbase desk status", "flyerbase desk problems",
		"flyerbase desk next", "flyerbase problems add-tests", "flyerbase desk heartbeat -keep", "flyerbase desk heartbeat", "flyerbase problems check",
		"flyerbase desk handin", "flyerbase desk release", "flyerbase desk next -wait", "flyerbase desk tasks",
		"flyerbase desk review", "flyerbase desk review -wait"}
	if strings.Join(ran, "\n") != strings.Join(want, "\n") {
		t.Fatalf("join.txt's commands ran in this order:\n%s\nwant:\n%s", strings.Join(ran, "\n"), strings.Join(want, "\n"))
	}
	keeps.wake()
	if err := keeps.ends(); err != nil || !strings.Contains(keeps.out.String(), "You no longer hold task t1") {
		t.Errorf("after the hand-in, the heartbeats ended with %v\n%s", err, keeps.out.String())
	}
	for tool, in := range map[string]any{desk.ToolNext: desk.NextIn{Problem: "pilot", Files: true},
		desk.ToolReviewNext: desk.ReviewIn{Problem: "pilot"},
		desk.ToolHeartbeat:  desk.HeartbeatIn{Task: "t1", Note: "doubling it", Tokens: 1200},
		desk.ToolHandin:     desk.HandinIn{Task: "t1", PullRequest: "https://github.com/acme/app/pull/7", Tokens: 1200},
		desk.ToolRelease:    desk.ReleaseIn{Task: "t1", Why: desk.WhyTooBig, Note: "it needs a parser first", Tokens: 1200}} {
		if w.asked(tool, in) == 0 {
			t.Errorf("the desk got no %s call with %+v", tool, in)
		}
	}
}

// words splits a command line as a shell would split this simple one: on
// spaces, keeping a double-quoted part whole.
func words(t *testing.T, line string) []string {
	t.Helper()
	var out []string
	for i, part := range strings.Split(line, `"`) {
		if i%2 == 1 {
			out = append(out, part)
			continue
		}
		out = append(out, strings.Fields(part)...)
	}
	if strings.Count(line, `"`)%2 != 0 {
		t.Fatalf("unbalanced quotes in %q", line)
	}
	return out
}
