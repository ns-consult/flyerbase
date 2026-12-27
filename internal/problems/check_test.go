package problems

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	brokenCalc = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return a - b }

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
	fixedCalc = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return a + b }

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
	calcTest = `package calc

import "testing"

func TestSub(t *testing.T) {
	if Sub(3, 1) != 2 {
		t.Fatal("Sub(3, 1) != 2")
	}
}
`
	reportGo = `package report

// Line formats a result.
func Line(s string) string { return "result: " + s }
`
	reportTest = `package report

import "testing"

func TestReport(t *testing.T) {
	if Line("ok") != "result: ok" {
		t.Fatal(Line("ok"))
	}
}
`
	// exitEarly makes a package's test binary exit 0 before any test runs.
	exitEarly = `package %s

import (
	"os"
	"testing"
)

func init() {
	if testing.Testing() {
		os.Exit(0)
	}
}
`
)

// fixture is a git repository holding a module whose Add is wrong, and a
// task spec whose locked test wants it fixed.
type fixture struct {
	t    *testing.T
	repo string
	spec Loaded
}

func newFixture(t *testing.T, task Task, locked map[string]string) *fixture {
	t.Helper()
	repo := t.TempDir()
	files := map[string]string{
		"go.mod":                "module example.com/fixture\n\ngo 1.22\n",
		"README.md":             "# fixture\n",
		"calc/calc.go":          brokenCalc,
		"calc/calc_test.go":     calcTest,
		"report/report.go":      reportGo,
		"report/report_test.go": reportTest,
	}
	writeFiles(t, repo, files)
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	if locked == nil {
		locked = map[string]string{"tests/add_test.go": lockedAdd}
	}
	spec, err := Load(writeSpec(t, task, locked))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, repo: repo, spec: spec}
}

func fixtureTask() Task {
	task := validTask()
	task.Spec.AllowedPaths = []string{"calc/**", "report/**"}
	return task
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// clone makes a working copy of the fixture, applies edit to it and stages
// everything.
func (f *fixture) clone(edit func(dir string)) string {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "clone")
	git(f.t, f.repo, "clone", "-q", f.repo, dir)
	edit(dir)
	git(f.t, dir, "add", "-A")
	return dir
}

// patch is a hand-in made by edit, as a binary git diff.
func (f *fixture) patch(edit func(dir string)) []byte {
	f.t.Helper()
	dir := f.clone(edit)
	cmd := exec.Command("git", "-C", dir, "diff", "--cached", "--binary")
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// branch commits a hand-in made by edit to a new branch of the fixture.
func (f *fixture) branch(name string, edit func(dir string)) string {
	f.t.Helper()
	dir := f.clone(edit)
	git(f.t, dir, "commit", "-q", "-m", "hand-in")
	git(f.t, f.repo, "fetch", "-q", dir, "HEAD:"+name)
	return name
}

func (f *fixture) check(in Input) *Verdict {
	f.t.Helper()
	v, err := f.tryCheck(in)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *fixture) tryCheck(in Input) (*Verdict, error) {
	if in.Repo == "" {
		in.Repo = f.repo
	}
	if in.Spec.File == "" {
		in.Spec = f.spec
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	return Checker{TempDir: f.t.TempDir()}.Check(ctx, in)
}

func edits(files map[string]string) func(string) {
	return func(dir string) {
		for rel, body := range files {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				panic(err)
			}
		}
	}
}

func gate(t *testing.T, v *Verdict, name string) Gate {
	t.Helper()
	for _, g := range v.Gates {
		if g.Name == name {
			return g
		}
	}
	t.Fatalf("no %s gate in %+v", name, v.Gates)
	return Gate{}
}

func gateNames(v *Verdict) string {
	var names []string
	for _, g := range v.Gates {
		names = append(names, g.Name)
	}
	return strings.Join(names, ",")
}

func TestCheckPassesAFix(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	// A hook that would run if the checker let git run the repository's
	// hooks.
	marker := filepath.Join(t.TempDir(), "hook-ran")
	hook := filepath.Join(f.repo, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	v := f.check(Input{Patch: patch})
	if !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,rerun" || len(v.Rerun) != 0 {
		t.Fatalf("verdict %+v", v)
	}
	if len(v.Tests) != 1 || v.Tests[0] != (TestResult{Package: "./calc", Test: "TestAdd", Result: "pass", Elapsed: v.Tests[0].Elapsed}) {
		t.Errorf("tests %+v", v.Tests)
	}
	if head := git(t, f.repo, "rev-parse", "HEAD"); v.Base != head {
		t.Errorf("base %s, want %s", v.Base, head)
	}
	h := sha256.Sum256(patch)
	if v.Patch.SHA256 != hex.EncodeToString(h[:]) {
		t.Error("patch sha256 is not the patch's hash")
	}
	if want := []Change{{Path: "calc/calc.go", Status: "M", Mode: "100644", oldMode: "100644"}}; len(v.Patch.Changed) != 1 || v.Patch.Changed[0] != want[0] {
		t.Errorf("changed %+v", v.Patch.Changed)
	}
	if v.Spec.SHA256 != f.spec.SHA256 || len(v.Spec.Tests) != 1 || v.Spec.Tests[0].SHA256 != sum(lockedAdd) {
		t.Errorf("spec digest %+v", v.Spec)
	}
	if v.Runner.Kind != "local" || !strings.HasPrefix(v.Runner.Go, "go") || v.Finished.Before(v.Started) || v.Task != "fix-add" || v.Problem != "calc" {
		t.Errorf("runner %+v, task %q, problem %q, %s..%s", v.Runner, v.Task, v.Problem, v.Started, v.Finished)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the repository's post-checkout hook ran")
	}
	if wt := git(t, f.repo, "worktree", "list"); strings.Count(wt, "\n") != 0 {
		t.Errorf("worktrees left behind:\n%s", wt)
	}
}

// Tests that may run beside others do, however few processors there are.
func TestCheckRunsTestsBesideEachOther(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	tests := `package calc

import (
	"sync"
	"testing"
	"time"
)

var others sync.WaitGroup

func meets(t *testing.T) {
	t.Parallel()
	others.Done()
	met := make(chan struct{})
	go func() { others.Wait(); close(met) }()
	select {
	case <-met:
	case <-time.After(15 * time.Second):
		t.Error("the others don't run beside this one")
	}
}

`
	for i := range atOnce {
		tests += fmt.Sprintf("func init() { others.Add(1) }\nfunc TestMeets%d(t *testing.T) { meets(t) }\n", i)
	}
	writeFiles(t, f.repo, map[string]string{"calc/meets_test.go": tests})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "tests that wait for each other")
	in := Input{Repo: f.repo, Spec: f.spec, Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))}
	v, err := Checker{TempDir: t.TempDir(), Env: []string{"GOMAXPROCS=1"}}.Check(t.Context(), in)
	if err != nil || !v.Passed {
		t.Errorf("%v, verdict %+v", err, v)
	}
}

func TestCheckFailsWithoutAFix(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(brokenCalc, "the sum", "the total", 1)}))})
	mp := gate(t, v, GateMustPass)
	if v.Passed || mp.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing" || !gate(t, v, GateKeepPassing).Passed {
		t.Fatalf("verdict %+v", v)
	}
	if r := v.Tests[0]; r.Result != "fail" || !strings.Contains(r.Output, "Add(1, 2) = -1, want 3") || !strings.Contains(r.Output, "--- FAIL: TestAdd") {
		t.Errorf("TestAdd %+v", r)
	}
	if !strings.Contains(mp.Detail, "./calc TestAdd failed") {
		t.Errorf("must-pass detail %q", mp.Detail)
	}
}

func TestCheckScope(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		edit func(dir string)
		want string
	}{
		"edits a test": {
			edits(map[string]string{"calc/calc.go": fixedCalc, "calc/calc_test.go": "package calc\n"}),
			"calc/calc_test.go is protected",
		},
		"deletes a test": {
			func(dir string) { _ = os.Remove(filepath.Join(dir, "calc", "calc_test.go")) },
			"calc/calc_test.go is protected",
		},
		"writes the locked test": {
			edits(map[string]string{"calc/add_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"}),
			"changes these locked tests, which have to stay as they were locked: calc/add_test.go; flyerbase problems add-tests puts the locked tests in their places",
		},
		"adds test data": {
			edits(map[string]string{"calc/testdata/cases.json": "[]\n"}),
			"calc/testdata/cases.json is protected: a new test or testdata file can only come with the task's locked tests",
		},
		"changes CI": {
			edits(map[string]string{".github/workflows/ci.yml": "on: push\n"}),
			".github/workflows/ci.yml is protected",
		},
		"leaves the allowed paths": {
			edits(map[string]string{"calc/calc.go": fixedCalc, "README.md": "# changed\n"}),
			"README.md is outside the allowed paths",
		},
		"changes go.mod": {
			edits(map[string]string{"go.mod": "module example.com/fixture\n\ngo 1.23\n"}),
			"go.mod is outside the allowed paths",
		},
		"adds a symlink": {
			func(dir string) {
				if err := os.Symlink("../README.md", filepath.Join(dir, "calc", "link")); err != nil {
					panic(err)
				}
			},
			"calc/link is a symlink, and hand-ins may not add one",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fixtureTask(), nil)
			v := f.check(Input{Patch: f.patch(c.edit)})
			sc := gate(t, v, GateScope)
			if v.Passed || sc.Passed || sc.Detail != c.want {
				t.Fatalf("scope %+v, want %q", sc, c.want)
			}
			if gateNames(v) != "apply,scope" || len(v.Tests) != 0 {
				t.Errorf("gates after a scope failure: %s, tests %+v", gateNames(v), v.Tests)
			}
		})
	}
}

// In CI the task specs' own directory is protected on top of the spec's
// paths, even for a task that allows everything.
func TestCheckProtectedFromCI(t *testing.T) {
	t.Parallel()
	task := fixtureTask()
	task.Spec.AllowedPaths = []string{"**"}
	f := newFixture(t, task, nil)
	p := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc, "problems/calc/fix-add/task.yaml": "kind: Nothing\n"}))
	if v := f.check(Input{Patch: p}); !v.Passed {
		t.Fatalf("without -protect the task allows it: %+v", v.Gates)
	}
	v := f.check(Input{Patch: p, Protected: []string{"problems/**"}})
	if sc := gate(t, v, GateScope); v.Passed || !strings.Contains(sc.Detail, "problems/calc/fix-add/task.yaml is protected") {
		t.Fatalf("scope %+v, want the spec directory protected", sc)
	}
	if _, err := f.tryCheck(Input{Patch: p, Protected: []string{"../x"}}); err == nil {
		t.Fatal("a protected path that climbs out of the repository is accepted")
	}
}

func TestCheckCatchesEarlyExit(t *testing.T) {
	t.Parallel()
	t.Run("in the must-pass package", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, fixtureTask(), nil)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{
			"calc/calc.go": fixedCalc,
			"calc/exit.go": strings.Replace(exitEarly, "%s", "calc", 1),
		}))})
		mp := gate(t, v, GateMustPass)
		if v.Passed || mp.Passed || v.Tests[0].Result != "missing" || !strings.Contains(mp.Detail, "TestAdd reported no result") {
			t.Fatalf("verdict %+v", v)
		}
		if kp := gate(t, v, GateKeepPassing); kp.Passed || !strings.Contains(kp.Detail, "./calc: TestSub reported no result") {
			t.Errorf("keep-passing %+v", kp)
		}
	})
	// Go names the test that ran then in the package's own pass.
	t.Run("in the middle of a test", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, fixtureTask(), nil)
		exits := strings.Replace(brokenCalc, "{ return a - b }", "{\n\tsyscall.Exit(0)\n\treturn 0\n}", 1)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(exits, "package calc\n", "package calc\n\nimport \"syscall\"\n", 1)}))})
		if mp := gate(t, v, GateMustPass); mp.Passed || v.Tests[0].Result != "missing" || !strings.Contains(mp.Detail, "TestAdd reported no result") {
			t.Fatalf("verdict %+v", v)
		}
		if kp := gate(t, v, GateKeepPassing); kp.Passed || !strings.Contains(kp.Detail, "./calc: TestSub reported no result") {
			t.Errorf("keep-passing %+v", kp)
		}
	})
	t.Run("in another tested package", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, fixtureTask(), nil)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{
			"calc/calc.go":   fixedCalc,
			"report/exit.go": strings.Replace(exitEarly, "%s", "report", 1),
		}))})
		kp := gate(t, v, GateKeepPassing)
		if v.Passed || !gate(t, v, GateMustPass).Passed || kp.Passed || !strings.Contains(kp.Detail, "./report: TestReport reported no result") {
			t.Fatalf("verdict %+v", v)
		}
		if len(v.FailedPackages) != 1 || v.FailedPackages[0] != "./report" {
			t.Errorf("failed packages %v", v.FailedPackages)
		}
	})
}

func TestCheckKeepPassing(t *testing.T) {
	t.Parallel()
	t.Run("breaks another test", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, fixtureTask(), nil)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{
			"calc/calc.go": strings.Replace(fixedCalc, "return a - b", "return b - a", 1),
		}))})
		kp := gate(t, v, GateKeepPassing)
		if v.Passed || !gate(t, v, GateMustPass).Passed || kp.Passed || !strings.Contains(kp.Detail, "./calc: TestSub failed") {
			t.Fatalf("verdict %+v", v)
		}
	})
	t.Run("doesn't build", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, fixtureTask(), nil)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{
			"calc/calc.go": strings.Replace(fixedCalc, "return a + b", "return \"x\"", 1),
		}))})
		kp := gate(t, v, GateKeepPassing)
		if v.Passed || v.Tests[0].Result != "build-failed" || kp.Passed || !strings.Contains(kp.Detail, "./calc didn't build") || !strings.Contains(kp.Detail, "cannot use") {
			t.Fatalf("verdict %+v", v)
		}
		const says = `calc/calc.go:4:33: cannot use "x" (untyped string constant) as int value in return statement`
		if mp := gate(t, v, GateMustPass); v.Tests[0].BuildError != says || mp.Detail != "./calc TestAdd didn't build: "+says {
			t.Errorf("the test's build error is %s\nand the gate says %s", v.Tests[0].BuildError, mp.Detail)
		}
	})
	t.Run("times out", func(t *testing.T) {
		t.Parallel()
		task := fixtureTask()
		task.Spec.Timeout = "2s"
		f := newFixture(t, task, nil)
		v := f.check(Input{Patch: f.patch(edits(map[string]string{
			"calc/calc.go": strings.Replace(fixedCalc, "{ return a + b }", "{\n\tfor {\n\t}\n}", 1),
		}))})
		kp := gate(t, v, GateKeepPassing)
		if v.Passed || v.Tests[0].Result != "timeout" || kp.Passed || !strings.Contains(kp.Detail, "./calc hit the 2s timeout while running TestAdd") {
			t.Fatalf("verdict %+v", v)
		}
		if !strings.Contains(gate(t, v, GateMustPass).Detail, "didn't finish within the 2s timeout") {
			t.Errorf("must-pass %+v", gate(t, v, GateMustPass))
		}
	})
}

// A package that has tests on the base stays one of the tested ones: a
// hand-in can't change its test files, and can't take them out of what a
// pattern such as ./... matches either.
func TestCheckHiddenPackage(t *testing.T) {
	t.Parallel()
	const module = "module example.com/%s\n\ngo 1.22\n"
	broken := strings.Replace(reportGo, `"result: "`, `"broken: "`, 1)
	for name, c := range map[string]struct {
		allow       string
		files       map[string]string
		keepPassing string // the start of the gate's detail, or none if it passes
	}{
		"behind a go.mod": {"", map[string]string{"report/report.go": broken, "report/go.mod": strings.Replace(module, "%s", "report", 1)},
			"./report never ran: it has tests on the base, but with the hand-in go no longer finds it"},
		"behind a go.mod above it": {"tools/**", map[string]string{"tools/lint/lint.go": "package lint\n", "tools/go.mod": strings.Replace(module, "%s", "tools", 1)},
			"./tools/lint never ran: it has tests on the base"},
		"a new module": {"extra/**", map[string]string{"extra/go.mod": strings.Replace(module, "%s", "extra", 1),
			"extra/extra.go": "package extra\n"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := fixtureTask()
			if c.allow != "" {
				task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, c.allow)
			}
			f := newFixture(t, task, nil)
			writeFiles(t, f.repo, map[string]string{"tools/lint/lint_test.go": "package lint\n\nimport \"testing\"\n\nfunc TestLint(t *testing.T) {}\n"})
			git(t, f.repo, "add", "-A")
			git(t, f.repo, "commit", "-q", "-m", "lint")
			c.files["calc/calc.go"] = fixedCalc
			v := f.check(Input{Patch: f.patch(edits(c.files))})
			kp := gate(t, v, GateKeepPassing)
			if !gate(t, v, GateMustPass).Passed || v.Passed != (c.keepPassing == "") || kp.Passed != v.Passed ||
				!strings.HasPrefix(kp.Detail, c.keepPassing) || strings.Contains(kp.Detail, ";") {
				t.Fatalf("verdict %+v", v)
			}
			if !v.Passed && len(v.FailedPackages) != 1 {
				t.Errorf("failed packages %v", v.FailedPackages)
			}
		})
	}
}

// The gates don't ask for a package that only the holdout tests, though it
// has tests on the base.
func TestCheckHoldoutPackage(t *testing.T) {
	t.Parallel()
	const hidden = "package report\n\nimport \"testing\"\n\nfunc TestHidden(t *testing.T) { TestReport(t) }\n"
	h := validHoldout()
	h.Spec.Files = []LockedFile{{Path: "report/hidden_test.go", Source: "hidden/report_test.go", SHA256: sum(hidden)}}
	h.Spec.Tests = []PackageTests{{Package: "./report", Tests: []string{"TestHidden"}}}
	lh := writeHoldoutFiles(t, h, map[string]string{"hidden/report_test.go": hidden})
	task := fixtureTask()
	task.Spec.Tests.KeepPassing = nil
	task.Spec.Tests.Holdout = lh.SHA256
	f := newFixture(t, task, nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), Holdout: &lh})
	if !v.Passed || !v.Holdout.Passed {
		t.Fatalf("verdict %+v", v)
	}
}

// The code of a hand-in may change no file of the repository while its tests
// run, least of all one that its patch may not change.
func TestCheckChangedFiles(t *testing.T) {
	t.Parallel()
	const golden = `package report

import (
	"os"
	"testing"
)

func TestGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/line.golden")
	if err != nil {
		t.Fatal(err)
	}
	if got := Line("golden"); got != string(want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
`
	// atInit runs a statement in report's test binary, before its tests.
	atInit := func(do string) string {
		return "package report\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc init() {\n\tif testing.Testing() {\n\t\t" + do + "\n\t}\n}\n"
	}
	// A Line that only the golden file finds wrong.
	wrong := strings.Replace(reportGo, "{ return", "{\n\tif s == \"golden\" {\n\t\ts = \"wrong\"\n\t}\n\treturn", 1)
	wrong = strings.Replace(wrong, "+ s }", "+ s\n}", 1)
	for name, c := range map[string]struct {
		files   map[string]string
		changed string // what the keep-passing gate says the run changed, or none if it passes
	}{
		"a golden file": {map[string]string{"report/report.go": wrong,
			"report/init.go": atInit(`_ = os.WriteFile("testdata/line.golden", []byte(Line("golden")), 0o644)`)}, "report/testdata/line.golden"},
		"a locked test and another": {map[string]string{
			"report/init.go": atInit(`_, _ = os.Remove("../calc/add_test.go"), os.Truncate("../calc/calc_test.go", 13)`)}, "calc/add_test.go, calc/calc_test.go"},
		"other files": {map[string]string{
			"report/init.go": atInit(`_, _ = os.Remove("../go.mod"), os.WriteFile("../README.md", []byte("# fictive\n"), 0o644)`)}, "README.md, go.mod"},
		"a new file": {map[string]string{
			"report/init.go": atInit(`_ = os.WriteFile("out.txt", []byte("left behind"), 0o644)`)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fixtureTask(), nil)
			writeFiles(t, f.repo, map[string]string{"report/golden_test.go": golden, "report/testdata/line.golden": "result: golden"})
			git(t, f.repo, "add", "-A")
			git(t, f.repo, "commit", "-q", "-m", "golden")
			c.files["calc/calc.go"] = fixedCalc
			want := ""
			if c.changed != "" {
				want = "the run changed " + c.changed + ", and a hand-in's code may change no file of the repository while its tests run"
			}
			v := f.check(Input{Patch: f.patch(edits(c.files))})
			if kp := gate(t, v, GateKeepPassing); v.Passed != (want == "") || !gate(t, v, GateMustPass).Passed || kp.Passed != v.Passed || kp.Detail != want {
				t.Fatalf("verdict %+v", v)
			}
		})
	}
}

func TestCheckApply(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	v := f.check(Input{Patch: nil})
	if ap := gate(t, v, GateApply); v.Passed || ap.Passed || ap.Detail != "the hand-in changes nothing" || gateNames(v) != "apply" {
		t.Fatalf("empty hand-in: %+v", v)
	}
	// A patch written against another version of calc.go.
	stale := f.patch(func(dir string) {
		edits(map[string]string{"calc/calc.go": "package calc\n\nfunc Add(a, b int) int { return 0 }\n"})(dir)
		git(t, dir, "commit", "-q", "-am", "elsewhere")
		edits(map[string]string{"calc/calc.go": "package calc\n\nfunc Add(a, b int) int { return a + b }\n"})(dir)
	})
	v = f.check(Input{Patch: stale})
	if ap := gate(t, v, GateApply); v.Passed || ap.Passed || !strings.Contains(ap.Detail, "doesn't apply") {
		t.Fatalf("stale patch: %+v", v)
	}
	if _, err := f.tryCheck(Input{Patch: stale, Base: "no-such-ref"}); err == nil || !strings.Contains(err.Error(), "no-such-ref") {
		t.Errorf("unknown base: %v", err)
	}
	if _, err := f.tryCheck(Input{Head: "--output=/tmp/x"}); err == nil || !strings.Contains(err.Error(), "can't start with -") {
		t.Errorf("option as a revision: %v", err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if _, err := (Checker{TempDir: t.TempDir()}).Check(stopped, Input{Spec: f.spec, Repo: f.repo, Patch: stale}); !errors.Is(err, context.Canceled) {
		t.Errorf("a check that was stopped: %v", err)
	}
}

// A checkout goes to Work, so that go finds what it compiled there before. A
// second one beside it can't, and goes where they all go without Work.
func TestCheckoutAtWork(t *testing.T) {
	f := newFixture(t, fixtureTask(), nil)
	tmp, at := t.TempDir(), filepath.Join(t.TempDir(), "src")
	c := Checker{Work: at}
	for range 2 { // once the first is gone, the place is free again
		first, gone, err := c.checkout(t.Context(), f.repo, "HEAD", tmp)
		if err != nil || first != at {
			t.Fatalf("the first checkout is at %s (%v), want %s", first, err, at)
		}
		second, alsoGone, err := c.checkout(t.Context(), f.repo, "HEAD", tmp)
		if err != nil || second != filepath.Join(tmp, "work") {
			t.Fatalf("a second checkout is at %s (%v), want one in %s", second, err, tmp)
		}
		for _, work := range []string{first, second} {
			if b, err := os.ReadFile(filepath.Join(work, "calc", "calc.go")); err != nil || string(b) != brokenCalc {
				t.Errorf("the checkout at %s has %q (%v)", work, b, err)
			}
		}
		gone()
		alsoGone()
		for _, work := range []string{first, second} {
			if _, err := os.Lstat(work); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the checkout at %s is still there: %v", work, err)
			}
		}
	}
	// What stands there is somebody's, and stays.
	if err := os.WriteFile(at, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if work, gone, err := c.checkout(t.Context(), f.repo, "HEAD", tmp); err != nil || work == at {
		t.Errorf("with a file at Work, the checkout is at %s (%v)", work, err)
	} else {
		gone()
	}
	if b, err := os.ReadFile(at); err != nil || string(b) != "mine" {
		t.Errorf("the file at Work is %q now (%v)", b, err)
	}
}

// Checks that run at once in one repository share its list of worktrees,
// and git can drop one from it that another check is only just adding. A
// check tries again then, and never prunes the list, which would do that to
// another check. Where git can never add one, as in a sandbox that keeps .git as
// it is, the check works in a clone, and says what git said if there can't be one
// either. Not parallel, as the test runs a script it has just written.
func TestCheckAddsItsWorktreeAgain(t *testing.T) {
	f := newFixture(t, fixtureTask(), nil)
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	wrong := f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(brokenCalc, "a - b }", "a * b }", 1)}))
	for _, c := range []struct {
		name         string
		fails        int // so many of the first tries to add a worktree
		clones       bool
		patch        []byte
		passes       bool
		adds, shares int
		want         string
	}{
		{"twice", 2, true, patch, true, 4, 0, ""}, // two that fail, and one for each run of the tests
		{"always", 1000, true, patch, true, 2 * checkoutTries, 2, ""},
		{"always, and the change is wrong", 1000, true, wrong, false, checkoutTries, 1, ""},
		{"always, and nothing can be cloned", 1000, false, patch, false, checkoutTries, 1, "could not open 'worktrees/work/gitdir'"},
	} {
		dir, temp := t.TempDir(), t.TempDir()
		asked, was := filepath.Join(dir, "asked"), listed(t, filepath.Join(f.repo, ".git"))
		script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %[1]q
case "$*" in
*"worktree add"*)
  if [ "$(grep -c "worktree add" %[1]q)" -le %[2]d ]; then
    echo "fatal: could not open 'worktrees/work/gitdir' for writing: No such file or directory" >&2
    exit 128
  fi ;;
*"clone "*) %[3]t || exit 128 ;;
esac
exec git "$@"
`, asked, c.fails, c.clones)
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		v, err := Checker{TempDir: temp, Git: filepath.Join(dir, "git")}.Check(context.Background(), Input{Spec: f.spec, Repo: f.repo, Patch: c.patch})
		if c.want == "" && (err != nil || v.Passed != c.passes) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("git fails %s: %+v, %v; want %v, %q", c.name, v, err, c.passes, c.want)
		}
		b, err := os.ReadFile(asked)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), "worktree add"); n != c.adds || strings.Contains(string(b), "worktree prune") {
			t.Errorf("git fails %s: added the worktree %d times, want %d, and never prune:\n%s", c.name, n, c.adds, b)
		}
		if n := strings.Count(string(b), "clone "); n != c.shares {
			t.Errorf("git fails %s: %d clones, want %d:\n%s", c.name, n, c.shares, b)
		}
		if left := listed(t, temp); len(left) != 0 {
			t.Errorf("git fails %s: left behind %q", c.name, left)
		}
		if is := listed(t, filepath.Join(f.repo, ".git")); c.shares > 0 && !slices.Equal(is, was) {
			t.Errorf("git fails %s: .git isn't as it was: %q, before %q", c.name, is, was)
		}
	}
	if wt := git(t, f.repo, "worktree", "list"); strings.Count(wt, "\n") != 0 {
		t.Errorf("worktrees left behind:\n%s", wt)
	}
}

// listed is every file and directory below dir.
func listed(t *testing.T, dir string) (paths []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err == nil && path != dir {
			paths = append(paths, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestCheckHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	ref := f.branch("fix", edits(map[string]string{"calc/calc.go": fixedCalc}))
	v := f.check(Input{Head: ref})
	if !v.Passed || v.Head != git(t, f.repo, "rev-parse", ref) || v.Base != git(t, f.repo, "rev-parse", "main") {
		t.Fatalf("verdict %+v", v)
	}
	if len(v.Patch.Changed) != 1 || v.Patch.Changed[0].Path != "calc/calc.go" || v.Patch.SHA256 == "" {
		t.Errorf("patch %+v", v.Patch)
	}
	// A hand-in branch that edits a test fails the same way a patch does.
	ref = f.branch("cheat", edits(map[string]string{"calc/calc.go": fixedCalc, "calc/calc_test.go": "package calc\n"}))
	if v := f.check(Input{Head: ref}); v.Passed || gate(t, v, GateScope).Passed {
		t.Fatalf("cheating branch: %+v", v)
	}
}

// A change has one id, however its patch was written and though its file has
// changed elsewhere since, so a pull request that makes a known fake's
// change can be told. Another change has another. The id is there before the
// scope gate, which refuses all of these.
func TestCheckChangeID(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	page := func(changed map[int]string) string {
		var b strings.Builder
		for i := range 40 {
			fmt.Fprintln(&b, firstOf(changed[i], fmt.Sprintf("line %d", i)))
		}
		return b.String()
	}
	save := func(dir, text string) {
		writeFiles(t, dir, map[string]string{"notes.txt": text})
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "-m", "notes")
	}
	save(f.repo, page(nil))
	change := edits(map[string]string{"notes.txt": page(map[int]string{20: "index 20", 30: "@@ 30"}), "new.txt": "new\n"})
	dir := f.clone(change)
	written := func(dir string, args ...string) []byte {
		return []byte(git(t, dir, append([]string{"diff", "--cached"}, args...)...) + "\n")
	}
	seen := map[string]string{}
	id := func(name string, in Input) string {
		t.Helper()
		v := f.check(in)
		if gate(t, v, GateScope).Passed || v.Patch.ChangeID == "" || v.Patch.ChangeID == v.Patch.SHA256 {
			t.Fatalf("%s: verdict %+v", name, v)
		}
		if same := seen[v.Patch.SHA256]; same != "" {
			t.Fatalf("%s's patch is %s's", name, same)
		}
		seen[v.Patch.SHA256] = name
		return v.Patch.ChangeID
	}
	want := id("git's own words", Input{Patch: written(dir)})
	for name, in := range map[string]Input{
		"less around each hunk":   {Patch: written(dir, "-U1", "--full-index")},
		"both hunks in one":       {Patch: written(dir, "-U9")},
		"other prefixes, a stat":  {Patch: written(dir, "--src-prefix=x/", "--dst-prefix=y/", "--patch-with-stat")},
		"a pull request's branch": {Head: f.branch("change", change)},
	} {
		if got := id(name, in); got != want {
			t.Errorf("%s: another id", name)
		}
	}
	for name, other := range map[string]func(string){
		"one character more": edits(map[string]string{"notes.txt": page(map[int]string{20: "index 20.", 30: "@@ 30"}), "new.txt": "new\n"}),
		"another character":  edits(map[string]string{"notes.txt": page(map[int]string{20: "index 20", 30: "@@ 31"}), "new.txt": "new\n"}),
		"a file less":        edits(map[string]string{"notes.txt": page(map[int]string{20: "index 20", 30: "@@ 30"})}),
		"a file's mode": func(dir string) {
			change(dir)
			if err := os.Chmod(filepath.Join(dir, "new.txt"), 0o755); err != nil {
				t.Error(err)
			}
		},
	} {
		if got := id(name, Input{Patch: written(f.clone(other))}); got == want {
			t.Errorf("%s: the same id", name)
		}
	}

	// The file changes elsewhere, and the hunks move.
	save(f.repo, "a new line\n"+page(map[int]string{5: "changed since"}))
	clear(seen)
	if got := id("on a newer base", Input{Patch: written(dir)}); got != want {
		t.Error("the change has another id on a newer base")
	}
}

func TestCheckRefusesEditedLockedTest(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	src := filepath.Join(f.spec.Dir, "tests", "add_test.go")
	if err := os.WriteFile(src, []byte(strings.Replace(lockedAdd, "{10, 5, 15}", "", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.tryCheck(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if !errors.Is(err, ErrSpec) {
		t.Fatalf("Check = %v, want ErrSpec", err)
	}
	// It's the spec's fault, which a contributor may read about, not a
	// holdout's.
	if isHoldoutError(err) {
		t.Fatalf("Check = %v, a HoldoutError", err)
	}
}

// The tests a hand-in brings run without the caller's environment, so a
// token in it can't leak, and without the network for modules.
func TestCheckScrubsEnvironment(t *testing.T) {
	t.Setenv("SECRET_TOKEN", "hunter2")
	envTest := `package calc

import (
	"os"
	"testing"
)

func TestEnv(t *testing.T) {
	if v := os.Getenv("SECRET_TOKEN"); v != "" {
		t.Errorf("SECRET_TOKEN = %q", v)
	}
	if v := os.Getenv("GOPROXY"); v != "off" {
		t.Errorf("GOPROXY = %q", v)
	}
	if v := os.Getenv("GOFLAGS"); v != "" {
		t.Errorf("GOFLAGS = %q", v)
	}
}
`
	task := fixtureTask()
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/env_test.go", Source: "tests/env_test.go", SHA256: sum(envTest)})
	task.Spec.Tests.MustPass[0].Tests = append(task.Spec.Tests.MustPass[0].Tests, "TestEnv")
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/env_test.go": envTest})
	t.Setenv("GOFLAGS", "-mod=mod")
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if !v.Passed {
		t.Fatalf("verdict %+v", v)
	}
}

// A must-pass test that skips, say for want of a database the check
// didn't provide, doesn't count as passing. Checker.Env provides it.
func TestCheckSkipDoesntCount(t *testing.T) {
	t.Parallel()
	dbTest := `package calc

import (
	"os"
	"testing"
)

func TestWithDB(t *testing.T) {
	if os.Getenv("FIXTURE_DB") == "" {
		t.Skip("FIXTURE_DB not set")
	}
}
`
	task := fixtureTask()
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/db_test.go", Source: "tests/db_test.go", SHA256: sum(dbTest)})
	task.Spec.Tests.MustPass[0].Tests = append(task.Spec.Tests.MustPass[0].Tests, "TestWithDB")
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/db_test.go": dbTest})
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	v := f.check(Input{Patch: patch})
	mp := gate(t, v, GateMustPass)
	if v.Passed || mp.Passed || !strings.Contains(mp.Detail, "./calc TestWithDB was skipped, and a skip doesn't count") {
		t.Fatalf("verdict %+v", v)
	}
	if r := v.Tests[1]; r.Result != "skip" || !strings.Contains(r.Output, "FIXTURE_DB not set") {
		t.Errorf("TestWithDB %+v", r)
	}
	ctx := context.Background()
	v, err := Checker{TempDir: t.TempDir(), Env: []string{"FIXTURE_DB=1"}}.Check(ctx, Input{Spec: f.spec, Repo: f.repo, Patch: patch})
	if err != nil || !v.Passed {
		t.Fatalf("with FIXTURE_DB: %+v, %v", v, err)
	}
}

func TestResolve(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	ref := f.branch("fix", edits(map[string]string{"calc/calc.go": fixedCalc}))
	// The base moves on after the hand-in branched off it.
	git(t, f.repo, "checkout", "-q", "main")
	writeFiles(t, f.repo, map[string]string{"README.md": "# fixture, moved on\n"})
	git(t, f.repo, "commit", "-q", "-am", "moved on")
	ctx := context.Background()
	c := Checker{}

	r, err := c.Resolve(ctx, Input{Spec: f.spec, Repo: f.repo, Head: ref})
	if err != nil || r.Base != git(t, f.repo, "rev-parse", "main") || r.Head != git(t, f.repo, "rev-parse", ref) {
		t.Fatalf("%+v, %v", r, err)
	}
	// The patch is the hand-in's change since it branched off, not its
	// difference from the base, which would undo the base's new commit.
	if p := string(r.Patch); !strings.Contains(p, "calc/calc.go") || strings.Contains(p, "README.md") {
		t.Errorf("patch:\n%s", p)
	}
	if v := f.check(Input{Head: ref}); !v.Passed {
		t.Errorf("a hand-in from an older base: %+v", v.Gates)
	}

	// A patch is the patch.
	patch := []byte("diff --git a/x b/x\n")
	if r, err := c.Resolve(ctx, Input{Spec: f.spec, Repo: f.repo, Patch: patch}); err != nil || string(r.Patch) != string(patch) || r.Head != "" {
		t.Errorf("a patch: %+v, %v", r, err)
	}
	unrelated := filepath.Join(t.TempDir(), "other")
	git(t, f.repo, "worktree", "add", "-q", "--orphan", "-b", "orphan", unrelated)
	writeFiles(t, unrelated, map[string]string{"x.txt": "x\n"})
	git(t, unrelated, "add", "-A")
	git(t, unrelated, "commit", "-q", "-m", "unrelated")
	for want, in := range map[string]Input{
		"base nope":     {Base: "nope", Head: ref},
		"head nope":     {Head: "nope"},
		"no merge base": {Head: "orphan"},
	} {
		in.Spec, in.Repo = f.spec, f.repo
		if _, err := c.Resolve(ctx, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}
