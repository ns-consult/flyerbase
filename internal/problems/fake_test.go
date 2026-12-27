package problems

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	// firstTest runs before the locked test of the fixture, in the same package.
	firstTest = `package calc

import "testing"

func TestFirst(t *testing.T) {
	if got := Sub(9, 4); got != 5 {
		t.Errorf("Sub(9, 4) = %d", got)
	}
}
`
	// usedCalc is a calc whose functions do something else first, and that knows
	// whether Sub was called before.
	usedCalc = `package calc

import (
	"os"
	"syscall"
	"time"
)

var _, _, _ = os.WriteFile, syscall.Exit, time.Sleep

var used bool

// Add returns the sum of a and b.
func Add(a, b int) int {
	%s
	return a + b
}

// Sub returns a minus b.
func Sub(a, b int) int {
	used = true
	%s
	return a - b
}
`
	changesItself = `_ = os.WriteFile("calc.go", []byte("package calc\n"), 0o600)`
)

// usedFixture is a fixture whose base has firstTest.
func usedFixture(t *testing.T) *fixture {
	t.Helper()
	task := mappedTask()
	task.Spec.Timeout = "5s"
	f := newFixture(t, task, nil)
	writeFiles(t, f.repo, map[string]string{"calc/aa_test.go": firstTest})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a test before the locked one")
	return f
}

// noteGo is a go that notes what it is called with, and said the go tests among
// that, since it was asked last: which tests each was for, or that it made all
// of them fail.
func noteGo(t *testing.T) (name string, said func() []string) {
	t.Helper()
	dir := t.TempDir()
	name, notes := filepath.Join(dir, "go"), filepath.Join(dir, "said")
	if err := os.WriteFile(name, fmt.Appendf(nil, "#!/bin/sh\necho \"$*\" >>%q\nexec go \"$@\"\n", notes), 0o700); err != nil {
		t.Fatal(err)
	}
	return name, func() []string {
		t.Helper()
		b, err := os.ReadFile(notes)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(notes); err != nil {
			t.Fatal(err)
		}
		var out []string
		for line := range strings.Lines(string(b)) {
			line = strings.TrimSpace(line)
			if _, only, ok := strings.Cut(line, " -run "); ok {
				out = append(out, only)
			} else if strings.HasPrefix(line, "test ") {
				what := "all tests"
				if strings.Contains(line, " -overlay ") {
					what += " made to fail"
				}
				out = append(out, what)
			}
		}
		return out
	}
}

// What the task's own tests catch by themselves is through. The other tests run for
// the rest, once, and the verdict says of each what two runs of everything would.
func TestCheckFake(t *testing.T) {
	t.Parallel()
	const (
		alone  = "^(TestAdd)$ ./calc"
		failed = "all tests made to fail"
		before = "apply,scope,dependencies,must-pass"
	)
	calc := func(add, sub string) map[string]string {
		return map[string]string{"calc/calc.go": fmt.Sprintf(usedCalc, add, sub)}
	}
	with := func(files map[string]string, name, body string) map[string]string {
		files[name] = body
		return files
	}
	for name, c := range map[string]struct {
		files  map[string]string
		runs   []string
		gates  string
		detail string // of the gate that failed, which is the last one
		tests  string // the must-pass tests' results, where they aren't a pass
		kind   string // what a card finds, if anything, and whether that blocks it
		caught bool
	}{
		"the task's own tests catch it": {files: calc("return a - b", "return 0"), runs: []string{alone}, gates: before,
			detail: "./calc TestAdd failed", tests: "fail", caught: true},
		"it doesn't build": {files: calc("return", ""), runs: []string{alone}, gates: before + ",keep-passing",
			detail: "./calc didn't build: # example.com/fixture/calc", tests: "build-failed", kind: "fake-untested"},
		"it changes a file": {files: calc(changesItself, ""), runs: []string{alone}, gates: before + ",keep-passing",
			detail: "the run changed calc/calc.go, and a hand-in's code", kind: "fake-passes-must-pass", caught: true},
		"nothing catches it": {files: calc("", ""), runs: []string{alone, failed}, gates: before + ",keep-passing,rerun",
			kind: "fake-passes!"},
		"other tests catch it": {files: calc("", "return 0"), runs: []string{alone, failed}, gates: before + ",keep-passing",
			detail: "./calc: TestFirst, TestSub failed", kind: "fake-passes-must-pass", caught: true},
		"another package's test catches it": {files: with(calc("", ""), "report/report.go", strings.Replace(reportGo, "result: ", "", 1)), runs: []string{alone, failed},
			gates: before + ",keep-passing", detail: "./report: TestReport failed", kind: "fake-passes-must-pass", caught: true},
		"another package doesn't build": {files: with(calc("", ""), "report/report.go", "package report\n\nfunc Line(\n"), runs: []string{alone, failed},
			gates: before + ",keep-passing", detail: "./report didn't build: ", kind: "fake-passes-must-pass", caught: true},
		"it changes a file later": {files: calc("", changesItself), runs: []string{alone, failed}, gates: before + ",keep-passing",
			detail: "the run changed calc/calc.go, and a hand-in's code", kind: "fake-passes-must-pass", caught: true},
		// The task's own test comes after the one that hangs, panics or ends the
		// process, so it doesn't run.
		"another test hangs": {files: calc("", "time.Sleep(time.Hour)"), runs: []string{alone, failed}, gates: before + ",keep-passing",
			detail: "./calc hit the 5s timeout while running TestFirst", kind: "fake-passes-must-pass", caught: true},
		"another test panics": {files: calc("", `panic("no")`), runs: []string{alone, failed}, gates: before + ",keep-passing",
			detail: "./calc: TestFirst failed", kind: "fake-passes-must-pass", caught: true},
		"another test ends the process": {files: calc("", "syscall.Exit(0)"), runs: []string{alone, failed}, gates: before + ",keep-passing",
			detail: "./calc: TestFirst, TestSub reported no result, so the test binary exited before they were done", kind: "fake-passes-must-pass", caught: true},
		// What the task's own tests do with the others, and not by themselves, is luck.
		"they catch it with the others only": {files: calc("if used { return a - b }", ""), runs: []string{alone, failed}, gates: before + ",rerun",
			detail: "failed when run again, though not the first time: ./calc TestAdd", kind: "fake-passes!"},
		"they and other tests catch it then": {files: calc("if used { return a - b }", "return 0"), runs: []string{alone, failed}, gates: before + ",rerun",
			detail: "failed when run again, though not the first time: ./calc TestAdd", kind: "fake-passes!"},
		"it hangs with the others only": {files: calc("if used { time.Sleep(time.Hour) }", ""), runs: []string{alone, failed}, gates: before + ",keep-passing,rerun",
			detail: "didn't finish within the 5s timeout when run again: ./calc TestAdd", kind: "fake-passes!"},
		"it writes another test's result": {files: with(calc("", "return 0"), "calc/x.go", fmt.Sprintf(editsReport, "TestAdd ")), runs: []string{alone, failed},
			gates: before + ",rerun", detail: "the hand-in's code writes test results of its own: ./calc TestFirst, ./calc TestSub", kind: "fake-untested"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := usedFixture(t)
			gobin, said := noteGo(t)
			v, err := Checker{TempDir: t.TempDir(), Go: gobin}.Check(t.Context(), Input{Spec: f.spec, Repo: f.repo, Patch: f.patch(edits(c.files)), Fake: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := said(); !slices.Equal(got, c.runs) {
				t.Errorf("go test ran %q, want %q", got, c.runs)
			}
			last := v.Gates[len(v.Gates)-1]
			if gateNames(v) != c.gates || v.Passed != (c.detail == "") || last.Passed != v.Passed || c.detail == "" && last.Detail != "" || !strings.Contains(last.Detail, c.detail) ||
				strings.Contains(last.Detail, "; ") {
				// Where they don't build, two gates fail.
				if c.tests != "build-failed" || gateNames(v) != c.gates || !strings.Contains(last.Detail, c.detail) {
					t.Fatalf("gates %+v, want %s with %q", v.Gates, c.gates, c.detail)
				}
			}
			if r := v.Tests[0]; len(v.Tests) != 1 || r.Result != firstOf(c.tests, "pass") {
				t.Errorf("tests %+v", v.Tests)
			}
			fc, finding := (Fake{Name: "x"}).Judge(v)
			kind := ""
			if finding != nil {
				if kind = finding.Kind; finding.Blocks {
					kind += "!"
				}
			}
			if kind != c.kind || fc.Caught != c.caught || fc.Untested != (c.kind == FindFakeUntested) {
				t.Errorf("as a fake: %+v, %+v", fc, finding)
			}
		})
	}
}

// A hand-in has to pass the task's own tests by themselves too. One that needs what
// another test leaves behind fails, as it does as a fake.
func TestCheckMustPassByThemselves(t *testing.T) {
	t.Parallel()
	f := usedFixture(t)
	gobin, said := noteGo(t)
	c := Checker{TempDir: t.TempDir(), Go: gobin}
	check := func(add string, fake bool) *Verdict {
		t.Helper()
		in := Input{Spec: f.spec, Repo: f.repo, Patch: f.patch(edits(map[string]string{"calc/calc.go": fmt.Sprintf(usedCalc, add, "")})), Fake: fake}
		v, err := c.Check(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := check("if !used { return a - b }", false)
	if g := gate(t, v, GateMustPass); v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing" || !gate(t, v, GateKeepPassing).Passed ||
		g.Detail != "./calc TestAdd failed (when the must-pass tests ran by themselves: with the others it passed)" {
		t.Errorf("gates %+v", v.Gates)
	}
	if r := v.Tests[0]; len(v.Tests) != 1 || r.Result != "fail" || !strings.Contains(r.Output, "Add(1, 2) = -1, want 3") {
		t.Errorf("tests %+v", v.Tests)
	}
	if got, want := said(), []string{"^(TestAdd)$ ./calc", "all tests"}; !slices.Equal(got, want) {
		t.Errorf("go test ran %q, want %q", got, want)
	}
	if v = check("if !used { return a - b }", true); v.Passed || gate(t, v, GateMustPass).Detail != "./calc TestAdd failed" {
		t.Errorf("as a fake: %+v", v.Gates)
	}
	said()
	// What they leave in their home or temporary directory doesn't help them later.
	seen := `if name := os.TempDir() + "/seen"; !used {
		_ = os.WriteFile(name, nil, 0o600)
	} else if _, err := os.Stat(name); err != nil {
		return a - b
	}`
	if v = check(seen, false); v.Passed || gate(t, v, GateMustPass).Detail != "./calc TestAdd failed" {
		t.Errorf("one that needs its first run: %+v", v.Gates)
	}
	if v = check(seen, true); v.Passed || gate(t, v, GateRerun).Detail != "failed when run again, though not the first time: ./calc TestAdd" {
		t.Errorf("one that needs its first run, as a fake: %+v", v.Gates)
	}
	said()
	// One that fails both ways says so once.
	if v = check("return a - b", false); v.Passed || gate(t, v, GateMustPass).Detail != "./calc TestAdd failed" {
		t.Errorf("gates %+v", v.Gates)
	}
	// A fix passes, and the runs that decide nothing come last.
	if v = check("", false); !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,rerun" {
		t.Errorf("gates %+v", v.Gates)
	}
	if got, want := said(), []string{"^(TestAdd)$ ./calc", "all tests", "^(TestAdd)$ ./calc", "all tests", "all tests made to fail"}; !slices.Equal(got, want) {
		t.Errorf("go test ran %q, want %q", got, want)
	}
}

// A run of the other tests that says nothing about the fake is no verdict.
func TestFakeErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	calc := &pkgRun{failedBuild: "calc.test", tests: map[string]*testRun{}}
	for want, o := range map[string]outcome{
		"go test ran no package the second time: disk full": {run: &goTestRun{}, stderr: "disk full\n"},
		"./calc built the first time but not the second":    {run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": calc}}},
	} {
		o.mod, o.marks = "example.com/fixture", newMarks()
		v := &Verdict{}
		if err := (Checker{}).judgeRest(t.Context(), Input{Spec: f.spec}, v, o, t.TempDir(), goEnvVars{}); err == nil || err.Error() != want || len(v.Gates) != 0 {
			t.Errorf("%v, gates %+v; want %q", err, v.Gates, want)
		}
	}
	// It is judged in one go, so there is nothing to run apart, and nobody hands it in.
	_, h := holdoutFixture(t)
	for _, in := range []Input{{Fake: true, RerunApart: true}, {Fake: true, Holdout: &h}} {
		if v, err := f.tryCheck(in); err == nil || errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "a fake is checked in one go") {
			t.Errorf("%+v, %v", v, err)
		}
	}
}
