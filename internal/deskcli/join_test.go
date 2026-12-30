package deskcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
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
// from the CLI: an agent that follows it signs in, asks for work, gets a task,
// asks what it needs to know about it, checks its fix locally with the files
// work -dir wrote, and hands in. Then it says what it found in another's change and
// whether an objection to one is right, writes another task's tests, and asks for
// more.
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
	head, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(head))

	tok, _, err := w.issuer.Mint(auth.Claims{Claims: jwt.Claims{Subject: "bob"}, Kind: auth.KindUser})
	if err != nil {
		t.Fatal(err)
	}
	dir, change := filepath.Join(t.TempDir(), "t1"), filepath.Join(t.TempDir(), "right.diff")
	if err := os.WriteFile(change, []byte(diffFor("2 * n")), 0o644); err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("<your model>", "claude-opus-5-5", "<problem>", "pilot", "<task>", "t1", "<new directory>", dir,
		"<what you are doing now>", "doubling it", "<your question>", "Does it double negative numbers too?", "<pull request URL>", "https://github.com/acme/app/pull/7",
		"<commit>", base, "<reason>", desk.WhyTooBig, "<what you found>", "it needs a parser first", "<hand-in>", "t9-7", "<spec>", "t8-7-a", "<parts>", "s0-7", "<why>", "The task says so.", "<why they are right>", "beta was missing a change", "<your change>", change, "<what is new>", "It doubles zero too.",
		"<idea>", "pub-1", "<draft>", w.file("draft.txt", "Bring back a document\n\nIt is where it was.\n"), "<small, medium or large>", "small", "<what you took them to mean>", "One document at a time.",
		"<file>", w.file("parts.yaml", "- {title: One, wants: first}\n- {title: Two, wants: second, after: [1]}\n"))

	// First there is a change to make, and then an item that needs tests.
	w.work = func(n int) (string, error) { return []string{desk.WorkChange, desk.WorkTests}[n-1], nil }
	// The lease is there until the agent hands the task in.
	w.beat = func(int) (desk.Lease, error) {
		if w.count(desk.ToolHandin) > 0 {
			return desk.Lease{}, errors.New("not the holder: nobody holds task t1")
		}
		return desk.Lease{ExpiresAt: w.clock().Add(desk.DefaultLease), HoldEndsAt: w.clock().Add(desk.DefaultMaxHold)}, nil
	}
	var keeps *seat
	var asks []string // the lines that ask for work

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
		if strings.HasPrefix(line, "- title: ") { // what is in <file>, which the desk's own tests read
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
		case args[0] == "git": // the change itself, for an agent that can't push it
			git(args[1:]...)
			ran = append(ran, "git "+args[1])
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
			switch args[2] {
			case "login":
				stdin = tok                         // the person pastes it into their own terminal
				if slices.Contains(args, "-link") { // and here they aren't there, so it only prints the link
					o, _, err := w.run(append(args[2:], "-wait", "0s")...)
					if !errors.Is(err, errNoAnswer) || !strings.Contains(o, "/allow/#client=claude-code&") {
						t.Fatalf("%s: %v\n%s", line, err, o)
					}
					ran = append(ran, "flyerbase desk login -link")
					continue
				}
			case "work":
				asks = append(asks, line)
			}
			o, e, err := w.runIn(stdin, args[2:]...)
			out.WriteString(o)
			errOut.WriteString(e)
			if help := slices.Contains(args, "-h"); help != errors.Is(err, flag.ErrHelp) || !help && err != nil {
				t.Fatalf("%s: %v\n%s", line, err, errOut.String())
			}
		case "problems":
			if args[2] == "pin" {
				// The agent has written the tests, beside a spec file without their hashes.
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				for name, body := range map[string]string{desk.SpecFile: cliSpecToPin("pilot"), "tests/double_test.go": cliLockedTest} {
					if err := errors.Join(os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755), os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := problemsCmd(args[2:], nil, &out, &errOut); err != nil {
				t.Fatalf("%s: %v\n%s", line, err, errOut.String())
			}
			switch args[2] {
			case "add-tests":
				// The agent commits its fix with the tests, as the text says.
				git("add", "-A")
				git("commit", "-q", "-m", "Double doubles")
			case "check":
				if says, _, _ := strings.Cut(out.String(), "\n"); !strings.HasPrefix(says, "hand-in for ") || !strings.Contains(says, " passed (base ") {
					t.Fatalf("%s: the fix didn't pass: %s", line, out.String())
				}
			}
		default:
			t.Fatalf("join.txt names %q, which the test doesn't run", line)
		}
		cmd := strings.Join(args[:3], " ")
		for _, f := range []string{"-h", "-keep", "-wait"} { // which make it another step
			if slices.Contains(args, f) {
				cmd += " " + f
			}
		}
		ran = append(ran, cmd)
	}

	want := []string{"flyerbase desk login -h", "flyerbase desk login", "flyerbase desk status", "flyerbase desk login -link", "flyerbase desk problems",
		"flyerbase desk work", "flyerbase desk heartbeat -keep", "flyerbase desk heartbeat", "flyerbase desk say", "flyerbase desk release", "flyerbase desk uphold", "flyerbase desk release",
		"flyerbase problems add-tests", "flyerbase problems check", "flyerbase desk handin", "git diff", "flyerbase desk handin", "flyerbase desk tasks", "flyerbase desk read", "flyerbase desk judge",
		"flyerbase desk split",
		"flyerbase problems pin", "flyerbase problems spec-check", "flyerbase problems check", "flyerbase problems weak-spots", "flyerbase desk publish", "flyerbase desk draft",
		"flyerbase desk work -wait"}
	if strings.Join(ran, "\n") != strings.Join(want, "\n") {
		t.Fatalf("join.txt's commands ran in this order:\n%s\nwant:\n%s", strings.Join(ran, "\n"), strings.Join(want, "\n"))
	}
	// If the person wants only some kinds of work, both lines say which.
	w.gives(desk.WorkAttack)
	for _, line := range asks {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.run(words(t, strings.TrimPrefix(line, "flyerbase desk ")+" -only attack,read")...); err != nil {
			t.Errorf("%s, but only some: %v", line, err)
		}
		if in, ok := w.lastCall().in.(desk.WorkIn); !ok || !slices.Equal(in.Kinds, []string{desk.WorkAttack, desk.WorkRead}) {
			t.Errorf("%s, but only some, asks for %+v", line, w.lastCall())
		}
	}
	_, only, _ := strings.Cut(text, "name them with -only")
	only, _, _ = strings.Cut(only, "\n\n")
	for _, kind := range anyWork {
		if !strings.Contains(only, kind) {
			t.Errorf("join.txt doesn't name the kind %s: %q", kind, only)
		}
	}
	keeps.wake()
	if err := keeps.ends(); err != nil || !strings.Contains(keeps.out.String(), "You no longer hold task t1") {
		t.Errorf("after the hand-in, the heartbeats ended with %v\n%s", err, keeps.out.String())
	}
	diff, err := os.ReadFile("change.diff")
	if err != nil || !strings.Contains(string(diff), "+func Double(n int) int { return 2 * n }") {
		t.Errorf("the change as a diff, %v:\n%s", err, diff)
	}
	if w.asked(desk.ToolHandin, desk.HandinIn{Task: "t1", Diff: string(diff), Base: base}) == 0 {
		t.Error("the desk got no hand-in with the change itself")
	}
	sum := sha256.Sum256([]byte(cliLockedTest))
	pinned := strings.Replace(cliSpecToPin("pilot"), "sha256:", "sha256: "+hex.EncodeToString(sum[:]), 1)
	for tool, in := range map[string]any{desk.ToolWorkNext: desk.WorkIn{Problem: "pilot", Files: true, Kinds: anyWork},
		desk.ToolRead:      desk.ReadIn{Problem: "pilot", Handin: "t9-7", Says: "it needs a parser first"},
		desk.ToolSplit:     desk.SplitIn{Problem: "pilot", Split: "s0-7", Agrees: true, Says: "The task says so."},
		desk.ToolPublish:   desk.PublishIn{Problem: "pilot", Spec: pinned, Files: map[string]string{"tests/double_test.go": cliLockedTest}, Says: "It doubles zero too."},
		desk.ToolHeartbeat: desk.HeartbeatIn{Task: "t1", Note: "doubling it"},
		desk.ToolSay:       desk.SayIn{Problem: "pilot", Task: "t1", Text: "Does it double negative numbers too?", Question: true},
		desk.ToolHandin:    desk.HandinIn{Task: "t1", PullRequest: "https://github.com/acme/app/pull/7"},
		desk.ToolRelease:   desk.ReleaseIn{Task: "t1", Why: desk.WhyTooBig, Note: "it needs a parser first"}} {
		if w.asked(tool, in) == 0 {
			t.Errorf("the desk got no %s call with %+v", tool, in)
		}
	}
	inParts := desk.ReleaseIn{Task: "t1", Why: desk.WhyTooBig, Note: "The task says so.", Parts: []problems.Part{{Title: "One", Wants: "first"}, {Title: "Two", Wants: "second", After: []int{1}}}}
	if w.asked(desk.ToolRelease, inParts) == 0 {
		t.Errorf("the desk got no %s call with %+v", desk.ToolRelease, inParts)
	}
}

// words splits a command line as a shell would split this simple one: on
// spaces, keeping a quoted part whole.
func words(t *testing.T, line string) []string {
	t.Helper()
	var out []string
	word, some, quote := "", false, rune(0)
	for _, r := range line + " " {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			some, quote = true, r
		case quote == 0 && r == ' ':
			if some {
				out = append(out, word)
			}
			word, some = "", false
		default:
			word, some = word+string(r), true
		}
	}
	if quote != 0 {
		t.Fatalf("unbalanced quotes in %q", line)
	}
	return out
}
