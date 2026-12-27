package problems

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// everyKind is a module with every kind of test that go test runs, some of
// which fail or skip, and the result that each has.
var everyKind = map[string]string{
	"go.mod": "module example.com/kinds\n\ngo 1.22\n",
	"kinds.go": `package kinds

// Half is half of n, for even numbers.
func Half(n int) int { return n / 2 }
`,
	"data.txt": "embedded",
	// The first line has all that can follow a package clause on its line.
	"kinds_test.go": `//go:build !nothing

// Package kinds has tests.
package kinds; import _ "embed" // for data

import (
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
)

//go:embed data.txt
var data string

func TestMain(m *testing.M) {
	flag.Parse()
	os.Exit(m.Run())
}

func TestPasses(t *testing.T) {
	if Half(4) != 2 || data != "embedded" {
		t.Error("Half(4) != 2")
	}
}

func TestOneLine(t *testing.T) { t.Log("on one line") }

func TestEmpty(t *testing.T) {}

func TestNoName(*testing.T) {}

func TestBlank(_ *testing.T) { println("to stderr") }

func TestHides(testing *testing.T) { testing.Log("hides the package") }

func TestFails(t *testing.T) { t.Error("as it should") }

func TestStops(t *testing.T) { t.Fatal("at once") }

func TestSkips(t *testing.T) { t.Skip("not here") }

func TestFailsThenSkips(t *testing.T) {
	t.Error("first")
	t.SkipNow()
}

func TestParallel(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"a", "b", "c"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "b" {
				t.Skip("only b")
			}
		})
	}
}

func TestSubFails(t *testing.T) {
	t.Run("good", func(t *testing.T) {})
	t.Run("bad", func(t *testing.T) { t.Error("in the subtest") })
}

func TestCleanupFails(t *testing.T) {
	t.Cleanup(func() { t.Error("in a cleanup") })
}

func TestSetsEnv(t *testing.T) {
	t.Setenv("KINDS", "x")
	if t.Failed() || os.Getenv("KINDS") != "x" {
		t.Error("no KINDS")
	}
}

// TestReadsItself finds its own source as it is in the repository.
func TestReadsItself(t *testing.T) {
	b, err := os.ReadFile("kinds_test.go")
	if err != nil || strings.Count(string(b), "test"+"2json") != 0 || !strings.HasPrefix(string(b), "//go:build !nothing\n") {
		t.Errorf("the source changed: %v\n%s", err, b)
	}
}

// TestStartsItself runs in a second process too, which has to pass.
func TestStartsItself(t *testing.T) {
	if os.Getenv("KINDS_CHILD") != "" {
		return
	}
	for _, args := range [][]string{{"-test.run=^TestStartsItself$"}, {"-test.run=^TestStartsItself$", "-test.v"}} {
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = append(os.Environ(), "KINDS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
}

func TestCallsAnother(t *testing.T) {
	TestPasses(t)
	TestSetsEnv(t)
}

func TestCallsOneThatFails(t *testing.T) { TestStops(t) }

func TestRunsAnother(t *testing.T) {
	t.Run("TestPasses", TestPasses)
	t.Run("skips", TestSkips)
}

func FuzzHalf(f *testing.F) {
	f.Add(2)
	f.Add(4)
	f.Fuzz(func(t *testing.T, n int) {
		if n%2 == 0 && Half(n)*2 != n {
			t.Error(n)
		}
	})
}

func FuzzFails(f *testing.F) {
	f.Add(3)
	f.Fuzz(func(t *testing.T, n int) {
		if Half(n)*2 != n {
			t.Error(n)
		}
	})
}

func BenchmarkHalf(b *testing.B) { b.Fatal("doesn't run") }

func Testament(t testing.TB) { t.Fatal("isn't a test") }

type T struct{}

func (T) TestMethod(t *testing.T) { t.Fatal("isn't one either") }

func helper(t *testing.T) { t.Helper() }
`,
	"outside_test.go": `package kinds_test

import (
	"fmt"
	"os"
	tt "testing"

	"example.com/kinds"
)

func TestAlias(t *tt.T) {
	if kinds.Half(8) != 4 {
		t.Fatal("Half(8) != 4")
	}
}

func ExampleHalf() {
	fmt.Println(kinds.Half(10))
	// Output: 5
}

func ExampleHalf_unordered() {
	for n := range map[int]bool{2: true, 4: true, 6: true} {
		fmt.Println(kinds.Half(n))
	}
	// Unordered output:
	// 3
	// 1
	// 2
}

func ExampleHalf_nothing() {
	kinds.Half(2)
	// Output:
}

func ExampleHalf_unchecked() { panic("go test doesn't run it") }

func ExampleHalf_wrong() {
	fmt.Println(kinds.Half(10))
	// Output: 6
}

func ExampleHalf_wrongUnordered() {
	fmt.Println(kinds.Half(4))
	fmt.Println(kinds.Half(2))
	// Unordered output:
	// 1
	// 3
}

func ExampleHalf_silent() {
	kinds.Half(2)
	// Output: 1
}

func ExampleHalf_talks() {
	fmt.Println(kinds.Half(2))
	// Output:
}

// go test passes over blank lines and spaces before the first word and after the last.
func ExampleHalf_spaced() {
	fmt.Print("\n  \n   five: ", kinds.Half(10), "  \n\n")
	// Output: five: 5
}

func ExampleHalf_spacedUnordered() {
	fmt.Print("\n\n   2\n", kinds.Half(2), "\n\n")
	// Unordered output:
	//
	// 1
	// 2
}

// What it prints looks like what go test says of an example that fails.
func ExampleHalf_quotes() {
	fmt.Printf("%d\nwant:\n5\n", kinds.Half(10))
	// Output:
	// 5
	// want:
	// 5
}

func ExampleHalf_quotesWrong() {
	fmt.Printf("%d\nwant:\n5\n", kinds.Half(10))
	// Output: 5
}

func ExampleHalf_callsOthers() {
	ExampleHalf()
	fmt.Print("and again: ")
	ExampleHalf()
	// Output:
	// 5
	// and again: 5
}

// What goes to stderr isn't the example's output.
func ExampleHalf_logs() {
	fmt.Fprintln(os.Stderr, "got:\n6\nwant:\n6")
	fmt.Println(kinds.Half(10))
	fmt.Fprintln(os.Stderr, "want:")
	// Output: 5
}
`,
	"dot/dot_test.go": `package dot

import . "testing"

func TestDot(t *T) { t.Log("a dot import") }

func TestDotSkips(t *T) { t.Skip() }
`,
	// go/doc takes a file with nothing but one example, and what it needs,
	// for a whole program.
	"whole/whole_test.go": `package whole

import "fmt"

type greeting string

func (g greeting) String() string { return "hello, " + string(g) }

func Example() {
	fmt.Println(greeting("you"))
	// Output: hello, you
}
`,
	"none/none_test.go": "package none\n\nvar nothing = 1\n",
	// A panic ends the process, so each of these is the last test of its package.
	"panics/panics_test.go": `package panics

import "testing"

func TestRecovers(t *testing.T) {
	defer func() { t.Log(recover()) }()
	panic("which it expects")
}

func TestPanics(t *testing.T) {
	var none map[string]int
	none["a"]++
}
`,
	"panics/deep/deep_test.go": `package deep

import "testing"

func down(n int) int {
	if n == 0 {
		panic("at the bottom")
	}
	return down(n-1) + 1
}

func TestPanicsDeep(t *testing.T) {
	defer func() { t.Log("a deferred call") }()
	t.Cleanup(func() { t.Log("a cleanup") })
	down(500)
}
`,
	"panics/late/late_test.go": `package late

import "testing"

func TestCleanupPanics(t *testing.T) {
	t.Cleanup(func() { panic("late") })
}
`,
	"panics/sub/sub_test.go": `package sub

import "testing"

func TestSubPanics(t *testing.T) {
	t.Run("bad", func(*testing.T) { panic("in a subtest") })
}
`,
}

var everyResult = map[string]string{
	". TestPasses": "pass", ". TestOneLine": "pass", ". TestEmpty": "pass", ". TestNoName": "pass", ". TestBlank": "pass", ". TestHides": "pass",
	". TestFails": "fail", ". TestStops": "fail", ". TestSkips": "skip", ". TestFailsThenSkips": "fail", ". TestParallel": "pass", ". TestSubFails": "fail",
	". TestCleanupFails": "fail", ". TestSetsEnv": "pass", ". TestReadsItself": "pass", ". TestStartsItself": "pass",
	". TestCallsAnother": "pass", ". TestCallsOneThatFails": "fail", ". TestRunsAnother": "pass", ". FuzzHalf": "pass", ". FuzzFails": "fail",
	". TestAlias": "pass", ". ExampleHalf": "pass", ". ExampleHalf_unordered": "pass", ". ExampleHalf_nothing": "pass",
	". ExampleHalf_wrong": "fail", ". ExampleHalf_wrongUnordered": "fail", ". ExampleHalf_silent": "fail", ". ExampleHalf_talks": "fail",
	". ExampleHalf_spaced": "pass", ". ExampleHalf_spacedUnordered": "pass", ". ExampleHalf_quotes": "pass", ". ExampleHalf_quotesWrong": "fail", ". ExampleHalf_callsOthers": "pass", ". ExampleHalf_logs": "pass",
	"./dot TestDot": "pass", "./dot TestDotSkips": "skip", "./whole Example": "pass",
	"./panics TestRecovers": "pass", "./panics TestPanics": "fail", "./panics/deep TestPanicsDeep": "fail", "./panics/late TestCleanupPanics": "fail", "./panics/sub TestSubPanics": "fail",
}

// goTestIn runs go test on every package of a new module, with the marks
// given.
func goTestIn(t *testing.T, files map[string]string, m *marks) outcome {
	t.Helper()
	tmp := t.TempDir()
	work := filepath.Join(tmp, "work")
	writeFiles(t, work, files)
	genv, err := Checker{}.goEnv(context.Background(), tmp)
	if err != nil {
		t.Fatal(err)
	}
	o, err := Checker{}.runTests(context.Background(), work, tmp, genv, testsToRun{pkgs: []string{"./..."}, timeout: time.Minute, marks: m})
	if err != nil {
		t.Fatal(err)
	}
	for ip, p := range o.run.pkgs {
		if p.failedBuild != "" {
			t.Fatalf("%s didn't build%s", ip, o.run.buildOutput(p))
		}
	}
	return o
}

// Made to fail, each test that go test runs reports a failure, and its mark
// says what it reports otherwise.
func TestMadeToFail(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]*marks{"as it is": nil, "made to fail": newMarks()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := goTestIn(t, everyKind, m)
			got := map[string]string{}
			for ip, names := range o.declared {
				for _, name := range names {
					test := relPackage(o.mod, ip) + " " + name
					r, run := o.result(o.run.pkgs[ip], name)
					got[test] = r
					if run == nil {
						t.Errorf("%s didn't run", test)
						continue
					}
					if m != nil && run.result != "fail" {
						t.Errorf("%s reported %s", test, run.result)
					}
					if out := run.output.String(); m != nil && m.in(out) != "" {
						t.Errorf("%s's output has a mark:\n%s", test, out)
					}
				}
			}
			for test, want := range everyResult {
				if got[test] != want {
					ip, name, _ := strings.Cut(test, " ")
					t.Errorf("%s: %q, want %q\n%s", test, got[test], want, testOutput(o.run.pkgs[importPath(o.mod, ip)], name))
				}
			}
			if len(got) != len(everyResult) {
				t.Errorf("%d tests, want %d: %v", len(got), len(everyResult), got)
			}
			// A subtest reports for itself.
			for sub, want := range map[string]string{
				"TestParallel/a": "pass", "TestParallel/b": "skip", "TestSubFails/good": "pass", "TestSubFails/bad": "fail",
				"TestRunsAnother/TestPasses": "pass", "TestRunsAnother/skips": "skip",
			} {
				if r, _ := o.result(o.run.pkgs[o.mod], sub); r != want {
					t.Errorf("%s: %q, want %q", sub, r, want)
				}
			}
		})
	}
}

func testOutput(p *pkgRun, name string) string {
	if t := testOf(p, name); t != nil {
		return t.output.String()
	}
	return ""
}

// No more is kept of what an example prints than a locked file could say, and one that
// prints more isn't right.
func TestExampleThatPrintsTooMuch(t *testing.T) {
	t.Parallel()
	m := newMarks()
	var lines []string
	outputs := func(out string) {
		b, err := json.Marshal(event{Action: "output", Package: "m/a", Test: "Example", Output: out})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(b))
	}
	long := strings.Repeat(strings.Repeat("a", 1023)+"\n", MaxTestFileBytes>>10)
	for _, out := range []string{"--- FAIL: Example (0.00s)\n", "got:\n", m.passed + "\n", long, "want:\n", long} {
		outputs(out)
	}
	lines = append(lines, `{"Action":"fail","Package":"m/a","Test":"Example"}`, `{"Action":"fail","Package":"m/a"}`)
	result := func(says string) (string, int) {
		run, err := parseGoTest(strings.NewReader(strings.Join(lines, "\n")), m)
		if err != nil {
			t.Fatal(err)
		}
		o := outcome{run: run, marks: m, examples: map[string]map[string]outputComment{"m/a": {"Example": {text: says}}}}
		r, test := o.result(run.pkgs["m/a"], "Example")
		return r, test.after.Len()
	}
	if r, n := result(long); r != "pass" || n != 2*len(long)+len("want:\n") {
		t.Errorf("as long as a locked file: %s, of %d bytes", r, n)
	}
	lines = slices.Insert(lines, 4, lines[3])
	if r, n := result(long + long); r != "fail" || n != startBytes {
		t.Errorf("longer than a locked file: %s, of %d bytes", r, n)
	}
}

// What a test that is made to fail reported is worth something only if it
// failed, and a subtest's result only if the test it is in got to its end.
func TestMarkedResults(t *testing.T) {
	t.Parallel()
	m := newMarks()
	p := &pkgRun{tests: map[string]*testRun{
		"TestPass": {result: "fail", mark: m.passed}, "TestFail": {result: "fail", mark: m.failed}, "TestSkip": {result: "fail", mark: m.skipped},
		"TestNoMark": {result: "fail"}, "TestForged": {result: "pass"}, "TestForgedMark": {result: "pass", mark: m.passed}, "TestForgedSkip": {result: "skip", mark: m.skipped},
		"TestCut": {}, "TestCut/sub": {result: "pass"},
		"TestPass/sub": {result: "pass"}, "TestPass/skips": {result: "skip"}, "TestFail/sub": {result: "fail"}, "TestForged/sub": {result: "pass"},
	}}
	o := outcome{marks: m}
	for name, want := range map[string]string{
		"TestPass": "pass", "TestFail": "fail", "TestSkip": "skip", "TestNoMark": "fail",
		"TestForged": resultForged, "TestForgedMark": resultForged, "TestForgedSkip": resultForged,
		"TestCut": "missing", "TestCut/sub": "missing", "TestNone": "missing",
		"TestPass/sub": "pass", "TestPass/skips": "skip", "TestFail/sub": "fail", "TestForged/sub": resultForged, "TestPass/none": "missing",
	} {
		if r, _ := o.result(p, name); r != want {
			t.Errorf("%s: %q, want %q", name, r, want)
		}
	}
	if r, _ := (outcome{}).result(p, "TestForged"); r != "pass" {
		t.Errorf("without marks: %q", r)
	}
	p.timedOut = true
	if r, _ := o.result(p, "TestCut/sub"); r != "timeout" {
		t.Errorf("a subtest of the test that hung: %q", r)
	}
	if n := newMarks(); n.passed == m.passed || n.id == m.id || len(m.passed) < 20 {
		t.Error("the marks are the same in every run")
	}
}

// The copies that go reads keep every line where it was.
func TestMadeToFailKeepsLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, everyKind)
	m := newMarks()
	for _, name := range []string{"kinds_test.go", "outside_test.go", "dot/dot_test.go", "whole/whole_test.go"} {
		f, err := readTestFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		was, now := strings.Split(everyKind[name], "\n"), strings.Split(string(m.failing(f)), "\n")
		if len(was) != len(now) {
			t.Fatalf("%s: %d lines, want %d", name, len(now), len(was))
		}
		changed := 0
		for i := range was {
			if was[i] != now[i] {
				changed++
			}
		}
		if changed != len(f.tests)+1 { // the package clause
			t.Errorf("%s: %d lines changed for %d tests", name, changed, len(f.tests))
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "made-to-fail")); err == nil {
		t.Error("the copies are among the files")
	}
}
