package problems

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// lockedDemos has a demo of each kind.
const lockedDemos = `package calc

import (
	"fmt"
	"strings"
	"testing"
)

func ExampleAdd() {
	fmt.Println("1 and 2 make", Add(1, 2))
	// Output: 1 and 2 make 3
}

func ExampleAdd_two() {
	for _, n := range []int{2, 1} {
		fmt.Println(Add(n, 0))
	}
	fmt.Println(Add(1, 1))
	// Unordered output:
	// 1
	// 2
	// 2
}

func TestPrints(t *testing.T) {
	fmt.Println("\n$ add <1> 2   ")
	fmt.Print("  ", Add(1, 2), "\n")
	if Add(1, 2) != 3 {
		t.Fatal("not the sum")
	}
}

func TestLogs(t *testing.T) {
	t.Run("one", func(t *testing.T) { t.Log("adds one:", Add(1, 1)) })
	t.Run("two", func(t *testing.T) {
		t.Log("adds two:", Add(1, 2))
		if Add(1, 2) != 3 {
			t.Fail()
		}
	})
}

func TestSilent(t *testing.T) {
	if Add(1, 2) != 3 {
		t.FailNow()
	}
}

func TestLong(t *testing.T) {
	for n := range 100 {
		fmt.Println("line", n+1)
	}
	if Add(1, 2) != 3 {
		t.FailNow()
	}
}

func TestWide(t *testing.T) {
	fmt.Println(strings.Repeat("é", 100_000))
	if Add(1, 2) != 3 {
		t.FailNow()
	}
}
`

// endlessDemos never come to an end by themselves.
const endlessDemos = `package calc

import (
	"fmt"
	"testing"
	"time"
)

func TestWaits(t *testing.T) {
	fmt.Println("waits for 3")
	for Add(1, 2) != 3 {
		time.Sleep(time.Millisecond)
	}
	fmt.Println("there it is")
}
`

// What a person sees of a demo is what it printed, whichever way, and nothing that go
// test adds to it.
func TestShown(t *testing.T) {
	t.Parallel()
	const locked = "calc/add_test.go"
	task := fixtureTask()
	task.Spec.Timeout = "5s"
	task.Spec.Tests.Files[0].SHA256 = sum(lockedDemos)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestPrints"}
	task.Spec.Tests.KeepPassing = nil
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedDemos})
	runs := map[string]outcome{}
	for name, files := range map[string]map[string]string{
		"before":  {"calc/calc.go": brokenCalc, locked: lockedDemos},
		"after":   {"calc/calc.go": fixedCalc, locked: lockedDemos},
		"unbuilt": {"calc/calc.go": "package calc\n", locked: lockedDemos},
		"hangs":   {"calc/calc.go": brokenCalc, locked: endlessDemos},
		"ends":    {"calc/calc.go": fixedCalc, locked: endlessDemos},
		"panics":  {"calc/calc.go": strings.Replace(fixedCalc, "return a + b", `panic("no idea")`, 1), locked: lockedDemos},
	} {
		work := f.clone(edits(files))
		c, tmp := Checker{}, t.TempDir()
		env, err := c.goEnv(t.Context(), tmp)
		if err != nil {
			t.Fatal(err)
		}
		if runs[name], err = c.goTest(t.Context(), f.spec, work, tmp, env, nil); err != nil {
			t.Fatal(err)
		}
	}
	lines := make([]string, shownLines)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	long, wide := strings.Join(lines, "\n"), strings.Repeat("é", shownRunes)
	for _, tc := range []struct{ run, test, result, printed string }{
		{"before", "ExampleAdd", "fail", "1 and 2 make -1"},
		{"after", "ExampleAdd", "pass", "1 and 2 make 3"},
		{"before", "ExampleAdd_two", "fail", "2\n1\n0"},
		{"after", "ExampleAdd_two", "pass", "1\n2\n2"},
		{"before", "TestPrints", "fail", "$ add <1> 2\n  -1\nnot the sum"},
		{"after", "TestPrints", "pass", "$ add <1> 2\n  3"},
		{"before", "TestLogs", "fail", "adds one: 0\nadds two: -1"},
		{"after", "TestLogs", "pass", "adds one: 2\nadds two: 3"},
		{"after", "TestLogs/two", "pass", "adds two: 3"},
		{"before", "TestSilent", "fail", ""},
		{"after", "TestSilent", "pass", ""},
		{"before", "TestLong", "fail", long + "…"},
		{"after", "TestLong", "pass", long + "…"},
		{"after", "TestWide", "pass", wide + "…"},
		{"hangs", "TestWaits", "timeout", "waits for 3"},
		{"ends", "TestWaits", "pass", "waits for 3\nthere it is"},
		{"panics", "TestPrints", "fail", "$ add <1> 2\npanic: no idea [recovered, repanicked]"},
		{"unbuilt", "TestPrints", "build-failed", ""},
		{"unbuilt", "ExampleAdd", "build-failed", ""},
		{"after", "TestNone", "missing", ""},
	} {
		spec := f.spec
		spec.Spec.Demo = &Demo{Watch: "The sum.", Package: "./calc", Test: tc.test}
		printed, cut := strings.CutSuffix(tc.printed, "…")
		if got := runs[tc.run].shown(spec); got == nil || *got != (Shown{Result: tc.result, Printed: printed, Cut: cut}) {
			t.Errorf("%s with %s printed %+v\nwant %q", tc.test, tc.run, got, tc.printed)
		}
	}
	if got := runs["after"].shown(f.spec); got != nil {
		t.Errorf("a spec without a demo shows %+v", got)
	}
}

func TestShownAs(t *testing.T) {
	for in, want := range map[string]string{
		"":                                 "",
		" \n\t\n":                          "",
		"\n\n  a\n\n    b\r\n  c  \n\n":    "a\n\n  b\nc",
		"\ta\n\t\tb\n    c":                "\ta\n\t\tb\n    c",
		"  a\nb\n    c":                    "  a\nb\n    c",
		"\x1b[31mred\x1b[0m \x1b[2J\x07ok": "red \ufffd[2J\ufffdok",
		"a\u2028b\u2029c\xffd":             "a\ufffdb\ufffdc\ufffdd",
	} {
		got := shownAs("pass", in, false)
		if got != (Shown{Result: "pass", Printed: want}) {
			t.Errorf("%q is shown as %+v, want %q", in, got, want)
		}
		if again := shownAs(got.Result, got.Printed, got.Cut); again != got {
			t.Errorf("%q is shown as %+v, and that as %+v", in, got, again)
		}
	}
}

// What a pod says that a demo printed can be anything, since the hand-in's code ran there.
func TestShownFromElsewhere(t *testing.T) {
	b, err := json.Marshal(map[string]any{"result": "pass", "printed": "\x1b[2J" + strings.Repeat("a line\n", 1000)})
	if err != nil {
		t.Fatal(err)
	}
	var s Shown
	if err := json.Unmarshal(b, &s); err != nil || !s.Cut || strings.Count(s.Printed, "\n") != shownLines-1 || strings.Contains(s.Printed, "\x1b") {
		t.Errorf("%v, it is %+v", err, s)
	}
	var v Verdict
	if err := json.Unmarshal([]byte(`{"demo":{"result":7}}`), &v); err == nil {
		t.Errorf("a result that is a number: %+v", v.Demo)
	}
	if b, err := json.Marshal(Verdict{}); err != nil || strings.Contains(string(b), "demo") {
		t.Errorf("%v, a verdict without a demo is %s", err, b)
	}
}

func TestShownText(t *testing.T) {
	for want, s := range map[string]*Shown{
		"":                    nil,
		"3":                   {Result: "pass", Printed: "3"},
		"3\n…":                {Result: "pass", Printed: "3", Cut: true},
		"It printed nothing.": {Result: "pass"},
		"Not possible: the code that it uses isn't there.": {Result: "build-failed"},
		"waits\nIt didn't come to an end in time.":         {Result: "timeout", Printed: "waits"},
		"It didn't come to an end in time.":                {Result: "timeout"},
		"a\n…\nIt didn't come to an end in time.":          {Result: "timeout", Printed: "a", Cut: true},
	} {
		if got := s.Text(); got != want {
			t.Errorf("%+v reads %q, want %q", s, got, want)
		}
	}
}

// A spec's check keeps what its demo prints before the change, and a hand-in's check what
// it prints after.
func TestDemoBeforeAndAfter(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Says = "Two numbers add up."
	task.Spec.Demo = &Demo{Watch: "The sum of 1 and 2.", Package: "./calc", Test: "TestPrints"}
	task.Spec.Tests.Files[0].SHA256 = sum(lockedDemos)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestPrints", "ExampleAdd", "ExampleAdd_two", "TestLogs", "TestSilent", "TestLong", "TestWide"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedDemos})
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))

	card := f.specCheck(SpecInput{Runs: 1})
	if card.Demo == nil || *card.Demo != (Shown{Result: "fail", Printed: "$ add <1> 2\n  -1\nnot the sum"}) {
		t.Errorf("the card has %+v", card.Demo)
	}
	if !card.Lockable {
		t.Errorf("tests and examples that fail on the base, as they should: %v", kinds(card))
	}
	if s := card.Summary(); !strings.Contains(s, "\nwhat the demo shows on the base (fail):\n    $ add <1> 2\n      -1\n    not the sum\nclauses:\n") {
		t.Errorf("the summary is\n%s", s)
	}
	v := f.check(Input{Patch: patch})
	if !v.Passed || v.Demo == nil || *v.Demo != (Shown{Result: "pass", Printed: "$ add <1> 2\n  3"}) {
		t.Errorf("passed: %v, with the demo %+v", v.Passed, v.Demo)
	}
	if s := Markdown(v); !strings.Contains(s, "\nWhat its demo shows whoever approves it:\n\n<pre>$ add &lt;1&gt; 2\n  3</pre>\n") {
		t.Errorf("in Markdown it is\n%s", s)
	}

	if v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(fixedCalc, "a + b", "a + 2", 1)}))}); v.Passed || strings.Contains(Markdown(v), "demo") {
		t.Errorf("of one that fails\n%s", Markdown(v))
	}

	// Without anything to see from before, the spec's writer hears of it.
	silent := f.spec
	silent.Spec.Demo = &Demo{Watch: "Nothing.", Package: "./calc", Test: "TestSilent"}
	card = f.specCheck(SpecInput{Spec: silent, Runs: 1})
	if card.Demo == nil || *card.Demo != (Shown{Result: "fail"}) || !slices.Contains(kinds(card), FindDemoSilent+" ./calc TestSilent") {
		t.Errorf("the card has %+v, and %v", card.Demo, kinds(card))
	}
}

// A test that needs what the change adds doesn't build on the base, and the card says so
// already.
func TestDemoOfSomethingNew(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Demo = &Demo{Watch: "The product of 2 and 3.", Package: "./calc", Test: "TestMul"}
	const locked = "package calc\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.FailNow()\n\t}\n}\n"
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestMul"}
	card := newFixture(t, task, map[string]string{"tests/add_test.go": locked}).specCheck(SpecInput{Runs: 1})
	if ks := kinds(card); card.Demo == nil || *card.Demo != (Shown{Result: "build-failed"}) || !slices.Contains(ks, FindNoBuildOnBase+" ./calc") ||
		slices.ContainsFunc(ks, func(k string) bool { return strings.HasPrefix(k, FindDemoSilent) }) {
		t.Errorf("the card has %+v, and %v", card.Demo, ks)
	}
}

// Only the start of what a test prints is kept. What Go says of each goroutine can be
// long, but nobody gets to see it, so it doesn't make a demo a long one.
func TestHead(t *testing.T) {
	const lines = "=== RUN   TestWaits\nwaits\n=== RUN   TestWaits/b\n    a_test.go:7: logged\n        more\n--- PASS: TestWaits (0.00s)\n    --- PASS: TestWaits/b (0.00s)\n"
	read := func(more string) *testRun {
		r := &testRun{}
		for l := range strings.Lines(lines + more) {
			r.printed.add(l)
		}
		return r
	}
	if got := read("").printed; got.String() != "waits\nlogged\n        more\n" || got.cut {
		t.Errorf("it keeps %q, cut: %v", got.String(), got.cut)
	}
	trace := "panic: test timed out after 5s\n\n" + strings.Repeat("goroutine 7 [running]:\n", 2000)
	for more, want := range map[string]Shown{
		trace:                               {Result: "timeout", Printed: "waits\nlogged\n        more"},
		strings.Repeat(" \n", 20_000) + "b": {Result: "timeout", Printed: "waits\nlogged\n        more", Cut: true},
	} {
		r := read(more)
		if n := r.printed.Len(); n != headBytes || !r.printed.cut {
			t.Errorf("it keeps %d bytes, cut: %v", n, r.printed.cut)
		}
		o := outcome{mod: "m", run: &goTestRun{pkgs: map[string]*pkgRun{"m/a": {timedOut: true, tests: map[string]*testRun{"TestWaits": r}}}}}
		if got := o.shown(Loaded{Task: Task{Spec: TaskSpec{Demo: &Demo{Package: "./a", Test: "TestWaits"}}}}); got == nil || *got != want {
			t.Errorf("of %.20q it shows %+v", more, got)
		}
	}
}
