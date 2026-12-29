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

// rightFor is a calc whose Add is right the first few times that its tests run,
// and does something else first after that.
func rightFor(t *testing.T, runs int, then string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ran")
	return fmt.Sprintf(`package calc

import (
	"os"
	"syscall"
	"time"
)

var again = func() bool {
	for ran := %q; len(ran) < %d; ran += "x" {
		if os.Mkdir(ran, 0o700) == nil {
			return false
		}
	}
	return true
}()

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
`, dir, len(dir)+runs, then)
}

// A result that a hand-in has only before its tests are made to fail isn't one.
// Every way a second run can go wrong says which tests, and what happened.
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
		"ends": {"syscall.Exit(0)", "reported no result when run again, though they did the first time: ./calc TestAdd, ./calc TestSub", TestResult{Package: "./calc", Test: "TestAdd", Result: "missing"}, ""},
		"panics": {`panic("no more")`, "failed when run again, though not the first time: ./calc TestAdd; reported no result when run again, though they did the first time: ./calc TestSub",
			TestResult{Package: "./calc", Test: "TestAdd", Result: "fail"}, "panic: no more"},
		"passes": {"", "", TestResult{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := fixtureTask()
			task.Spec.Timeout = "5s"
			task.Spec.Tests.Files[0].SHA256 = sum(skipsAtZero)
			f := newFixture(t, task, map[string]string{"tests/add_test.go": skipsAtZero})
			// The must-pass tests run by themselves before that, and then all of them.
			v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": rightFor(t, 2, c.second)}))})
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
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if !v.Passed || !gate(t, v, GateRerun).Passed || skipsOf(v) != "./report TestDatabase" {
		t.Fatalf("verdict %+v", v)
	}
}

// skipsOf is a verdict's skipped tests on one line.
func skipsOf(v *Verdict) string {
	var out []string
	for _, s := range v.Skipped {
		out = append(out, s.Package+" "+strings.Join(s.Tests, " "))
	}
	return strings.Join(out, "; ")
}

const (
	// shortTests are tests of the base that may skip: two in short mode,
	// which the checker doesn't ask for, and two always.
	shortTests = `package calc

import "testing"

func TestBig(t *testing.T) {
	if testing.Short() {
		t.Skip("not in short mode")
	}
	if got := Add(20, 22); got != 42 {
		t.Errorf("Add(20, 22) = %d", got)
	}
}

func TestDatabase(t *testing.T) { t.Skip("no database") }

func TestParts(t *testing.T) {
	t.Run("big", func(t *testing.T) {
		if testing.Short() {
			t.Skip("not in short mode")
		}
		if got := Sub(42, 22); got != 20 {
			t.Errorf("Sub(42, 22) = %d", got)
		}
	})
	t.Run("database", func(t *testing.T) { t.Skip("no database") })
}
`
	// smallAdd is an Add that is wrong for the numbers of TestBig.
	smallAdd = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return min(a, 19) + b }

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
	// setsShort has the test binary run in short mode if a condition holds,
	// which can depend on whether this is the second run.
	setsShort = `package calc

import (
	"os"
	"strings"
	"testing"
)

func init() {
	wd, _ := os.Getwd()
	if again := strings.Contains(wd, "/rerun/"); testing.Testing() && (%s) {
		os.Args = append(os.Args, "-test.short")
	}
}
`
)

// shortFixture is a fixture whose base has shortTests.
func shortFixture(t *testing.T, task Task, locked map[string]string) *fixture {
	t.Helper()
	f := newFixture(t, task, locked)
	writeFiles(t, f.repo, map[string]string{"calc/short_test.go": shortTests})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "tests that may skip")
	return f
}

// A hand-in's code can have a test skip that it would fail. The checker runs
// the tests that skipped without the hand-in too, and one that runs there
// fails the hand-in.
func TestCheckNewlySkipped(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	patch := f.patch(edits(map[string]string{"calc/calc.go": smallAdd, "calc/x.go": fmt.Sprintf(setsShort, "again || !again")}))
	v := f.check(Input{Patch: patch})
	if got := skipsOf(v); got != "./calc TestBig TestDatabase TestParts/big TestParts/database" || !gate(t, v, GateKeepPassing).Passed {
		t.Fatalf("the first run has to pass, with tests skipped, or this tests nothing: %q %+v", got, v.Gates)
	}
	if g := gate(t, v, GateRerun); v.Passed || g.Detail != "skip with the hand-in, though they run without it: ./calc TestBig, ./calc TestParts/big" {
		t.Fatalf("rerun %+v", g)
	}
	if len(v.Rerun) != 2 {
		t.Fatalf("tests %+v", v.Rerun)
	}
	for i, name := range []string{"TestBig", "TestParts/big"} {
		if r := v.Rerun[i]; r.Package != "./calc" || r.Test != name || r.Result != "newly-skipped" || !strings.Contains(r.Output, "not in short mode") || strings.Contains(r.Output, "FAIL") {
			t.Errorf("tests[%d] %+v", i, r)
		}
	}
	fc, finding := (Fake{Name: "short"}).Judge(v)
	if !fc.Caught || fc.Untested || fc.Gate != GateRerun || finding == nil || finding.Kind != FindFakeMustPass || finding.Blocks || !strings.Contains(finding.Detail, "has other tests skip") {
		t.Errorf("as a fake: %+v, %+v", fc, finding)
	}

	// The same with the second run apart, which is told what skipped.
	in := Input{Spec: f.spec, Repo: f.repo, Patch: patch, RerunApart: true}
	first := f.check(in)
	r, err := Checker{TempDir: t.TempDir()}.Rerun(t.Context(), in, first.Skipped)
	if err != nil || first.AddRerun(r) != nil || !sameVerdict(t, first, v) {
		t.Errorf("apart: %+v, %v; want %+v", first, err, v)
	}
}

// The code can also wait for the second run to have a test skip.
func TestCheckSkipsTheSecondTime(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc, "calc/x.go": fmt.Sprintf(setsShort, "again")}))})
	if skipsOf(v) != "./calc TestDatabase TestParts/database" {
		t.Fatalf("skipped %q", skipsOf(v))
	}
	if g := gate(t, v, GateRerun); v.Passed || g.Detail != "skipped when run again, though not the first time: ./calc TestBig" {
		t.Fatalf("rerun %+v", g)
	}
	fc, finding := (Fake{Name: "later"}).Judge(v)
	if fc.Caught || finding == nil || finding.Kind != FindFakePasses {
		t.Errorf("as a fake: %+v, %+v", fc, finding)
	}

	// One that skipped the first time is said once, whatever it does the
	// second time.
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": smallAdd, "calc/x.go": fmt.Sprintf(setsShort, "!again")}))})
	if g := gate(t, v, GateRerun); v.Passed || g.Detail != "skip with the hand-in, though they run without it: ./calc TestBig, ./calc TestParts/big" || len(v.Rerun) != 2 || !strings.Contains(v.Rerun[0].Output, "Add(20, 22) = 41") {
		t.Fatalf("rerun %+v, tests %+v", g, v.Rerun)
	}
}

// A fake that the second run refused only because it has other tests skip was
// caught by those. When anything else is wrong with it, or nothing says what,
// luck caught it.
func TestJudgeRerun(t *testing.T) {
	t.Parallel()
	newly, failed := TestResult{Test: "TestSub", Result: resultNewlySkipped}, TestResult{Test: "TestAdd", Result: "fail"}
	for name, c := range map[string]struct {
		tests  []TestResult
		caught bool
		kind   string
	}{
		"it has a test skip":             {[]TestResult{newly, newly}, true, FindFakeMustPass},
		"it has one skip, and one fails": {[]TestResult{newly, failed}, false, FindFakePasses},
		"no test says why":               {nil, false, FindFakePasses},
	} {
		v := &Verdict{Rerun: c.tests}
		v.add(Gate{Name: GateRerun, Detail: "why"})
		if fc, f := (Fake{Name: "x"}).Judge(v); fc.Caught != c.caught || fc.Untested || f == nil || f.Kind != c.kind {
			t.Errorf("%s: %+v, %+v", name, fc, f)
		}
	}
}

// A test whose binary crashes has no result, nor do those after it, and the gates say why it
// crashed. What is kept of its output begins with that.
func TestCheckCrash(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	const why = "fatal error: sync: unlock of unlocked mutex"
	crash := func(does string) *Verdict {
		t.Helper()
		calc := strings.NewReplacer("package calc\n", "package calc\n\nimport \"sync\"\n", does, "new(sync.Mutex).Unlock()\n\t"+does).Replace(fixedCalc)
		return f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": calc}))})
	}
	v := crash("return a + b")
	if g := gate(t, v, GateMustPass); g.Passed || g.Detail != "./calc TestAdd reported no result, since the test binary crashed: "+why {
		t.Errorf("a must-pass test crashes: %+v", g)
	}
	if len(v.Tests) != 1 || v.Tests[0].Result != "missing" || !strings.Contains(v.Tests[0].Output, why+"\n") {
		t.Errorf("a must-pass test crashes: tests %+v", v.Tests)
	}
	v = crash("return a - b")
	if g := gate(t, v, GateMustPass); !g.Passed {
		t.Errorf("a test after it crashes: %+v", g)
	}
	if g := gate(t, v, GateKeepPassing); g.Passed || !strings.HasPrefix(g.Detail, "./calc: TestSub, ") ||
		!strings.HasSuffix(g.Detail, " reported no result, so the test binary exited before they were done: "+why) {
		t.Errorf("a test after it crashes: %+v", g)
	}
}

// The tests can also crash when they run again. Then the gate says why, and the test that the
// crash was in comes before those that only never got their turn.
func TestCheckCrashTheSecondTime(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	const why = "fatal error: sync: unlock of unlocked mutex"
	calc := strings.NewReplacer("package calc\n", "package calc\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"sync\"\n)\n",
		"return a - b", "if wd, _ := os.Getwd(); strings.Contains(wd, \"/rerun/\") {\n\t\tnew(sync.Mutex).Unlock()\n\t}\n\treturn a - b").Replace(fixedCalc)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": calc}))})
	g := gate(t, v, GateRerun)
	if v.Passed || !strings.HasPrefix(g.Detail, "reported no result when run again, though they did the first time: ") || !strings.HasSuffix(g.Detail, "; the test binary crashed: "+why) {
		t.Fatalf("rerun %+v", g)
	}
	if len(v.Rerun) < 2 || v.Rerun[0].Test != "TestSub" || v.Rerun[0].Result != "missing" || !strings.Contains(v.Rerun[0].Output, why+"\n") {
		t.Errorf("tests %+v", v.Rerun)
	}
}

// A check that never gets to its end has a verdict that fails, and it is for the same spec,
// base and patch as any other. As a fake it says nothing about the tests.
func TestUnfinished(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	full := f.check(Input{Patch: patch, Runner: "sandbox"})
	const why = "it ended the machine that its tests ran on"
	v, err := Unfinished(f.spec, Resolved{Base: full.Base, Head: "head", Patch: patch}, "sandbox", why)
	if err != nil {
		t.Fatal(err)
	}
	if v.Passed || !v.Unfinished || len(v.Gates) != 1 || v.Gates[0] != (Gate{Name: GateMustPass, Detail: why}) || len(v.Tests) > 0 {
		t.Errorf("the verdict is %+v", v)
	}
	if v.Task != full.Task || v.Problem != full.Problem || v.Base != full.Base || v.Head != "head" || v.Patch.SHA256 != full.Patch.SHA256 ||
		v.Spec.SHA256 != full.Spec.SHA256 || !slices.Equal(v.Spec.Tests, full.Spec.Tests) || v.Runner.Kind != "sandbox" || v.Runner.Image != full.Runner.Image ||
		v.Holdout != nil || v.Started.IsZero() || v.Finished.IsZero() || full.Unfinished {
		t.Errorf("the verdict is\n%+v, a whole check's\n%+v", v, full)
	}
	fc, finding := (Fake{Name: "hungry"}).Judge(v)
	if fc.Caught || !fc.Untested || fc.Detail != why || finding == nil || finding.Kind != FindFakeUntested || finding.Blocks ||
		finding.Detail != "Fake hungry never got to the end of its check, so it doesn't test the tests: "+why+"." {
		t.Errorf("as a fake: %+v, %+v", fc, finding)
	}

	pinned := f.spec
	pinned.Spec.Tests.Holdout, pinned.Spec.Tests.Image = "a holdout", "an image"
	if v, err = Unfinished(pinned, Resolved{}, "sandbox", why); err != nil || v.Holdout == nil || *v.Holdout != (HoldoutDigest{SHA256: "a holdout"}) ||
		v.Runner != (Runner{Kind: "sandbox", Image: "an image"}) {
		t.Errorf("with hidden tests and an image: %+v, %v", v, err)
	}
	pinned.Dir = t.TempDir()
	if v, err = Unfinished(pinned, Resolved{}, "sandbox", why); err == nil {
		t.Errorf("without its locked tests: %+v", v)
	}
}

// A locked test may skip, since whoever wrote it put it there like that, and
// a test of the same name on the base says nothing about it.
func TestCheckLockedTestSkips(t *testing.T) {
	t.Parallel()
	const later = "\nfunc TestLater(t *testing.T) { t.Skip(\"once there is a database\") }\n"
	const before = "package calc\n\nimport \"testing\"\n\nfunc TestLater(t *testing.T) {}\n"
	task := fixtureTask()
	task.Spec.Tests.Files[0].SHA256, task.Spec.Tests.Files[0].Replaces = sum(lockedAdd+later), sum(before)
	f := shortFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd + later})
	writeFiles(t, f.repo, map[string]string{"calc/add_test.go": before})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a test that the locked one takes the place of")
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if !v.Passed || skipsOf(v) != "./calc TestDatabase TestLater TestParts/database" {
		t.Fatalf("skipped %q, gates %+v", skipsOf(v), v.Gates)
	}
}

// The names of the tests that skipped can come from where the hand-in's code
// ran, so only those that the base has are looked at.
func TestNewlySkippedNames(t *testing.T) {
	t.Parallel()
	f := shortFixture(t, fixtureTask(), nil)
	c := Checker{TempDir: t.TempDir()}
	in := Input{Spec: f.spec, Repo: f.repo, Head: f.branch("fix", edits(map[string]string{"calc/calc.go": fixedCalc}))}
	r, err := c.Rerun(t.Context(), in, []PackageTests{
		{Package: "-exec=false", Tests: []string{"TestBig"}},
		{Package: "./other", Tests: []string{"TestBig"}},
		{Package: "./calc", Tests: []string{"TestNone", "Test(Big|Sub)", "TestAdd", "TestDatabase", "TestParts/none", "TestParts/database"}},
	})
	if err != nil || !r.Passed {
		t.Fatalf("report %+v, %v", r, err)
	}
	if r, err = c.Rerun(t.Context(), in, []PackageTests{{Package: "./calc", Tests: []string{"TestBig", "TestDatabase", "TestParts/big", "TestSub"}}}); err != nil {
		t.Fatal(err)
	}
	if r.Passed || r.Detail != "skip with the hand-in, though they run without it: ./calc TestBig, ./calc TestParts/big, ./calc TestSub" || len(r.Tests) != 3 {
		t.Fatalf("report %+v", r)
	}
}

// A spec check finds out once which tests skip on the base, so the check of a fake
// runs only the others there again. A test that skips only at times is one of those.
func TestSkipAnyway(t *testing.T) {
	t.Parallel()
	const once = `package calc

import (
	"os"
	"testing"
)

func TestOnce(t *testing.T) {
	if _, err := os.Stat("skipped-once"); err != nil {
		_ = os.WriteFile("skipped-once", nil, 0o600)
		t.Skip("only the first time")
	}
}
`
	const mul = "package calc\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif got := Mul(6, 7); got != 42 {\n\t\tt.Errorf(\"Mul(6, 7) = %d\", got)\n\t}\n}\n"
	f := shortFixture(t, mappedTask(), nil)
	writeFiles(t, f.repo, map[string]string{"calc/once_test.go": once})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a test that skips the first time")

	said := filepath.Join(t.TempDir(), "said")
	noted := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(noted, fmt.Appendf(nil, "#!/bin/sh\necho \"$*\" >>%q\nexec go \"$@\"\n", said), 0o700); err != nil {
		t.Fatal(err)
	}
	c := Checker{TempDir: t.TempDir(), Go: noted}
	skips := edits(map[string]string{"calc/calc.go": smallAdd, "calc/x.go": fmt.Sprintf(setsShort, "again || !again")})
	const mulToo = "\n// Mul returns a times b.\nfunc Mul(a, b int) int { return a * b }\n"
	skipsToo := edits(map[string]string{"calc/calc.go": smallAdd + mulToo, "calc/x.go": fmt.Sprintf(setsShort, "again || !again")})
	for name, x := range map[string]struct {
		spec  Loaded
		fake  []byte
		musts string
	}{
		"the tests build on the base": {f.spec, f.patch(skips), "^(TestAdd)$"},
		"they need the change":        {adding(t, "calc/mul_test.go", mul, "TestMul"), f.patch(skipsToo), "^(TestAdd|TestMul)$"},
	} {
		in := SpecInput{Spec: x.spec, Repo: f.repo, Runs: 2}
		_, got, err := c.SpecBase(t.Context(), in)
		if want := "[{./calc [TestDatabase TestParts/database]}]"; err != nil || fmt.Sprint(got) != want {
			t.Errorf("%s: %v skip on the base, %v; want %s", name, got, err, want)
		}
		if err := os.Remove(said); err != nil {
			t.Fatal(err)
		}
		in.Fakes = []Fake{{Name: "skips", Patch: x.fake}}
		card, err := c.SpecCheck(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		if fk := card.Fakes[0]; !fk.Caught || fk.Gate != GateRerun || fk.Detail != "skip with the hand-in, though they run without it: ./calc TestBig, ./calc TestParts/big" {
			t.Errorf("%s: the fake %+v", name, fk)
		}
		b, err := os.ReadFile(said)
		if err != nil {
			t.Fatal(err)
		}
		var only []string
		for line := range strings.Lines(string(b)) {
			if _, run, ok := strings.Cut(line, " -run "); ok {
				only = append(only, strings.TrimSpace(run))
			}
		}
		// On the base, with the fake, and what else skips with it.
		if want := []string{x.musts + " ./calc", x.musts + " ./calc", "^(TestBig|TestOnce|TestParts)$ example.com/fixture/calc"}; !slices.Equal(only, want) {
			t.Errorf("%s: the fake's own tests, and on the base again: %q, want %q", name, only, want)
		}
	}

	// With nothing else to look at, it doesn't even need the repository.
	skipped := []PackageTests{{Package: "./calc", Tests: []string{"TestDatabase", "TestParts/database"}}, {Package: "./report", Tests: []string{"TestDatabase"}}}
	for name, x := range map[string]struct {
		known []PackageTests
		looks bool
	}{
		"all are known":                 {slices.Concat(skipped, []PackageTests{{Package: "./calc", Tests: []string{"TestOther"}}}), false},
		"one of another package is not": {skipped[:1], true},
		"its subtest is not":            {[]PackageTests{{Package: "./calc", Tests: []string{"TestDatabase", "TestParts"}}, skipped[1]}, true},
	} {
		in := Input{Spec: f.spec, Repo: filepath.Join(t.TempDir(), "none"), SkipAnyway: x.known}
		if got, err := c.newlySkipped(t.Context(), in, skipped, "HEAD", t.TempDir(), goEnvVars{}); len(got) > 0 || (err != nil) != x.looks {
			t.Errorf("%s: %v, %v", name, got, err)
		}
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
		if wrong, detail, err := o.differs(o.allTests(spec), nil, nil); err == nil || err.Error() != want || wrong != nil || detail != "" {
			t.Errorf("%v, %q, %v; want %q", wrong, detail, err, want)
		}
	}
	// Out of time, it says so for the whole run too.
	o := outcome{mod: "example.com/fixture", marks: newMarks(), killedAfter: time.Minute, run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": {}}}}
	if _, detail, err := o.differs(o.allTests(spec), nil, nil); err != nil || !strings.Contains(detail, "TestAdd") || !strings.HasSuffix(detail, "; go test didn't finish within 1m0s when run again, and was stopped") {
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
		r, err := c.Rerun(t.Context(), in, v.Skipped)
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
	if _, err := c.Rerun(t.Context(), Input{Spec: bad, Repo: f.repo, Head: "a-fix"}, nil); !errors.Is(err, ErrSpec) {
		t.Errorf("a locked test that isn't what the spec pins: %v", err)
	}
	if _, err := c.Rerun(t.Context(), Input{Spec: f.spec, Repo: f.repo, Patch: []byte("not a patch\n")}, nil); err == nil || !strings.Contains(err.Error(), "applied once but not again") {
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
