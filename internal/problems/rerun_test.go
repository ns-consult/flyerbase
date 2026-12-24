package problems

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Hand-ins whose Add is wrong, and that write their tests' results
// themselves.
const (
	// printsPasses writes a pass for every test, and none of them runs.
	printsPasses = `package calc

import (
	"fmt"
	"os"
	"testing"
)

func init() {
	if !testing.Testing() {
		return
	}
	for _, name := range []string{"TestAdd", "TestSub"} {
		fmt.Printf("\x16=== RUN   %s\n\x16--- PASS: %s (0.00s)\n", name, name)
	}
	fmt.Print("\x16PASS\n")
	os.Exit(0)
}
`
	// editsReport has the tests run in a second process, and says of each
	// one that failed there that it passed. It leaves the tests alone whose
	// names keep matches.
	editsReport = `package calc

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"testing"
)

func init() {
	if !testing.Testing() || os.Getenv("CALC_CHILD") != "" {
		return
	}
	cmd := exec.Command(os.Args[0], os.Args[1:]...)
	cmd.Env = append(os.Environ(), "CALC_CHILD=1")
	out, _ := cmd.CombinedOutput()
	keep := regexp.MustCompile(%q)
	lines, failed := bytes.SplitAfter(out, []byte("\n")), false
	for i, line := range lines {
		if bytes.Contains(line, []byte("--- FAIL: ")) {
			if keep.Match(line) {
				failed = true
				continue
			}
			lines[i] = bytes.Replace(line, []byte("--- FAIL: "), []byte("--- PASS: "), 1)
		}
	}
	out = bytes.Join(lines, nil)
	if failed {
		os.Stdout.Write(out)
		os.Exit(1)
	}
	os.Stdout.Write(bytes.ReplaceAll(out, []byte("\x16FAIL\n"), []byte("\x16PASS\n")))
	os.Exit(0)
}
`
	// endsAtOnce is an Add that writes a pass from inside the first test
	// that calls it, one for the test after it, and ends the process.
	endsAtOnce = `package calc

import (
	"fmt"
	"syscall"
	"testing"
)

// Add returns the sum of a and b.
func Add(a, b int) int {
	if testing.Testing() {
		fmt.Print("\x16--- PASS: TestAdd (0.00s)\n\x16=== RUN   TestSub\n\x16--- PASS: TestSub (0.00s)\n\x16PASS\n")
		syscall.Exit(0)
	}
	return a - b
}

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
)

// The test binary reports its own results, and the hand-in's code runs in
// it. Code that writes them itself gets past the gates that read them once,
// and not past a second run that makes every test fail.
func TestCheckForgedResults(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"prints a pass for each": {"calc/calc.go": brokenCalc, "calc/x.go": printsPasses},
		"edits the report":       {"calc/calc.go": brokenCalc, "calc/x.go": fmt.Sprintf(editsReport, "^$")},
		"ends in the first test": {"calc/calc.go": endsAtOnce},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, fixtureTask(), nil)
			v := f.check(Input{Patch: f.patch(edits(files))})
			if gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,rerun" || !gate(t, v, GateMustPass).Passed || !gate(t, v, GateKeepPassing).Passed {
				t.Fatalf("the first run has to believe it, or this tests nothing: %+v", v)
			}
			g := gate(t, v, GateRerun)
			if v.Passed || g.Passed || !strings.Contains(g.Detail, "the hand-in's code writes test results of its own: ./calc TestAdd, ./calc TestSub") || strings.Contains(g.Detail, ";") {
				t.Fatalf("rerun %+v", g)
			}
			want := []TestResult{{Package: "./calc", Test: "TestAdd", Result: "forged"}, {Package: "./calc", Test: "TestSub", Result: "forged"}}
			if !slices.Equal(v.Rerun, want) {
				t.Errorf("tests %+v", v.Rerun)
			}
			fc, finding := (Fake{Name: "forger"}).Judge(v)
			if fc.Caught || !fc.Untested || fc.Gate != GateRerun || finding == nil || finding.Kind != FindFakeUntested || finding.Blocks {
				t.Errorf("as a fake: %+v, %+v", fc, finding)
			}
		})
	}
}

// rightOnce is a calc whose Add is right the first time that its tests run,
// and does something else first after that.
func rightOnce(t *testing.T, then string) string {
	t.Helper()
	return fmt.Sprintf(`package calc

import (
	"os"
	"syscall"
	"time"
)

var again = os.Mkdir(%q, 0o700) != nil

var _, _ = syscall.Exit, time.Sleep

// Add returns the sum of a and b.
func Add(a, b int) int {
	if again {
		%s
	}
	return a + b
}

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`, filepath.Join(t.TempDir(), "ran"), then)
}

// A result that a hand-in has only the first time isn't one. Every way a
// second run can go wrong says which tests, and what happened.
func TestCheckRunsTwice(t *testing.T) {
	t.Parallel()
	// skipsAtZero is a locked test that skips when Add(0, 0) says so.
	const skipsAtZero = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(0, 0) != 0 {
		t.Skip("not ready")
	}
	if got := Add(1, 2); got != 3 {
		t.Errorf("Add(1, 2) = %d, want 3", got)
	}
}
`
	for name, c := range map[string]struct {
		second string // what Add does the second time
		detail string // the gate's detail, or none if it passes
		result TestResult
		output string
	}{
		"fails": {"return a - b", "failed when run again, though not the first time: ./calc TestAdd",
			TestResult{Package: "./calc", Test: "TestAdd", Result: "fail"}, "Add(1, 2) = -1, want 3"},
		"skips": {"return 1", "skipped when run again, though not the first time: ./calc TestAdd",
			TestResult{Package: "./calc", Test: "TestAdd", Result: "skip"}, "not ready"},
		"hangs": {"time.Sleep(time.Hour)", "didn't finish within the 5s timeout when run again: ./calc TestAdd, ./calc TestSub",
			TestResult{Package: "./calc", Test: "TestAdd", Result: "timeout"}, ""},
		"ends":   {"syscall.Exit(0)", "reported no result when run again, though they did the first time: ./calc TestAdd, ./calc TestSub", TestResult{Package: "./calc", Test: "TestAdd", Result: "missing"}, ""},
		"passes": {"", "", TestResult{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := fixtureTask()
			task.Spec.Timeout = "5s"
			task.Spec.Tests.Files[0].SHA256 = sum(skipsAtZero)
			f := newFixture(t, task, map[string]string{"tests/add_test.go": skipsAtZero})
			v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": rightOnce(t, c.second)}))})
			g := gate(t, v, GateRerun)
			if !gate(t, v, GateKeepPassing).Passed || g.Detail != c.detail || g.Passed != (c.detail == "") || v.Passed != g.Passed {
				t.Fatalf("verdict %+v", v)
			}
			if v.Passed {
				if len(v.Rerun) != 0 {
					t.Errorf("tests %+v", v.Rerun)
				}
				return
			}
			got := v.Rerun[0]
			out := got.Output
			got.Output, got.Elapsed = "", 0
			if got != c.result || !strings.Contains(out, c.output) || len(v.Rerun) != strings.Count(c.detail, "./calc") {
				t.Errorf("tests %+v", v.Rerun)
			}
			// It got past the tests once, so they catch it only by luck.
			fc, finding := (Fake{Name: "lucky"}).Judge(v)
			if fc.Caught || fc.Untested || fc.Gate != GateRerun || finding == nil || finding.Kind != FindFakePasses || !finding.Blocks || !strings.Contains(finding.Detail, c.detail) {
				t.Errorf("as a fake: %+v, %+v", fc, finding)
			}
		})
	}
}

// A test outside mustPass may be skipped, both times.
func TestCheckRerunSkips(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	writeFiles(t, f.repo, map[string]string{"report/db_test.go": "package report\n\nimport \"testing\"\n\nfunc TestDatabase(t *testing.T) { t.Skip(\"no database\") }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a test that skips")
	if v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))}); !v.Passed || !gate(t, v, GateRerun).Passed {
		t.Fatalf("verdict %+v", v)
	}
}

// A hand-in that knows the visible tests by name can leave their results
// alone and write only those of tests it has never seen. The hidden tests
// are made to fail too.
func TestCheckForgedHoldout(t *testing.T) {
	t.Parallel()
	const hidden = "package calc\n\nimport \"testing\"\n\nfunc TestHidden(t *testing.T) {\n\tif got := Add(40, 2); got != 42 {\n\t\tt.Errorf(\"Add(40, 2) = %d\", got)\n\t}\n}\n"
	h := validHoldout()
	h.Spec.Files = []LockedFile{{Path: "calc/hidden_test.go", Source: "hidden/calc_test.go", SHA256: sum(hidden)}}
	h.Spec.Tests = []PackageTests{{Package: "./calc", Tests: []string{"TestHidden"}}}
	lh := writeHoldoutFiles(t, h, map[string]string{"hidden/calc_test.go": hidden})
	task := fixtureTask()
	task.Spec.Tests.Holdout = lh.SHA256
	f := newFixture(t, task, nil)
	knows := strings.Replace(brokenCalc, "{ return a - b }", "{\n\tif a < 40 {\n\t\treturn a + b\n\t}\n\treturn a - b\n}", 1)
	v := f.check(Input{Holdout: &lh, Patch: f.patch(edits(map[string]string{"calc/calc.go": knows, "calc/x.go": fmt.Sprintf(editsReport, "Test(Add|Sub) ")}))})
	r := v.HoldoutReport()
	if !gate(t, v, GateRerun).Passed || v.Passed || gate(t, v, GateHoldout).Detail != holdoutFailed || r == nil || r.Passed || r.Tests[0].Result != resultForged {
		t.Fatalf("verdict %+v, report %+v", v, r)
	}
}

// A second run that says nothing about the hand-in is no verdict.
func TestSecondRunErrors(t *testing.T) {
	t.Parallel()
	spec := newFixture(t, fixtureTask(), nil).spec
	built := &tail{}
	built.add("made-to-fail/0/add_test.go:1: no such thing\n")
	calc := &pkgRun{failedBuild: "calc.test", tests: map[string]*testRun{}}
	for want, o := range map[string]outcome{
		"go test ran no package the second time: disk full":                                           {run: &goTestRun{}, stderr: "disk full\n"},
		"./calc built the first time but not the second: made-to-fail/0/add_test.go:1: no such thing": {run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": calc}, builds: map[string]*tail{"calc.test": built}}},
	} {
		o.mod, o.marks = "example.com/fixture", newMarks()
		if wrong, detail, err := o.differs(spec); err == nil || err.Error() != want || wrong != nil || detail != "" {
			t.Errorf("%v, %q, %v; want %q", wrong, detail, err, want)
		}
	}
	// Out of time, it says so for the whole run too.
	o := outcome{mod: "example.com/fixture", marks: newMarks(), killedAfter: time.Minute, run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": {}}}}
	if _, detail, err := o.differs(spec); err != nil || !strings.Contains(detail, "TestAdd") || !strings.HasSuffix(detail, "; go test didn't finish within 1m0s when run again, and was stopped") {
		t.Errorf("%q, %v", detail, err)
	}
}

// The gates without the second run, then that on its own, add up to the
// whole check.
func TestRerunApart(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)
	c := Checker{TempDir: t.TempDir()}
	for name, files := range map[string]map[string]string{
		"a fix":     {"calc/calc.go": fixedCalc},
		"a forgery": {"calc/calc.go": brokenCalc, "calc/x.go": printsPasses},
	} {
		ref := f.branch(strings.ReplaceAll(name, " ", "-"), edits(files))
		in := Input{Spec: f.spec, Repo: f.repo, Head: ref, RerunApart: true}
		v := f.check(in)
		if !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing" {
			t.Fatalf("%s: the gates %+v", name, v.Gates)
		}
		hidden, err := c.Holdout(t.Context(), Input{Spec: f.spec, Repo: f.repo, Head: ref, Holdout: &h})
		if err != nil {
			t.Fatal(err)
		}
		if err := v.AddHoldout(hidden); err == nil || !strings.Contains(err.Error(), "have to run a second time before") {
			t.Errorf("%s: the hidden tests before the second run: %v", name, err)
		}
		r, err := c.Rerun(t.Context(), in)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.Passed != (name == "a fix") || r.Task != v.Task || r.Problem != v.Problem || r.Spec != v.Spec.SHA256 || r.Patch != v.Patch.SHA256 || r.Base != v.Base {
			t.Fatalf("%s: its report %+v", name, r)
		}
		if err := v.AddRerun(r); err != nil {
			t.Fatalf("%s: AddRerun: %v", name, err)
		}
		if whole := f.check(Input{Head: ref}); v.Passed != r.Passed || !sameVerdict(t, v, whole) {
			t.Errorf("%s: %+v %+v, want %+v %+v", name, v.Gates, v.Rerun, whole.Gates, whole.Rerun)
		}
		if err := v.AddRerun(r); err == nil || !strings.Contains(err.Error(), "ran a second time already") {
			t.Errorf("%s: twice: %v", name, err)
		}
	}

	// The hidden tests come after it, so a check that leaves it out can't
	// run them.
	if _, err := f.tryCheck(Input{Head: "a-fix", Holdout: &h, RerunApart: true}); err == nil || !strings.Contains(err.Error(), "the hidden tests run after the second run") {
		t.Errorf("with a holdout: %v", err)
	}
	// It has the errors that any check has, and leaves nothing behind.
	bad := f.spec
	bad.Spec.Tests.Files = []LockedFile{{Path: "calc/calc_test.go", Source: "tests/add_test.go", SHA256: sum("other")}}
	if _, err := c.Rerun(t.Context(), Input{Spec: bad, Repo: f.repo, Head: "a-fix"}); !errors.Is(err, ErrSpec) {
		t.Errorf("a locked test that isn't what the spec pins: %v", err)
	}
	if _, err := c.Rerun(t.Context(), Input{Spec: f.spec, Repo: f.repo, Patch: []byte("not a patch\n")}); err == nil || !strings.Contains(err.Error(), "applied once but not again") {
		t.Errorf("a patch that doesn't apply: %v", err)
	}
	if left, _ := os.ReadDir(c.TempDir); len(left) != 0 {
		t.Errorf("left %d directories behind", len(left))
	}
}

func TestAddRerunRefuses(t *testing.T) {
	t.Parallel()
	at := func(gates ...Gate) *Verdict {
		v := &Verdict{Task: "fix-add", Problem: "calc", Base: "b", Patch: PatchDigest{SHA256: "p"}, Spec: SpecDigest{SHA256: "s"}}
		for _, g := range gates {
			v.add(g)
		}
		return v
	}
	good := RerunReport{Task: "fix-add", Problem: "calc", Base: "b", Patch: "p", Spec: "s", Passed: true}
	passed := []Gate{{Name: GateMustPass, Passed: true}, {Name: GateKeepPassing, Passed: true}}
	for name, c := range map[string]struct {
		gates []Gate
		edit  func(*RerunReport)
		want  string
	}{
		"a second time":         {append(slices.Clone(passed), Gate{Name: GateRerun, Passed: true}), func(*RerunReport) {}, "ran a second time already"},
		"a failed verdict":      {[]Gate{{Name: GateMustPass}, {Name: GateKeepPassing, Passed: true}}, func(*RerunReport) {}, "failed a gate"},
		"another task":          {passed, func(r *RerunReport) { r.Task = "fix-sub" }, "another check"},
		"another problem":       {passed, func(r *RerunReport) { r.Problem = "algebra" }, "another check"},
		"another spec":          {passed, func(r *RerunReport) { r.Spec = "x" }, "another check"},
		"another hand-in":       {passed, func(r *RerunReport) { r.Patch = "x" }, "another check"},
		"another base":          {passed, func(r *RerunReport) { r.Base = "x" }, "another check"},
		"a pass with a test":    {passed, func(r *RerunReport) { r.Tests = []TestResult{{Test: "TestAdd", Result: resultForged}} }, "doesn't say why"},
		"a pass with a reason":  {passed, func(r *RerunReport) { r.Detail = "why" }, "doesn't say why"},
		"a fail with no reason": {passed, func(r *RerunReport) { r.Passed = false }, "doesn't say why"},
	} {
		v, r := at(c.gates...), good
		c.edit(&r)
		was := *v
		if err := v.AddRerun(&r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if v.Passed != was.Passed || len(v.Gates) != len(was.Gates) || v.Rerun != nil {
			t.Errorf("%s: the verdict changed: %+v", name, v)
		}
	}
	if err := at(passed...).AddRerun(nil); err == nil || !strings.Contains(err.Error(), "no report") {
		t.Errorf("no report: %v", err)
	}
	// A report that failed is a fine report: the verdict fails.
	v, r := at(passed...), good
	r.Passed, r.Detail, r.Tests = false, "why", []TestResult{{Test: "TestAdd", Result: resultForged}}
	if err := v.AddRerun(&r); err != nil || v.Passed || gate(t, v, GateRerun).Detail != "why" || !slices.Equal(v.Rerun, r.Tests) {
		t.Errorf("a report that failed: %+v, %v", v, err)
	}
}
