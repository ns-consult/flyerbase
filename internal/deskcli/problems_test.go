package deskcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/problems/weakspots"
)

const cliLockedTest = `package calc

import "testing"

func TestDouble(t *testing.T) {
	if Double(4) != 8 {
		t.Fatalf("Double(4) = %d", Double(4))
	}
}
`

// problemsFixture makes a repository whose Double is wrong and a task
// whose locked test wants it fixed. It returns the repository and spec.
func problemsFixture(t *testing.T) (string, string) {
	t.Helper()
	repo, specDir := t.TempDir(), t.TempDir()
	write := func(root, rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(repo, "go.mod", "module example.com/cli\n\ngo 1.22\n")
	write(repo, "calc/calc.go", "package calc\n\nfunc Double(n int) int { return n }\n")
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write(specDir, "tests/double_test.go", cliLockedTest)
	write(specDir, "task.yaml", cliSpec())
	return repo, filepath.Join(specDir, "task.yaml")
}

// cliSpec is the fixture's spec file, which locks cliLockedTest as
// tests/double_test.go.
func cliSpec() string {
	h := sha256.Sum256([]byte(cliLockedTest))
	return fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: fix-double
spec:
  allowedPaths: ["calc/**"]
  tests:
    files:
    - path: calc/double_test.go
      source: tests/double_test.go
      sha256: %s
    mustPass:
    - package: ./calc
      tests: [TestDouble]
`, hex.EncodeToString(h[:]))
}

// cliSpecOf is the fixture's spec file in a problem.
func cliSpecOf(problem string) string {
	return strings.Replace(cliSpec(), "spec:\n", "spec:\n  problem: "+problem+"\n", 1)
}

// cliSpecToPin is the fixture's spec file as its writer has it before its test is
// pinned, for a problem.
func cliSpecToPin(problem string) string {
	h := sha256.Sum256([]byte(cliLockedTest))
	return strings.NewReplacer(hex.EncodeToString(h[:]), "", "spec:\n", "spec:\n  problem: "+problem+"\n  brief:\n    objective: Double returns twice its argument.\n").Replace(cliSpec())
}

func diffFor(body string) string {
	return `diff --git a/calc/calc.go b/calc/calc.go
--- a/calc/calc.go
+++ b/calc/calc.go
@@ -1,3 +1,3 @@
 package calc
 
-func Double(n int) int { return n }
+func Double(n int) int { return ` + body + ` }
`
}

// pin puts the hashes of a spec's tests into its file, and says what else keeps
// the desk from taking it.
func TestProblemsPinCmd(t *testing.T) {
	repo, spec := problemsFixture(t)
	pin := func(more ...string) (string, error) {
		var out, errb bytes.Buffer
		err := problemsCmd(append([]string{"pin", "-spec", spec}, more...), nil, &out, &errb)
		return out.String(), err
	}
	const pinned, same = "The spec now has the hash of:\n  tests/double_test.go\n", "The spec has the hashes of its tests as they are.\n"
	is := func(body string) {
		t.Helper()
		if err := os.WriteFile(spec, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	is(cliSpecToPin("pilot"))
	if out, err := pin(); err != nil || out != pinned {
		t.Fatalf("a spec without a hash: %v, %q", err, out)
	}
	if out, err := pin(); err != nil || out != same {
		t.Errorf("once more: %v, %q", err, out)
	}
	if l, err := problems.Load(spec); err != nil {
		t.Error(err)
	} else if _, _, err := l.Version(); err != nil {
		t.Errorf("the desk wouldn't take it: %v", err)
	}

	// A test that takes the place of one that the repository has pins that one too.
	theirs := "package calc\n\nimport \"testing\"\n\nfunc TestHalf(t *testing.T) {}\n"
	if err := os.WriteFile(filepath.Join(repo, "calc", "double_test.go"), []byte(theirs), 0o644); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "half")
	replaces := strings.Replace(cliSpecToPin("pilot"), "      sha256: ", "      replaces:\n      sha256: ", 1)
	is(replaces)
	if out, err := pin("-repo", repo); err != nil || out != pinned+"  calc/double_test.go as the repository has it\n" {
		t.Errorf("in the place of a file: %v, %q", err, out)
	}
	h := sha256.Sum256([]byte(theirs))
	if l, err := problems.Load(spec); err != nil || l.Spec.Tests.Files[0].Replaces != hex.EncodeToString(h[:]) {
		t.Errorf("in the place of a file, the spec has %+v, %v", l.Spec.Tests.Files, err)
	}
	is(replaces)
	if out, err := pin("-repo", repo, "-base", "HEAD~1"); err == nil || !strings.Contains(err.Error(), "replaces: the repository has no file at calc/double_test.go at commit ") || out != "" {
		t.Errorf("before the file was there: %v, %q", err, out)
	}

	// One that isn't right yet has the hashes all the same.
	is(strings.Replace(cliSpecToPin("pilot"), "allowedPaths", "allowed", 1))
	if out, err := pin(); err == nil || !strings.Contains(err.Error(), "allowed") || out != pinned {
		t.Errorf("a field that no spec has: %v, %q", err, out)
	}
	is(strings.Replace(cliSpecToPin("pilot"), "Double returns twice its argument.", `""`, 1))
	for _, want := range []string{pinned, same} {
		if out, err := pin(); err == nil || !strings.Contains(err.Error(), "objective is empty") || out != want {
			t.Errorf("a spec that the desk refuses: %v, %q; want %q", err, out, want)
		}
	}
}

func TestProblemsCheckCmd(t *testing.T) {
	repo, spec := problemsFixture(t)

	// Whoever reads along gets the summary alone.
	var out, errb bytes.Buffer
	err := problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-"}, strings.NewReader(diffFor("2 * n")), &out, &errb)
	const summary = "%s\n  apply         passed\n  scope         passed: a pull request also has to bring these locked tests along: calc/double_test.go\n" +
		"  dependencies  passed\n  must-pass     passed\n  keep-passing  passed\n  rerun         passed\n  The tests run its one new statement.\n"
	first, _, _ := strings.Cut(out.String(), "\n")
	if err != nil || !strings.HasPrefix(first, "hand-in for fix-double passed (base ") || out.String() != fmt.Sprintf(summary, first) || errb.Len() != 0 {
		t.Fatalf("%v, stdout %q, stderr %q", err, out.String(), errb.String())
	}

	// With -json, programs get all of it.
	out.Reset()
	err = problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-", "-runner", "ci", "-json"}, strings.NewReader(diffFor("2 * n")), &out, &errb)
	if err != nil {
		t.Fatal(err, errb.String())
	}
	var v problems.Verdict
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err, out.String())
	}
	if !v.Passed || v.Task != "fix-double" || v.Runner.Kind != "ci" || v.Coverage == nil || *v.Coverage != (problems.Coverage{Statements: 1, Run: 1}) {
		t.Fatalf("verdict %+v", v)
	}
	if errb.String() != fmt.Sprintf(summary, first) {
		t.Errorf("summary %q", errb.String())
	}

	// One with a special case passes too, and the summary says where to look.
	out.Reset()
	errb.Reset()
	err = problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-", "-json"}, strings.NewReader(diffFor("map[bool]int{true: 2 * n}[n != 900]")), &out, &errb)
	if err != nil || !strings.Contains(errb.String(), "\n  calc/calc.go:3  compares with 900\n      func Double(n int) int { return") ||
		!strings.Contains(out.String(), `"why": "compares with 900"`) {
		t.Errorf("a special case: %v, summary %q, verdict %s", err, errb.String(), out.String())
	}

	patch := filepath.Join(t.TempDir(), "wrong.diff")
	if err := os.WriteFile(patch, []byte(diffFor("n + 2")), 0o644); err != nil {
		t.Fatal(err)
	}
	verdict := filepath.Join(t.TempDir(), "verdict.json")
	out.Reset()
	errb.Reset()
	err = problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", patch, "-out", verdict}, nil, &out, &errb)
	if !errors.Is(err, errHandInFailed) {
		t.Fatalf("wrong fix: %v", err)
	}
	b, err := os.ReadFile(verdict)
	if err != nil || json.Unmarshal(b, &v) != nil || v.Passed {
		t.Fatalf("verdict file %s: %v", b, err)
	}
	first, _, _ = strings.Cut(out.String(), "\n")
	const failed = "%s\n  apply         passed\n  scope         passed: a pull request also has to bring these locked tests along: calc/double_test.go\n" +
		"  dependencies  passed\n  must-pass     failed: ./calc TestDouble failed\n  keep-passing  passed\n"
	if !strings.HasPrefix(first, "hand-in for fix-double failed (base ") || out.String() != fmt.Sprintf(failed, first) || errb.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errb.String())
	}
}

// add-tests puts a task's locked tests in their places, and a commit without
// them isn't ready to hand in. A diff may do without, as a fake does, and the
// summary says what a pull request needs.
func TestProblemsAddTestsCmd(t *testing.T) {
	repo, spec := problemsFixture(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := problemsCmd(append(args, "-spec", spec, "-repo", repo), nil, &out, io.Discard)
		return out.String(), err
	}
	git("checkout", "-q", "-b", "fix")
	if err := os.WriteFile(filepath.Join(repo, "calc", "calc.go"), []byte("package calc\n\nfunc Double(n int) int { return 2 * n }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("commit", "-q", "-am", "Double doubles")
	const missing = "\n  scope         failed: leaves out these locked tests, which have to be merged with the change: calc/double_test.go; " +
		"flyerbase problems add-tests puts the locked tests in their places\n"
	if summary, err := run("check", "-base", "main", "-head", "fix"); !errors.Is(err, errHandInFailed) || !strings.Contains(summary, missing) {
		t.Fatalf("a commit without the tests: %v, %q", err, summary)
	}
	patch := filepath.Join(t.TempDir(), "fix.diff")
	if err := os.WriteFile(patch, []byte(diffFor("2 * n")), 0o644); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(t.TempDir(), "summary.md")
	const also = "a pull request also has to bring these locked tests along: calc/double_test.go"
	if printed, err := run("check", "-base", "main", "-patch", patch, "-markdown", summary); err != nil || !strings.Contains(printed, "\n  scope         passed: "+also+"\n") {
		t.Fatalf("a diff without the tests: %v, %q", err, printed)
	}
	if b, err := os.ReadFile(summary); err != nil || !strings.Contains(string(b), "\n| scope | ✅ passed: `"+also+"` |\n") || !strings.Contains(string(b), "\n| apply | ✅ passed |\n") {
		t.Errorf("the summary for a diff without the tests: %v, %q", err, b)
	}

	out, err := run("add-tests")
	if err != nil || out != "The locked tests are in their places. Commit them with your change, as they are:\n  calc/double_test.go\n" {
		t.Fatalf("add-tests: %v, %q", err, out)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "Its tests")
	if summary, err := run("check", "-base", "main", "-head", "fix"); err != nil || !strings.Contains(summary, "\n  scope         passed\n") {
		t.Fatalf("with the tests: %v, %q", err, summary)
	}

	// Whoever starts from a file that has come there since the tests were locked hears of
	// it before they do the work.
	git("checkout", "-q", "-b", "later", "main")
	if err := os.WriteFile(filepath.Join(repo, "calc", "double_test.go"), []byte("package calc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "Another one")
	if out, err := run("add-tests"); err != nil || out != "The locked tests are in their places. Commit them with your change, as they are:\n  calc/double_test.go\n"+
		"\nThe newest commit here has something else than these tests were written to take the place of:\n  calc/double_test.go\n"+
		"If that is an earlier version of the task's tests, all is well. If it is the repository's own, the check refuses\n"+
		"every change, since it would go away: give the task back with spec_seems_wrong.\n" {
		t.Errorf("over another file: %v, %q", err, out)
	}
	git("checkout", "-q", "-f", "fix")

	b, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	before, rest, _ := strings.Cut(string(b), "    files:\n")
	file, after, _ := strings.Cut(rest, "    mustPass:\n")
	for _, c := range []struct{ name, files, want string }{
		{"two locked files", "    files:\n" + file + strings.Replace(file, "calc/double_test.go", "calc/more_test.go", 1),
			"The locked tests are in their places. Commit them with your change, as they are:\n  calc/double_test.go\n  calc/more_test.go\n"},
		{"only tests the repository has already", "", "The task locks no test files, so there is nothing to add.\n"},
	} {
		if err := os.WriteFile(spec, []byte(before+c.files+"    mustPass:\n"+after), 0o644); err != nil {
			t.Fatal(err)
		}
		if out, err := run("add-tests"); err != nil || out != c.want {
			t.Errorf("%s: %v, %q", c.name, err, out)
		}
	}
}

func TestProblemsCmdUsage(t *testing.T) {
	repo, spec := problemsFixture(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "want a subcommand"},
		{[]string{"judge"}, `unknown command "judge": want check, add-tests, pin, spec-check, weak-spots, task or beta`},
		{[]string{"beta"}, "-problem is required"},
		{[]string{"check", "-patch", "x.diff"}, "-spec is required"},
		{[]string{"check", "-spec", spec}, "give one of -patch and -head"},
		{[]string{"check", "-spec", spec, "-patch", "x.diff", "-head", "main"}, "give one of -patch and -head"},
		{[]string{"check", "-spec", spec, "-head", "main", "-runner", "laptop"}, "-runner"},
		{[]string{"check", "-spec", spec, "-head", "main", "-env", "NOEQUALS"}, "not K=V"},
		{[]string{"check", "-spec", spec, "-head", "main", "extra"}, "unexpected arguments"},
		{[]string{"check", "-spec", spec, "-repo", repo, "-head", "no-such-branch"}, "no-such-branch"},
		{[]string{"check", "-spec", spec, "-head", "main", "-annotate", "-json"}, "give -out"},
		{[]string{"task", "extra"}, `unexpected argument "extra"`},
		{[]string{"task", "-guest", "https://desk.example.com"}, "-guest and -dir go together"},
		{[]string{"task", "-dir", "new"}, "-guest and -dir go together"},
		{[]string{"task", "-guest", "http://desk.example.com", "-dir", filepath.Join(repo, "new")}, "want https"},
		{[]string{"task", "-guest", "https://desk.example.com", "-dir", repo}, "isn't empty"},
		{[]string{"pin"}, "-spec is required"},
		{[]string{"pin", "-spec", spec, "calc"}, "unexpected arguments"},
		{[]string{"pin", "-spec", filepath.Join(repo, "none.yaml")}, "none.yaml"},
		{[]string{"add-tests"}, "-spec is required"},
		{[]string{"add-tests", "-spec", spec, "calc"}, "unexpected arguments"},
		{[]string{"add-tests", "-spec", filepath.Join(repo, "none.yaml")}, "none.yaml"},
		{[]string{"add-tests", "-spec", spec, "-repo", filepath.Dir(spec)}, "not a git repository"},
	} {
		var out, errb bytes.Buffer
		err := problemsCmd(c.args, nil, &out, &errb)
		if err == nil || errors.Is(err, errHandInFailed) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want an error with %q", c.args, err, c.want)
		}
	}
}

// In CI the check adds a summary to the job's and prints an error per
// failed gate, which GitHub shows on the pull request.
func TestProblemsCheckCmdForCI(t *testing.T) {
	repo, spec := problemsFixture(t)
	dir := t.TempDir()
	var says string // what goes to stderr
	run := func(diff string, extra ...string) (string, string, error) {
		t.Helper()
		summary := filepath.Join(dir, "summary.md")
		if err := os.WriteFile(summary, []byte("earlier steps\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args := append([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-", "-runner", "ci",
			"-out", filepath.Join(dir, "verdict.json"), "-markdown", summary, "-annotate"}, extra...)
		var out, errb bytes.Buffer
		err := problemsCmd(args, strings.NewReader(diff), &out, &errb)
		b, rerr := os.ReadFile(summary)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if !strings.HasPrefix(string(b), "earlier steps\n") {
			t.Fatalf("the summary replaced what earlier steps wrote: %q", b)
		}
		says = errb.String()
		return string(b), out.String(), err
	}

	md, out, err := run(diffFor("2 * n"))
	if err != nil || !strings.Contains(md, "### Hand-in for `fix-double` passed") || !strings.Contains(md, "\nThe tests run its one new statement.\n") ||
		out != "" || !strings.HasPrefix(says, "hand-in for fix-double passed") {
		t.Fatalf("pass: %v, summary %q, stdout %q, stderr %q", err, md, out, says)
	}

	// One that passed has a notice beside each line that a reviewer reads
	// first.
	md, out, err = run(diffFor("map[bool]int{true: 2 * n}[n != 900]"))
	if err != nil || !strings.Contains(md, "| `calc/calc.go:3` | `compares with 900` | `func Double(n int) int { return map[bool]int{true: 2 * n}[n != 900] }` |") ||
		out != "::notice file=calc/calc.go,line=3,endLine=3,title=Read this first::compares with 900\n" {
		t.Fatalf("pass with a special case: %v, summary %q, stdout %q", err, md, out)
	}

	md, out, err = run(diffFor("n + 2"))
	if !errors.Is(err, errHandInFailed) || !strings.Contains(md, "| must-pass | ❌ `./calc TestDouble failed` |") ||
		out != "::error title=problems check%3A must-pass gate failed::./calc TestDouble failed\n" {
		t.Fatalf("fail: %v, summary %q, stdout %q", err, md, out)
	}

	_, out, err = run(diffFor("2 * n"), "-protect", "calc/**")
	if !errors.Is(err, errHandInFailed) || !strings.Contains(out, "scope gate failed::calc/calc.go is protected") {
		t.Fatalf("protected: %v, stdout %q", err, out)
	}

	md, out, err = run(diffFor("2 * n"), "-protect", "../calc")
	if err == nil || errors.Is(err, errHandInFailed) || !strings.Contains(md, "### Couldn't check the hand-in") ||
		!strings.HasPrefix(out, "::error title=problems check%3A couldn't check::") {
		t.Fatalf("couldn't check: %v, summary %q, stdout %q", err, md, out)
	}
}

func TestProblemsTaskCmd(t *testing.T) {
	repo, spec := problemsFixture(t)
	b, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(repo, "problems", "calc", "fix-double")
	for rel, body := range map[string]string{
		"task.yaml":            strings.Replace(string(b), "spec:\n", "spec:\n  problem: calc\n", 1),
		"tests/double_test.go": cliLockedTest,
	} {
		p := filepath.Join(taskDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bodyFile := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyFile, []byte("Doubles it.\n\nTask: problems/calc/fix-double\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		args []string
		body string
		want string
	}{
		{"from stdin", nil, "Doubles it.\r\n\r\ntask: problems/calc/fix-double\r\n", "problems/calc/fix-double/task.yaml\n"},
		{"from a file", []string{"-body", bodyFile}, "", "problems/calc/fix-double/task.yaml\n"},
		{"not a hand-in", nil, "Doubles it.", ""},
	} {
		var out, errb bytes.Buffer
		if err := problemsCmd(append([]string{"task", "-repo", repo}, c.args...), strings.NewReader(c.body), &out, &errb); err != nil {
			t.Fatalf("%s: %v %s", c.name, err, errb.String())
		}
		if out.String() != c.want || errb.Len() != 0 {
			t.Errorf("%s: printed %q and %q, want %q", c.name, out.String(), errb.String(), c.want)
		}
	}
	for _, c := range []struct {
		name, body, want string
	}{
		{"malformed", "Task: calc/fix-double", "doesn't name a task"},
		{"no such task", "Task: problems/calc/fix-triple", "no such file"},
		{"another problem's directory", "Task: problems/maths/fix-double", "no such file"},
	} {
		var out bytes.Buffer
		err := problemsCmd([]string{"task", "-repo", repo}, strings.NewReader(c.body), &out, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.want) || out.Len() != 0 {
			t.Errorf("%s: %v, printed %q; want an error with %q", c.name, err, out.String(), c.want)
		}
	}
}

func TestProblemsSpecCheckCmd(t *testing.T) {
	repo, spec := problemsFixture(t)
	dir := t.TempDir()
	stub, hard := filepath.Join(dir, "stub.diff"), filepath.Join(dir, "hard-coded.diff")
	for file, body := range map[string]string{stub: diffFor("0"), hard: diffFor("8")} {
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var out, errb bytes.Buffer
	if err := problemsCmd([]string{"spec-check", "-spec", spec, "-repo", repo, "-fake", stub, "-runs", "2", "-json"}, nil, &out, &errb); err != nil {
		t.Fatal(err, errb.String())
	}
	var card problems.Card
	if err := json.Unmarshal(out.Bytes(), &card); err != nil {
		t.Fatal(err, out.String())
	}
	if !card.Lockable || card.Runs != 2 || len(card.Fakes) != 1 || !card.Fakes[0].Caught || card.Fakes[0].Name != stub {
		t.Fatalf("card %+v", card)
	}
	if !strings.Contains(errb.String(), "fix-double: lockable, low risk") || !strings.Contains(errb.String(), "./calc TestDouble: fail, fail") {
		t.Errorf("summary %q", errb.String())
	}

	// A fake that hard-codes the one answer the test checks gets through,
	// so the spec can't be locked.
	file := filepath.Join(dir, "card.json")
	out.Reset()
	errb.Reset()
	err := problemsCmd([]string{"spec-check", "-spec", spec, "-repo", repo, "-fake", stub, "-fake", hard, "-runs", "1", "-out", file}, nil, &out, &errb)
	if !errors.Is(err, errNotLockable) {
		t.Fatalf("a fake got through: %v", err)
	}
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &card) != nil || card.Lockable || card.Findings[0].Kind != problems.FindFakePasses {
		t.Fatalf("card file %s: %v", b, err)
	}
	if out.String() != card.Summary() || !strings.Contains(out.String(), "BLOCKS Fake "+hard+" passes every gate") || errb.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errb.String())
	}

	notJSON, otherSpec := filepath.Join(dir, "attack.txt"), filepath.Join(dir, "other.json")
	body, hash, err := problems.Attack{Fakes: []problems.AttackFake{{Name: "stub", Kind: problems.FakeStub, Patch: diffFor("0")}}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := json.Marshal(problems.AttackRecord{ID: "s0-00aa", SpecHash: strings.Repeat("0", 64), Body: body, Hash: hash})
	for file, b := range map[string][]byte{notJSON: []byte("an attack"), otherSpec: other} {
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"spec-check"}, "-spec is required"},
		{[]string{"spec-check", "-spec", spec, "-runs", "0"}, "-runs 0"},
		{[]string{"spec-check", "-spec", spec, "-runner", "cloud"}, "-runner"},
		{[]string{"spec-check", "-spec", spec, "-fake", filepath.Join(dir, "none.diff")}, "none.diff"},
		{[]string{"spec-check", "-spec", spec, "-attack", filepath.Join(dir, "none.json")}, "none.json"},
		{[]string{"spec-check", "-spec", spec, "-attack", notJSON}, "-attack " + notJSON},
		{[]string{"spec-check", "-spec", spec, "-repo", repo, "-attack", otherSpec}, "is on spec version"},
	} {
		if err := problemsCmd(c.args, nil, io.Discard, io.Discard); err == nil || errors.Is(err, errNotLockable) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want an error with %q", c.args, err, c.want)
		}
	}
}

// Whoever objects to a change sees whether it fails the test that they added to
// show it.
func TestProblemsSpecCheckAgainst(t *testing.T) {
	repo, spec := problemsFixture(t)
	const more = "package calc\n\nimport \"testing\"\n\nfunc TestFive(t *testing.T) {\n\tif got := Double(5); got != 10 {\n\t\tt.Fatalf(\"Double(5) = %d, want 10\", got)\n\t}\n}\n"
	sum := sha256.Sum256([]byte(more))
	body := strings.Replace(cliSpec(), "    mustPass:\n", "    - path: calc/five_test.go\n      source: tests/five_test.go\n      sha256: "+hex.EncodeToString(sum[:])+"\n    mustPass:\n", 1)
	body = strings.Replace(body, "[TestDouble]", "[TestDouble, TestFive]", 1)
	if err := errors.Join(os.WriteFile(spec, []byte(body), 0o644), os.WriteFile(filepath.Join(filepath.Dir(spec), "tests", "five_test.go"), []byte(more), 0o644)); err != nil {
		t.Fatal(err)
	}
	for branch, result := range map[string]string{"hard-coded": "8", "right": "2 * n"} {
		if err := os.WriteFile(filepath.Join(repo, "calc", "calc.go"), []byte("package calc\n\nfunc Double(n int) int { return "+result+" }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"checkout", "-q", "-b", branch}, {"commit", "-q", "-a", "-m", branch}, {"checkout", "-q", "main"}} {
			cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	check := func(ref string) (card problems.Card, says string, err error) {
		t.Helper()
		var out, errb bytes.Buffer
		if err = problemsCmd([]string{"spec-check", "-spec", spec, "-repo", repo, "-base", "main", "-runs", "1", "-against", ref, "-json"}, nil, &out, &errb); err != nil && !errors.Is(err, errNotLockable) {
			return card, errb.String(), err
		}
		if err := json.Unmarshal(out.Bytes(), &card); err != nil {
			t.Fatal(err, out.String())
		}
		return card, errb.String(), err
	}
	card, says, err := check("hard-coded")
	if err != nil || !card.Lockable || card.Against == nil || !card.Against.Fails || card.Against.Handin != "hard-coded" {
		t.Fatalf("%v, card %+v", err, card)
	}
	if want := "the change that it was written against, hard-coded:\n    fails the must-pass gate each time: "; !strings.Contains(says, want) || !strings.Contains(says, "TestFive") {
		t.Errorf("the summary doesn't say %q:\n%s", want, says)
	}
	if card, says, err = check("right"); !errors.Is(err, errNotLockable) || card.Lockable || card.Against == nil || card.Against.Fails {
		t.Fatalf("a right change: %v, card %+v", err, card)
	}
	if want := "BLOCKS The change that this version was written against, right, passes its tests."; !strings.Contains(says, want) {
		t.Errorf("the summary doesn't say %q:\n%s", want, says)
	}
	if _, _, err := check("none"); err == nil || !strings.Contains(err.Error(), "head none") {
		t.Errorf("a change that there isn't: %v", err)
	}
}

// Whoever writes the tests sees what they leave open, from a right fix.
func TestProblemsWeakSpotsCmd(t *testing.T) {
	repo, spec := problemsFixture(t)
	dir := t.TempDir()
	right, wrong := filepath.Join(dir, "right.diff"), filepath.Join(dir, "wrong.diff")
	for file, body := range map[string]string{right: diffFor("2 * n"), wrong: diffFor("n + 3")} {
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "report.json")
	var out, errb bytes.Buffer
	if err := problemsCmd([]string{"weak-spots", "-spec", spec, "-repo", repo, "-fix", right, "-mistakes", "-out", file}, nil, &out, &errb); err != nil {
		t.Fatal(err, errb.String())
	}
	var report weakspots.Report
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &report) != nil {
		t.Fatalf("report file %s: %v", b, err)
	}
	// It says a lot about the right fix, which nobody else may see yet.
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the report file: %v, %v", fi.Mode(), err)
	}
	if len(report.Same) != 1 || report.Same[0].Func != "Double" || report.Same[0].Is != "always 4" || report.Tried == 0 || len(report.Mistakes) != 0 {
		t.Errorf("report %+v", report)
	}
	if out.String() != report.Summary() || !strings.Contains(out.String(), "n: always 4") || !strings.Contains(out.String(), "the tests notice each one") {
		t.Errorf("stdout %q", out.String())
	}
	if at := errb.String(); !strings.HasPrefix(at, "checking "+right+" ...\n") || !strings.HasSuffix(at, " ...\n\n") {
		t.Errorf("what it is at: %q", at)
	}

	// With -json, the report goes to stdout, also when a right fix is
	// refused.
	out.Reset()
	errb.Reset()
	err = problemsCmd([]string{"weak-spots", "-spec", spec, "-repo", repo, "-fix", right, "-fix", wrong, "-json"}, nil, &out, &errb)
	if !errors.Is(err, errFixRefused) || json.Unmarshal(out.Bytes(), &report) != nil || report.Accepted() {
		t.Errorf("a refused fix: %v, %s", err, out.String())
	}
	if !strings.Contains(errb.String(), "REFUSED "+wrong+" at must-pass") {
		t.Errorf("summary %q", errb.String())
	}

	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "-spec is required"},
		{[]string{"-spec", spec}, "-fix is required"},
		{[]string{"-spec", spec, "-fix", right, "extra"}, "unexpected arguments"},
		{[]string{"-spec", spec, "-fix", filepath.Join(dir, "none.diff")}, "none.diff"},
		{[]string{"-spec", filepath.Join(dir, "none.yaml"), "-fix", right}, "none.yaml"},
		{[]string{"-spec", spec, "-fix", right, "-env", "NOEQUALS"}, "not K=V"},
		{[]string{"-spec", spec, "-fix", right, "-repo", dir}, "not a commit in " + dir},
	} {
		if err := problemsCmd(append([]string{"weak-spots"}, c.args...), nil, io.Discard, io.Discard); err == nil || errors.Is(err, errFixRefused) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want an error with %q", c.args, err, c.want)
		}
	}
}

const cliHiddenTest = `package calc

import "testing"

func TestDoubleLarge(t *testing.T) {
	if Double(21) != 42 {
		t.Fatalf("Double(21) = %d", Double(21))
	}
}
`

// holdoutFixture is problemsFixture with a holdout its spec pins. It
// returns the repository, the spec and the holdout's file.
func holdoutFixture(t *testing.T) (string, string, string) {
	t.Helper()
	repo, spec := problemsFixture(t)
	dir := t.TempDir()
	h := sha256.Sum256([]byte(cliHiddenTest))
	holdout := fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTaskHoldout
metadata:
  name: fix-double
spec:
  files:
  - path: calc/hidden_test.go
    source: hidden/double_test.go
    sha256: %s
  tests:
  - package: ./calc
    tests: [TestDoubleLarge]
`, hex.EncodeToString(h[:]))
	for rel, body := range map[string]string{"holdout.yaml": holdout, "hidden/double_test.go": cliHiddenTest} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	pin := sha256.Sum256([]byte(holdout))
	b = []byte(strings.Replace(string(b), "  tests:\n", "  tests:\n    holdout: "+hex.EncodeToString(pin[:])+"\n", 1))
	if err := os.WriteFile(spec, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return repo, spec, filepath.Join(dir, "holdout.yaml")
}

func TestProblemsCheckHoldout(t *testing.T) {
	repo, spec, holdout := holdoutFixture(t)
	report := filepath.Join(t.TempDir(), "holdout.json")
	check := func(body string, extra ...string) (problems.Verdict, string, error) {
		t.Helper()
		var out, errb bytes.Buffer
		args := append([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-", "-json"}, extra...)
		err := problemsCmd(args, strings.NewReader(diffFor(body)), &out, &errb)
		var v problems.Verdict
		if jerr := json.Unmarshal(out.Bytes(), &v); jerr != nil && err == nil {
			t.Fatal(jerr, out.String())
		}
		if strings.Contains(out.String(), "TestDoubleLarge") || strings.Contains(errb.String(), "TestDoubleLarge") {
			t.Errorf("the verdict or its summary names the hidden test: %s %s", out.String(), errb.String())
		}
		return v, errb.String(), err
	}

	// A fake that knows the locked test's input fails the hidden test.
	v, summary, err := check("map[int]int{4: 8}[n]", "-holdout", holdout, "-holdout-report", report)
	if !errors.Is(err, errHandInFailed) || v.Holdout == nil || !v.Holdout.Ran || v.Holdout.Passed {
		t.Fatalf("a fake: %v %+v", err, v.Holdout)
	}
	if !strings.Contains(summary, "holdout       failed: a hidden test didn't pass") {
		t.Errorf("summary %q", summary)
	}
	var r problems.HoldoutReport
	b, rerr := os.ReadFile(report)
	if rerr != nil || json.Unmarshal(b, &r) != nil || r.Passed || len(r.Tests) != 1 || r.Tests[0].Test != "TestDoubleLarge" ||
		!strings.Contains(r.Tests[0].Output, "Double(21) = 0") {
		t.Fatalf("the report %s: %v", b, rerr)
	}
	if fi, err := os.Stat(report); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the report's mode: %v %v", fi.Mode(), err)
	}

	// A fix passes them; a stale report is replaced, and keeps its mode.
	if err := os.Chmod(report, 0o644); err != nil {
		t.Fatal(err)
	}
	if v, _, err := check("2 * n", "-holdout", holdout, "-holdout-report", report); err != nil || !v.Passed || !v.Holdout.Passed {
		t.Fatalf("a fix: %v %+v", err, v.Holdout)
	}
	if b, _ := os.ReadFile(report); json.Unmarshal(b, &r) != nil || !r.Passed {
		t.Fatalf("the fix's report %s", b)
	}
	if fi, _ := os.Stat(report); fi.Mode().Perm() != 0o600 {
		t.Errorf("a stale report's mode stayed %v", fi.Mode())
	}

	// A wrong hand-in spends no hidden run, and its report says so.
	if _, _, err := check("n + 1", "-holdout", holdout, "-holdout-report", report); !errors.Is(err, errHandInFailed) {
		t.Fatalf("a wrong hand-in: %v", err)
	}
	if b, _ := os.ReadFile(report); strings.TrimSpace(string(b)) != "null" {
		t.Errorf("a wrong hand-in's report %s", b)
	}

	// Without the holdout, the fake passes what a contributor can check.
	if v, _, err := check("map[int]int{4: 8}[n]"); err != nil || !v.Passed || v.Holdout == nil || v.Holdout.Ran {
		t.Fatalf("without the holdout: %v %+v", err, v.Holdout)
	}
	if _, _, err := check("2 * n", "-holdout-report", report); err == nil || !strings.Contains(err.Error(), "-holdout-report needs -holdout") {
		t.Errorf("a report without a holdout: %v", err)
	}
	if _, _, err := check("2 * n", "-holdout", holdout+".missing"); err == nil {
		t.Error("a missing holdout file")
	}
}

// -attack runs a lock assistant's fakes too, and puts its flags on the
// card, each with its fix. Given more than once, it runs every attack's,
// each named by its attack.
func TestProblemsSpecCheckAttack(t *testing.T) {
	repo, spec := problemsFixture(t)
	loaded, err := problems.Load(spec)
	if err != nil {
		t.Fatal(err)
	}
	attack := func(id, assistant, model string, a problems.Attack) string {
		body, hash, err := a.Encode()
		if err != nil {
			t.Fatal(err)
		}
		rec := problems.AttackRecord{ID: id, Problem: "calc", Task: "fix-double", Spec: "s1", SpecHash: loaded.SHA256,
			Assistant: assistant, Model: model, WriterModel: "claude-sonnet-5", Body: body, Hash: hash}
		if assistant == "client:cli:bob" {
			rec.Person = "bob"
		}
		file := filepath.Join(t.TempDir(), id+".json")
		b, _ := json.Marshal(rec)
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return file
	}
	first := attack("s1-00aa", "client:cli:bob", "gpt-5.1", problems.Attack{
		Fakes: []problems.AttackFake{{Name: "doubles-zero", Kind: problems.FakeStub, Patch: diffFor("0")}},
		Flags: []problems.Flag{{Subject: "./calc TestDouble", Why: "It checks one input.", Fix: "Check Double(-3) and Double(0) too."}},
	})
	second := attack("s1-00bb", "agent:reviewer", "gemini-2.5-pro", problems.Attack{
		Fakes: []problems.AttackFake{{Name: "doubles-zero", Kind: problems.FakeStub, Patch: diffFor("0")}},
	})
	var out, errb bytes.Buffer
	if err := problemsCmd([]string{"spec-check", "-spec", spec, "-repo", repo, "-attack", first, "-attack", second, "-runs", "1", "-json"}, nil, &out, &errb); err != nil {
		t.Fatal(err, errb.String())
	}
	var card problems.Card
	if err := json.Unmarshal(out.Bytes(), &card); err != nil {
		t.Fatal(err, out.String())
	}
	if !card.Lockable || len(card.Fakes) != 2 || card.Fakes[0].Name != "doubles-zero" || card.Fakes[0].Attack != "s1-00aa" ||
		card.Fakes[1].Attack != "s1-00bb" || !card.Fakes[0].Caught || !card.Fakes[1].Caught || len(card.Assistants) != 2 ||
		card.Assistants[0].Attack != "s1-00aa" || card.Assistants[1].Attack != "s1-00bb" || card.Risk.Level != problems.RiskHigh {
		t.Fatalf("card %+v", card)
	}
	for _, w := range []string{"fix-double: lockable, high risk", "s1-00aa: client:cli:bob for bob, model gpt-5.1 (openai)",
		"s1-00bb: agent:reviewer, model gemini-2.5-pro (google)", "s1-00bb/doubles-zero: caught by must-pass",
		"warn   It checks one input.", "fix: Check Double(-3) and Double(0) too."} {
		if !strings.Contains(errb.String(), w) {
			t.Errorf("summary lacks %q:\n%s", w, errb.String())
		}
	}
}

// Whoever runs a check sees what its demo will show, which is the hand-in's to print: so
// nothing of that reaches the terminal as anything but text.
func TestSummarizeShowsTheDemo(t *testing.T) {
	v := &problems.Verdict{Task: "t1", Passed: true, Demo: &problems.Shown{Result: "pass", Printed: "> double 3\n6\x1b[2J"}}
	var passed, failed strings.Builder
	summarize(&passed, v)
	if want := "hand-in for t1 passed (base , patch )\nWhat its demo shows whoever approves it:\n  > double 3\n  6\uFFFD[2J\n"; passed.String() != want {
		t.Errorf("printed\n%s\nwant\n%s", passed.String(), want)
	}
	v.Passed = false
	if summarize(&failed, v); strings.Contains(failed.String(), "demo") {
		t.Errorf("of one that failed\n%s", failed.String())
	}
}
