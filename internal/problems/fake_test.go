package problems

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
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
				if which, rest, fails := strings.Cut(only, " -overlay "); fails {
					_, pkgs, _ := strings.Cut(rest, " ")
					only = which + " " + pkgs + " made to fail"
				}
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
		"it hides another package": {files: with(calc("", ""), "report/go.mod", "module example.com/report\n\ngo 1.22\n"), runs: []string{alone, failed},
			gates: before + ",keep-passing", detail: "./report never ran: it has tests on the base", kind: "fake-passes-must-pass", caught: true},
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
			if kind != c.kind || fc.Caught != c.caught || fc.Untested != (c.kind == FindFakeUntested) || v.MustsOnly() {
				t.Errorf("as a fake: %+v, %+v", fc, finding)
			}

			// With the must-pass tests only, one that they don't catch is past them, whatever
			// the others would say. Nothing else changes.
			quick, err := Checker{TempDir: t.TempDir(), Go: gobin}.Check(t.Context(), Input{Spec: f.spec, Repo: f.repo, Patch: f.patch(edits(c.files)), Fake: true, MustsOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := said(); !slices.Equal(got, []string{alone}) {
				t.Errorf("with the must-pass tests only, go test ran %q", got)
			}
			if fc2, f2 := (Fake{Name: "x"}).Judge(quick); len(c.runs) == 1 {
				if gateNames(quick) != c.gates || quick.MustsOnly() || !reflect.DeepEqual(fc2, fc) || (f2 == nil) != (finding == nil) || f2 != nil && f2.Kind != finding.Kind {
					t.Errorf("with the must-pass tests only: %+v, %+v, gates %s", fc2, f2, gateNames(quick))
				}
			} else if !quick.Passed || !quick.MustsOnly() || gateNames(quick) != before || fc2.Caught || fc2.Untested || f2 == nil || f2.Kind != FindFakePasses || !f2.Blocks ||
				!strings.Contains(f2.Detail, "Fake x passes every must-pass test. No other test ran on it") {
				t.Errorf("with the must-pass tests only: %+v, %+v, gates %s", fc2, f2, gateNames(quick))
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

// Must-pass tests in more than one package all run by themselves, and a test that has the
// name of one in another package is another test.
func TestCheckMustPassPackages(t *testing.T) {
	t.Parallel()
	task := fixtureTask()
	task.Spec.Tests.MustPass = append(task.Spec.Tests.MustPass, PackageTests{Package: "./report", Tests: []string{"TestReport"}})
	f := newFixture(t, task, nil)
	writeFiles(t, f.repo, map[string]string{"report/add_test.go": `package report

import "testing"

func TestAdd(t *testing.T) {
	if Line("a") == Line("b") {
		t.Fatal("no difference")
	}
}
`})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "another TestAdd")
	const alone = "^(TestAdd|TestReport)$ ./calc ./report"
	for name, c := range map[string]struct {
		line      string // what Line returns
		must, all string // why the gates fail
		runs      []string
	}{
		"both pass":                         {line: `"result: " + s`, runs: []string{alone, "all tests made to fail"}},
		"the second one fails":              {line: "s", must: "./report TestReport failed", runs: []string{alone}},
		"the one that has a name of theirs": {line: `"result: ok"`, all: "./report: TestAdd failed", runs: []string{alone}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gobin, said := noteGo(t)
			patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc, "report/report.go": strings.Replace(reportGo, `"result: " + s`, c.line, 1)}))
			for _, fake := range []bool{true, false} {
				v, err := Checker{TempDir: t.TempDir(), Go: gobin}.Check(t.Context(), Input{Spec: f.spec, Repo: f.repo, Patch: patch, Fake: fake})
				if err != nil {
					t.Fatal(err)
				}
				why := map[string]string{}
				for _, g := range v.Gates {
					if !g.Passed {
						why[g.Name] = g.Detail
					}
				}
				if v.Passed != (c.must+c.all == "") || why[GateMustPass] != c.must || why[GateKeepPassing] != c.all || len(why) > 1 {
					t.Errorf("fake %v: gates %+v", fake, v.Gates)
				}
				if ran := said(); fake && !slices.Equal(ran, c.runs) || ran[0] != alone {
					t.Errorf("fake %v: go test ran %q, want %q", fake, ran, c.runs)
				}
			}
		})
	}
}

// A go test that has to be stopped fails the must-pass gate, whatever its tests said
// before: one of the must-pass tests by themselves too, for a fake and for a hand-in.
func TestJudgeStopped(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	ran := func(stopped time.Duration) outcome {
		calc := &pkgRun{result: "pass", tests: map[string]*testRun{"TestAdd": {result: "pass"}}}
		return outcome{mod: "example.com/fixture", killedAfter: stopped, run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": calc}}}
	}
	const (
		gates = GateMustPass + "," + GateKeepPassing
		said  = "go test didn't finish within 1m0s and was stopped"
	)
	for name, c := range map[string]struct {
		all, alone   time.Duration
		must, others string // why the gates fail
	}{
		"neither":                        {},
		"the run of all tests":           {all: time.Minute, must: said, others: said},
		"the run of the must-pass tests": {alone: time.Minute, must: said + " (when the must-pass tests ran by themselves)"},
		"both":                           {all: time.Minute, alone: time.Minute, must: said, others: said},
	} {
		v := &Verdict{Passed: true}
		ran(c.all).judge(f.spec, v, ran(c.alone))
		if gateNames(v) != gates || v.Passed != (c.must == "") || v.Gates[0].Passed != (c.must == "") || v.Gates[0].Detail != c.must ||
			v.Gates[1].Passed != (c.others == "") || v.Gates[1].Detail != c.others {
			t.Errorf("%s: %+v", name, v.Gates)
		}
	}
	v := &Verdict{Passed: true}
	if !ran(time.Minute).catches(f.spec, v) || gateNames(v) != gates || v.Gates[0].Detail != said {
		t.Errorf("a fake: %+v", v.Gates)
	}
	if v = (&Verdict{Passed: true}); ran(0).catches(f.spec, v) || gateNames(v) != GateMustPass {
		t.Errorf("a fake that ends: %+v", v.Gates)
	}
	// What the run of all tests says of them takes the place of what the first one said.
	o := ran(0)
	o.run.pkgs["example.com/fixture/calc"].tests["TestSub"] = &testRun{result: "skip"}
	if o.catches(f.spec, v) {
		t.Errorf("a fake with a test that skips: %+v", v.Gates)
	}
	o.judgeOthers(f.spec, v)
	if got, want := v.Skipped, []PackageTests{{Package: "./calc", Tests: []string{"TestSub"}}}; !reflect.DeepEqual(got, want) {
		t.Errorf("skipped %v, want %v", got, want)
	}
}

// A package that hits its timeout while every test is made to fail counts against the fake
// at once, unless only must-pass tests were still at it: those are for the rerun gate.
func TestPackageNoteTimeout(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		running []string
		plain   bool // the run made no test fail, as a hand-in's first one
		want    string
	}{
		"all have ended":    {nil, false, "its tests"},
		"a must-pass test":  {[]string{"TestAdd"}, false, ""},
		"a subtest of one":  {[]string{"TestAdd", "TestAdd/big"}, false, ""},
		"another one too":   {[]string{"TestAdd", "TestSub"}, false, "TestAdd, TestSub"},
		"another one":       {[]string{"TestSub"}, false, "TestSub"},
		"in the first run":  {[]string{"TestAdd"}, true, "TestAdd"},
		"with a name alike": {[]string{"TestAddress"}, false, "TestAddress"},
	} {
		calc := &pkgRun{timedOut: true, result: "fail", tests: map[string]*testRun{"TestDone": {result: "pass"}}}
		for _, test := range c.running {
			calc.tests[test] = &testRun{}
		}
		o := outcome{mod: "example.com/fixture", timeout: 5 * time.Second, run: &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": calc}}}
		if !c.plain {
			o.marks = newMarks()
		}
		want := c.want
		if want != "" {
			want = "./calc hit the 5s timeout while running " + want
		}
		if got := o.packageNote("example.com/fixture/calc", map[string]bool{"TestAdd": true}); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// What one run of all tests says of a fake has an order: first how the task's own tests
// ended, and any result that no test gave, then the other tests, and last one of the task's
// own that never ended, for which one of the others may be to blame.
func TestJudgeRest(t *testing.T) {
	t.Parallel()
	const (
		again   = " when run again, though not the first time: ./calc TestAdd"
		noEnd   = "reported no result when run again, though they did the first time: ./calc TestAdd"
		written = "these tests reported a pass or a skip although the checker had made them fail, so the hand-in's code writes test results of its own: ./calc TestSub"
		other   = "./calc: TestSub failed"
	)
	f := newFixture(t, fixtureTask(), nil)
	for name, c := range map[string]struct {
		must, other  string // how TestAdd and TestSub went
		gate, detail string // which gate fails, and why
	}{
		"both pass":                               {"pass", "pass", "", ""},
		"the task's own fails":                    {"fail", "pass", GateRerun, "failed" + again},
		"it fails, and another one does":          {"fail", "fail", GateRerun, "failed" + again},
		"it skips":                                {"skip", "pass", GateRerun, "skipped" + again},
		"it skips, and another one fails":         {"skip", "fail", GateRerun, "skipped" + again},
		"it never ends":                           {"", "pass", GateRerun, noEnd},
		"it never ends, and another one fails":    {"", "fail", GateKeepPassing, other},
		"another one fails":                       {"pass", "fail", GateKeepPassing, other},
		"another one's result is written":         {"pass", "written", GateRerun, written},
		"it never ends, and one is written":       {"", "written", GateRerun, written},
		"it fails, and another result is written": {"fail", "written", GateRerun, written + "; failed" + again},
	} {
		m := newMarks()
		went := map[string]*testRun{
			"": {}, "pass": {result: "fail", mark: m.passed}, "fail": {result: "fail", mark: m.failed}, "skip": {result: "fail", mark: m.skipped}, "written": {result: "pass"},
		}
		const calc = "example.com/fixture/calc"
		o := outcome{
			mod: "example.com/fixture", marks: m, declared: map[string][]string{calc: {"TestAdd", "TestSub"}},
			run: &goTestRun{pkgs: map[string]*pkgRun{calc: {result: "fail", tests: map[string]*testRun{"TestAdd": went[c.must], "TestSub": went[c.other]}}}},
		}
		v := &Verdict{}
		if err := (Checker{}).judgeRest(t.Context(), Input{Spec: f.spec}, v, o, t.TempDir(), goEnvVars{}); err != nil {
			t.Fatal(err)
		}
		last := v.Gates[len(v.Gates)-1]
		if v.Passed != (c.gate == "") || last.Passed != v.Passed || last.Name != firstOf(c.gate, GateRerun) || last.Detail != c.detail {
			t.Errorf("%s: gates %+v, want %s: %s", name, v.Gates, c.gate, c.detail)
		}
		if c.gate == GateRerun && gateNames(v) != GateRerun && c.must != "" {
			t.Errorf("%s: gates %+v, though the task's own test says it all", name, v.Gates)
		}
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
	// A hand-in has to meet all tests.
	if v, err := f.tryCheck(Input{MustsOnly: true}); err == nil || errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "only a fake is checked with nothing but the must-pass tests") {
		t.Errorf("%+v, %v", v, err)
	}
}
