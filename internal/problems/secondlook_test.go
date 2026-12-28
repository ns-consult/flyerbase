package problems

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// luckTest is a test file with a test, TestLuck, that comes out as the first word in a file
// says, and takes that word away: "pass", "fail" or "exit", which ends the whole program. It
// passes after the last. So a run's checkout has no part in it, as with a machine that stalls.
func luckTest(pkg, file string) string {
	return fmt.Sprintf(`package %s

import (
	"os"
	"strings"
	"testing"
)

func TestLuck(t *testing.T) {
	b, err := os.ReadFile(%[2]q)
	if err != nil {
		t.Fatal(err)
	}
	now, next, _ := strings.Cut(string(b), " ")
	if err := os.WriteFile(%[2]q, []byte(next), 0o644); err != nil {
		t.Fatal(err)
	}
	switch now {
	case "fail":
		t.Fatal("the machine stalled")
	case "exit":
		os.Exit(3)
	}
}
`, pkg, file)
}

// luck has a package of the fixture get a test that isn't the spec's, TestLuck, and gives back
// what says how its next runs come out.
func (f *fixture) luck(pkg string) func(runs ...string) {
	f.t.Helper()
	file := filepath.Join(f.t.TempDir(), "runs")
	writeFiles(f.t, f.repo, map[string]string{pkg + "/luck_test.go": luckTest(pkg, file)})
	git(f.t, f.repo, "add", "-A")
	git(f.t, f.repo, "commit", "-q", "-m", "a test that fails now and then")
	return func(runs ...string) {
		if err := os.WriteFile(file, []byte(strings.Join(runs, " ")), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// A test that isn't the task's and fails says nothing sure about a hand-in: whoever runs the
// check gets to know that nothing else failed, and has the gates run once more.
func TestSecondLook(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	next := f.luck("report")
	right := Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), RerunApart: true}
	next("fail")
	first := f.check(right)
	if g := gate(t, first, GateKeepPassing); first.Passed || g.Detail != "./report: TestLuck failed" || !first.OthersFailed() {
		t.Fatalf("a test of the repository that fails: %+v", first)
	}
	if o := first.Others; len(o) != 1 || o[0].Package != "./report" || o[0].Test != "TestLuck" || o[0].Result != "fail" || !strings.Contains(o[0].Output, "the machine stalled") {
		t.Fatalf("what it printed: %+v", o)
	}
	second := f.check(right)
	if !second.Passed || len(second.Others) != 0 || second.OthersFailed() {
		t.Fatalf("the next run: %+v", second)
	}
	second.SecondLook(first)
	if g := gate(t, second, GateKeepPassing); !second.Passed || !g.Passed || g.Detail != "failed in a first run, and passed in the next: ./report TestLuck" ||
		len(second.Others) != 1 || second.Others[0] != first.Others[0] || second.OthersFailed() {
		t.Fatalf("both together: %+v", second)
	}

	// The next one can fail as well, and then it stands as it is.
	next("fail", "fail")
	first, second = f.check(right), f.check(right)
	want := *second
	if second.SecondLook(first); second.Passed || gate(t, second, GateKeepPassing) != gate(t, &want, GateKeepPassing) || len(second.Others) != 1 {
		t.Errorf("one that fails twice: %+v", second)
	}

	// Where something else fails too, there is nothing to look at again.
	for name, files := range map[string]map[string]string{
		"a must-pass test":                {"report/report.go": reportGo + "\nvar _ = 1\n"},
		"a package that doesn't build":    {"calc/calc.go": fixedCalc, "report/report.go": "package report\n\nfunc broken() int { return \"no\" }\n"},
		"a path that it may not change":   {"calc/calc.go": fixedCalc, "README.md": "# changed\n"},
		"nothing that a test has to do w": {"calc/calc.go": fixedCalc, "calc/calc_test.go": "package calc\n"},
	} {
		next("fail")
		if v := f.check(Input{Patch: f.patch(edits(files)), RerunApart: true}); v.Passed || v.OthersFailed() {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// The verdict has what a few of them printed, each with the tests in it, and names each once
// where it is told to people.
func TestSecondLookNames(t *testing.T) {
	t.Parallel()
	const mod = "example.com/fixture"
	spec := newFixture(t, fixtureTask(), nil).spec
	failed := func(names ...string) *pkgRun {
		p := &pkgRun{result: "fail", tests: map[string]*testRun{}}
		for _, name := range names {
			p.tests[name] = &testRun{result: "fail"}
		}
		return p
	}
	run := &goTestRun{pkgs: map[string]*pkgRun{mod + "/report": failed("TestA", "TestA/one", "TestA/two", "TestB", "TestC", "TestD", "TestE"), mod + "/web": failed("TestY", "TestZ")}}
	o := outcome{mod: mod, run: run}
	v := &Verdict{}
	o.judgeOthers(spec, v)
	v.Gates = nil
	o.judgeOthers(spec, v) // as with a fake, whose must-pass tests run first by themselves
	var names []string
	for _, x := range v.Others {
		names = append(names, x.Package+" "+x.Test)
	}
	if !slices.Equal(names, []string{"./report TestA", "./report TestA/one", "./report TestA/two", "./report TestB", "./report TestC", "./web TestY"}) ||
		!strings.Contains(v.Gates[0].Detail, "TestE") || !strings.Contains(v.Gates[0].Detail, "TestZ") || !v.OthersFailed() {
		t.Errorf("tests %q, detail %q", names, v.Gates[0].Detail)
	}
	passed := &Verdict{}
	passed.add(Gate{Name: GateKeepPassing, Passed: true})
	passed.SecondLook(v)
	if d := passed.Gates[0].Detail; d != "failed in a first run, and passed in the next: ./report TestA, ./report TestB, ./report TestC, ./web TestY" {
		t.Errorf("detail %q", d)
	}

	// Nor is there anything to look at again in a run that fails no test, but writes to the checkout.
	writes := outcome{mod: mod, run: &goTestRun{pkgs: map[string]*pkgRun{mod + "/report": {result: "pass", tests: map[string]*testRun{"TestA": {result: "pass"}}}}}, changed: []string{"report/x.txt"}}
	w := &Verdict{}
	if writes.judgeOthers(spec, w); w.Passed || len(w.FailedPackages) != 0 || w.OthersFailed() {
		t.Errorf("a run that writes to the checkout: %+v", w)
	}
	// Nothing is luck about a package that goes wrong in another way, whatever fails beside it.
	hangs := failed("TestY")
	hangs.timedOut = true
	for name, p := range map[string]*pkgRun{"hangs": hangs, "doesn't build": {failedBuild: "web"}, "fails outside its tests": {result: "fail"}} {
		run.pkgs[mod+"/web"] = p
		v := &Verdict{}
		if o.judgeOthers(spec, v); v.Passed || len(v.FailedPackages) != 2 || v.OthersFailed() || slices.ContainsFunc(v.Others, func(x TestResult) bool { return x.Package != "./report" }) {
			t.Errorf("a package that %s: %+v", name, v)
		}
	}
}

// When the tests run again and one that isn't the task's fails then, they get one more run too.
func TestSecondLookRerun(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	next := f.luck("report")
	in := Input{Spec: f.spec, Repo: f.repo, Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), RerunApart: true}
	c := Checker{TempDir: t.TempDir()}
	rerun := func() *RerunReport {
		t.Helper()
		r, err := c.Rerun(t.Context(), in, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	next()
	v := f.check(in)
	if !v.Passed {
		t.Fatalf("verdict %+v", v)
	}
	next("fail")
	first, second := rerun(), rerun()
	if first.Passed || !first.OthersFailed(f.spec) || !second.Passed || second.OthersFailed(f.spec) {
		t.Fatalf("reports %+v and %+v", first, second)
	}
	twice := *v
	twice.Gates = slices.Clone(v.Gates)
	if err := v.AddRerunAgain(first, second); err != nil {
		t.Fatal(err)
	}
	if g := gate(t, v, GateRerun); !v.Passed || !g.Passed || g.Detail != "failed in a first run, and passed in the next: ./report TestLuck" ||
		len(v.Rerun) != 0 || len(v.Others) != 1 || v.Others[0].Test != "TestLuck" || !strings.Contains(v.Others[0].Output, "the machine stalled") {
		t.Errorf("verdict %+v", v)
	}
	if err := twice.AddRerunAgain(second, first); err != nil || twice.Passed || gate(t, &twice, GateRerun).Detail != first.Detail || len(twice.Others) != 0 || len(twice.Rerun) != 1 {
		t.Errorf("one that fails the next time as well: %+v, %v", twice, err)
	}
	if err := v.AddRerunAgain(first, nil); err == nil || !strings.Contains(err.Error(), "no report") {
		t.Errorf("no report of the next run: %v", err)
	}

	for name, c := range map[string]struct {
		r    *RerunReport
		want bool
	}{
		"none":              {nil, false},
		"a pass":            {&RerunReport{Passed: true}, false},
		"other tests":       {&RerunReport{Tests: []TestResult{{Package: "./calc", Test: "TestSub", Result: "fail"}, {Package: "./report", Test: "TestAdd", Result: "fail"}}}, true},
		"a must-pass one":   {&RerunReport{Tests: []TestResult{{Package: "./report", Test: "TestX", Result: "fail"}, {Package: "./calc", Test: "TestAdd", Result: "fail"}}}, false},
		"one that is made":  {&RerunReport{Tests: []TestResult{{Package: "./calc", Test: "TestSub", Result: resultForged}}}, false},
		"one that skips":    {&RerunReport{Tests: []TestResult{{Package: "./calc", Test: "TestSub", Result: resultNewlySkipped}}}, false},
		"one that hangs":    {&RerunReport{Tests: []TestResult{{Package: "./calc", Test: "TestSub", Result: "timeout"}}}, false},
		"no test, but time": {&RerunReport{Detail: "go test didn't finish"}, false},
	} {
		if got := c.r.OthersFailed(f.spec); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A spec can lock though a test of the repository fails by luck while the tests run on the
// base. One that always fails there keeps it from that, and so does a test of the spec's own
// that is a matter of luck.
func TestSpecCheckLuck(t *testing.T) {
	t.Parallel()
	const steady, says = "flaky ./report TestLuck", "./report TestLuck went wrong in one run on the base, and not in another."
	for name, c := range map[string]struct {
		runs []string // of all tests on the base: as they are, made to fail, and once more like that
		want []string
	}{
		"never":                          {nil, nil},
		"the first time":                 {[]string{"fail"}, []string{steady}},
		"the second time":                {[]string{"pass", "fail"}, []string{steady}},
		"the second time, and once more": {[]string{"pass", "fail", "fail"}, []string{"rerun-differs! ./report TestLuck"}},
		"each time":                      {[]string{"fail", "fail", "fail"}, []string{"base-fails! ./report TestLuck"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, mappedTask(), nil)
			f.luck("report")(c.runs...)
			card := f.specCheck(SpecInput{Runs: 2})
			if got := kinds(card); !slices.Equal(got, append(slices.Clone(c.want), "no-fakes ")) || card.Lockable != !strings.Contains(strings.Join(c.want, " "), "!") {
				t.Fatalf("findings %q, lockable %v", got, card.Lockable)
			}
			if len(c.want) > 0 && c.want[0] == steady && !strings.HasPrefix(card.Findings[0].Detail, says) {
				t.Errorf("it says %q", card.Findings[0].Detail)
			}
		})
	}
}

// Where the spec's tests don't build on the base, what the repository has there runs without
// them, and may be a matter of luck too.
func TestSpecCheckLuckOwnTests(t *testing.T) {
	t.Parallel()
	const needsMul = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.Fatal(\"Mul(2, 3) != 6\")\n\t}\n}\n"
	for name, c := range map[string]struct {
		runs []string
		want []string
	}{
		"the first time":                 {[]string{"fail"}, []string{"no-build-on-base ./calc", "flaky ./calc TestLuck"}},
		"the second time":                {[]string{"pass", "fail"}, []string{"no-build-on-base ./calc", "flaky ./calc TestLuck"}},
		"the second time, and once more": {[]string{"pass", "fail", "fail"}, []string{"rerun-differs! ./calc TestLuck", "no-build-on-base ./calc"}},
		"each time":                      {[]string{"fail", "fail", "fail"}, []string{"base-fails! ./calc TestLuck", "no-build-on-base ./calc"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := mappedTask()
			task.Spec.Tests.Files[0].SHA256 = sum(needsMul)
			f := newFixture(t, task, map[string]string{"tests/add_test.go": needsMul})
			f.luck("calc")(c.runs...)
			card := f.specCheck(SpecInput{Runs: 2})
			if got := kinds(card); !slices.Equal(got, append(slices.Clone(c.want), "no-fakes ")) {
				t.Fatalf("findings %q", got)
			}
		})
	}
}

// A test of the spec's own that is a matter of luck keeps the spec from being locked, since its
// writer can mend it. What fails by luck beside it doesn't.
func TestSpecCheckLuckOfItsOwn(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		pkg  string
		runs []string
		want []string
	}{
		"it fails the first time":  {"calc", []string{"fail"}, []string{"rerun-differs! ./calc TestLuck", "unlisted-test ./calc TestLuck"}},
		"it fails the second time": {"calc", []string{"pass", "fail"}, []string{"rerun-differs! ./calc TestLuck"}},
		// It ends the program before TestReport has run.
		"it exits the first time":  {"report", []string{"exit"}, []string{"base-fails! ./report TestLuck", "flaky ./report TestReport"}},
		"it exits the second time": {"report", []string{"pass", "exit"}, []string{"rerun-differs! ./report TestLuck", "flaky ./report TestReport"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "runs")
			writeFiles(t, filepath.Dir(file), map[string]string{"runs": strings.Join(c.runs, " ")})
			task, own := mappedTask(), luckTest(c.pkg, file)
			task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: c.pkg + "/luck_test.go", Source: "tests/luck_test.go", SHA256: sum(own)})
			f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/luck_test.go": own})
			card := f.specCheck(SpecInput{Runs: 2})
			if got := kinds(card); !slices.Equal(got, append(slices.Clone(c.want), "no-fakes ")) || card.Lockable {
				t.Fatalf("findings %q, lockable %v", got, card.Lockable)
			}
		})
	}
}

// What is the spec's own, and what isn't.
func TestOwn(t *testing.T) {
	t.Parallel()
	b := baseRuns{spec: newFixture(t, fixtureTask(), nil).spec, locked: map[string]bool{"./report TestMore": true}}
	for subject, want := range map[string]bool{
		"./calc TestAdd": true, "./calc": true, "./report TestMore": true, "./report": true,
		"./calc TestSub": false, "./report TestAdd": false, "./other": false, "./cal": false, "./calc TestAd": false,
	} {
		if got := b.own(subject); got != want {
			t.Errorf("%s: %v", subject, got)
		}
		if b := (baseRuns{spec: b.spec, locked: b.locked, alone: true}); b.own(subject) {
			t.Errorf("%s, with the spec's tests not in", subject)
		}
	}
	for _, c := range []struct {
		a, b string
		want bool
	}{{"./x TestA", "./x TestA", true}, {"./x TestA", "./x TestB", false}, {"./x", "./x TestB", true}, {"./x TestA", "./x", true}, {"./x", "./y", false}, {"./x TestA", "./y TestA", false}} {
		if got := about(c.a, c.b); got != c.want {
			t.Errorf("%s and %s: %v", c.a, c.b, got)
		}
	}
}
