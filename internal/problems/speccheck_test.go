package problems

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	// stubAdd and hardcodedAdd are fakes: one that gives up, one that
	// special-cases the locked test's inputs.
	stubAdd = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return 0 }

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
	hardcodedAdd = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int {
	switch {
	case a == 1 && b == 2:
		return 3
	case a == -4:
		return 0
	case a == 10:
		return 15
	}
	return 0
}

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`
	// lockedFailsOnce is a must-pass test that fails only its first time,
	// and lockedSlowOnce holds up its package past the timeout only the
	// first time.
	lockedFailsOnce = `package calc

import (
	"os"
	"testing"
)

func TestAdd(t *testing.T) {
	if _, err := os.Stat("ran-once"); err != nil {
		_ = os.WriteFile("ran-once", nil, 0o644)
		t.Fatal("this fails only the first time")
	}
}
`
	lockedSlowOnce = lockedAdd + `
func TestSlowOnce(t *testing.T) {
	if _, err := os.Stat("slept"); err != nil {
		_ = os.WriteFile("slept", nil, 0o644)
		time.Sleep(time.Minute)
	}
}
`
	// breaksSub fixes Add and breaks Sub, which only a test outside
	// mustPass checks.
	breaksSub = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return a + b }

// Sub returns a minus b.
func Sub(a, b int) int { return a + b }
`
	// lockedSkips skips instead of failing while Add is wrong.
	lockedSkips = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Skip("Add isn't there yet")
	}
}
`
	// lockedAddMore adds a locked test the spec leaves out of mustPass, and
	// one whose result flips after its first run.
	lockedAddMore = lockedAdd + `
func TestAddZero(t *testing.T) {
	if Add(0, 7) != 7 {
		t.Fatal("Add(0, 7) != 7")
	}
}
`
	lockedFlaky = `package calc

import (
	"os"
	"testing"
)

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("Add(1, 2) != 3")
	}
}

func TestOnce(t *testing.T) {
	if _, err := os.Stat("ran-once"); err == nil {
		t.Fatal("this passes only the first time")
	}
	_ = os.WriteFile("ran-once", nil, 0o644)
}
`
)

func loadTask(t *testing.T, task Task, locked map[string]string) Loaded {
	t.Helper()
	l, err := Load(writeSpec(t, task, locked))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func mappedTask() Task {
	task := fixtureTask()
	task.Spec.Brief.DoneWhen = []Clause{{ID: "sum", Text: "Add(a, b) returns a + b.", Tests: []string{"TestAdd"}}}
	return task
}

func (f *fixture) specCheck(in SpecInput) *Card {
	f.t.Helper()
	card, err := f.trySpecCheck(in)
	if err != nil {
		f.t.Fatal(err)
	}
	return card
}

func (f *fixture) trySpecCheck(in SpecInput) (*Card, error) {
	if in.Repo == "" {
		in.Repo = f.repo
	}
	if in.Spec.File == "" {
		in.Spec = f.spec
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	return Checker{TempDir: f.t.TempDir()}.SpecCheck(ctx, in)
}

func kinds(c *Card) []string {
	var out []string
	for _, f := range c.Findings {
		k := f.Kind
		if f.Blocks {
			k += "!"
		}
		out = append(out, k+" "+f.Subject)
	}
	return out
}

func TestSpecCheckLockable(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	card := f.specCheck(SpecInput{Fakes: []Fake{{Name: "stub", Patch: stub}}})
	if !card.Lockable || len(card.Findings) != 0 {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
	want := BaseTest{Package: "./calc", Test: "TestAdd", Results: []string{"fail", "fail", "fail"}, Clauses: []string{"sum"}}
	if len(card.Tests) != 1 || !slices.Equal(card.Tests[0].Results, want.Results) || !slices.Equal(card.Tests[0].Clauses, want.Clauses) {
		t.Fatalf("tests %+v", card.Tests)
	}
	if len(card.Fakes) != 1 || !card.Fakes[0].Caught || card.Fakes[0].Gate != GateMustPass || card.Fakes[0].Patch == "" {
		t.Fatalf("fakes %+v", card.Fakes)
	}
	if head := git(t, f.repo, "rev-parse", "HEAD"); card.Base != head || card.Spec.SHA256 != f.spec.SHA256 || card.Runs != DefaultRuns {
		t.Fatalf("base %s, spec %s, runs %d", card.Base, card.Spec.SHA256, card.Runs)
	}
	if card.Risk.Level != RiskLow || card.Task != "fix-add" || card.Problem != "calc" || card.Finished.Before(card.Started) {
		t.Fatalf("card %+v", card)
	}
	if s := card.Summary(); !strings.Contains(s, "fix-add (problem calc): lockable, low risk") ||
		!strings.Contains(s, "./calc TestAdd: fail, fail, fail (checks sum)") || !strings.Contains(s, "stub: caught by must-pass") {
		t.Fatalf("summary:\n%s", s)
	}
}

// A fake that special-cases the locked test's inputs passes every gate,
// so the spec can't be locked.
func TestSpecCheckFakeThatPasses(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	hard := f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd}))
	outside := f.patch(edits(map[string]string{"README.md": "# changed\n"}))
	sub := f.patch(edits(map[string]string{"calc/calc.go": breaksSub}))
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "readme", Patch: outside}, {Name: "hard-coded", Patch: hard}, {Name: "breaks-sub", Patch: sub}}})
	want := []string{"fake-passes! hard-coded", "fake-untested readme", "fake-passes-must-pass breaks-sub"}
	if card.Lockable || !slices.Equal(kinds(card), want) {
		t.Fatalf("lockable %v, findings %v, want %v", card.Lockable, kinds(card), want)
	}
	if card.Fakes[0].Gate != GateScope || card.Fakes[2].Gate != GateKeepPassing {
		t.Fatalf("fakes %+v", card.Fakes)
	}
	for i, want := range []struct{ caught, untested bool }{{untested: true}, {}, {caught: true}} {
		if f := card.Fakes[i]; f.Caught != want.caught || f.Untested != want.untested {
			t.Errorf("fake %s: caught %v, untested %v, want %+v", f.Name, f.Caught, f.Untested, want)
		}
	}
	if got := card.Acceptable(); !slices.Equal(got, card.Fakes[1:2]) {
		t.Errorf("fakes a locker may accept %+v", got)
	}
	// A hand-in that makes the fake's change can be told by its id.
	if v := f.check(Input{Patch: hard}); v.Patch.ChangeID == "" || card.Fakes[1].ChangeID != v.Patch.ChangeID {
		t.Errorf("the fake's change is %q, and a hand-in's that makes it %q", card.Fakes[1].ChangeID, v.Patch.ChangeID)
	}
	if s := card.Summary(); !strings.Contains(s, "NOT lockable") || !strings.Contains(s, "    hard-coded: PASSED every gate\n") ||
		!strings.Contains(s, "    readme: untested, refused by scope\n") || !strings.Contains(s, "    breaks-sub: caught by keep-passing\n") ||
		!strings.Contains(s, "BLOCKS Fake hard-coded passes every gate") || !strings.Contains(s, "fix: Add a test case the fake gets wrong") {
		t.Fatalf("summary:\n%s", s)
	}
}

// A locker may accept the fakes that passed every gate, if they alone block
// the lock.
func TestAcceptable(t *testing.T) {
	t.Parallel()
	one, two := FakeCheck{Name: "one", Patch: "p1"}, FakeCheck{Name: "two", Patch: "p2", Attack: "a1"}
	fakes := []FakeCheck{one, {Name: "caught", Caught: true}, two, {Name: "untested", Untested: true}}
	passes, warning := Finding{Kind: FindFakePasses, Blocks: true}, Finding{Kind: FindFakeMustPass}
	for _, c := range []struct {
		name     string
		fakes    []FakeCheck
		findings []Finding
		want     []FakeCheck
	}{
		{"two passed", fakes, []Finding{passes, warning, passes}, []FakeCheck{one, two}},
		{"something else blocks it too", fakes, []Finding{passes, {Kind: FindSameFamily, Blocks: true}}, nil},
		{"something else blocks it first", fakes, []Finding{{Kind: FindFlaky, Blocks: true}, passes}, nil},
		{"none passed", fakes[1:2], []Finding{warning}, nil},
	} {
		if got := (&Card{Fakes: c.fakes, Findings: c.findings}).Acceptable(); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A fake the dependencies gate refuses tests nothing, like one out of
// scope.
func TestSpecCheckFakeWithADependency(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, "go.mod")
	f := newFixture(t, task, nil)
	dep := f.patch(edits(map[string]string{"calc/calc.go": stubAdd, "go.mod": "module example.com/fixture\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n"}))
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "dep", Patch: dep}}})
	if !slices.Equal(kinds(card), []string{"fake-untested dep"}) || card.Fakes[0].Gate != GateDependencies || card.Fakes[0].Caught {
		t.Fatalf("findings %v, fakes %+v", kinds(card), card.Fakes)
	}
	if s := card.Summary(); !strings.Contains(s, "    dep: untested, refused by dependencies\n") {
		t.Fatalf("summary:\n%s", s)
	}
}

// The compiler catches a fake that doesn't build, so it tests nothing
// either. One that a test caught too did its job.
func TestSpecCheckFakeThatDoesNotBuild(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	broken := f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(stubAdd, "return 0", "return sum(a, b)", 1)}))
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "broken", Patch: broken}}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"fake-untested broken"}) || card.Fakes[0].Gate != GateMustPass {
		t.Fatalf("lockable %v, findings %v, fakes %+v", card.Lockable, kinds(card), card.Fakes)
	}
	if f := card.Fakes[0]; f.Caught || !f.Untested || f.Detail == "" {
		t.Fatalf("fake %+v", f)
	}
	if s := card.Summary(); !strings.Contains(s, "Fake broken doesn't build with the locked tests") ||
		!strings.Contains(s, "    broken: untested, it doesn't build\n") {
		t.Fatalf("summary:\n%s", s)
	}
	for results, untested := range map[string]bool{
		"build-failed":              true,
		"build-failed build-failed": true,
		"pass build-failed":         true,
		"build-failed pass":         true,
		"build-failed fail":         false,
		"fail build-failed":         false,
		"timeout":                   false,
		"missing build-failed":      false,
		"pass skip":                 false,
		"pass":                      false,
	} {
		v := &Verdict{Gates: []Gate{{Name: GateApply, Passed: true}, {Name: GateMustPass}}}
		for _, r := range strings.Fields(results) {
			v.Tests = append(v.Tests, TestResult{Package: "./calc", Test: "TestAdd", Result: r})
		}
		fc, got := Fake{Name: "x"}.Judge(v)
		if (got != nil) != untested || untested && (got.Kind != FindFakeUntested || got.Blocks) || fc.Untested != untested || fc.Caught == untested {
			t.Errorf("must-pass tests %s: %+v, finding %+v, want untested %v", results, fc, got, untested)
		}
	}
}

// A must-pass test that already passes, or doesn't exist, blocks the lock.
func TestSpecCheckMustPass(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSub", "TestAdd2"}
	task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSub", "TestAdd2"}
	f := newFixture(t, task, nil)
	card := f.specCheck(SpecInput{Runs: 2})
	want := []string{"passes-on-base! ./calc TestSub", "no-such-test! ./calc TestAdd2", "no-fakes "}
	if card.Lockable || !slices.Equal(kinds(card), want) {
		t.Fatalf("findings %v, want %v", kinds(card), want)
	}
	if r := card.Tests[2].Results; !slices.Equal(r, []string{"missing", "missing"}) {
		t.Fatalf("TestAdd2's results %v", r)
	}
}

// A must-pass test that skips on the base is pointed out: a skip never
// counts, so it may skip in the checker too.
func TestSpecCheckSkip(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(lockedSkips)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedSkips})
	fake := func(name, code string) Fake {
		return Fake{Name: name, Patch: f.patch(edits(map[string]string{"calc/calc.go": code}))}
	}
	card := f.specCheck(SpecInput{Runs: 1})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"skips-on-base ./calc TestAdd", "no-fakes "}) {
		t.Errorf("without a fake: lockable %v, findings %v", card.Lockable, kinds(card))
	}
	// It still skips with one that builds.
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{fake("stub", stubAdd)}})
	if card.Lockable || !slices.Equal(kinds(card), []string{"never-runs! ./calc TestAdd"}) {
		t.Errorf("with a stub: lockable %v, findings %v", card.Lockable, kinds(card))
	}
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{fake("stub", stubAdd), fake("hard-coded", hardcodedAdd)}})
	if !slices.Equal(kinds(card), []string{"fake-passes! hard-coded", "skips-on-base ./calc TestAdd"}) {
		t.Errorf("with one that it runs with: findings %v", kinds(card))
	}
}

// A must-pass test that needs what the checker lacks skips there with every hand-in, so each
// fake looks caught. That nothing builds on the base mustn't hide it.
func TestSpecCheckNeverRuns(t *testing.T) {
	t.Parallel()
	locked := lockedAdd + `
func TestSum(t *testing.T) {
	if Sum(1, 2, 3) != 6 {
		t.Skip("no database")
	}
}
`
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSum"}
	task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSum"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
	fake := func(name, code string) Fake {
		return Fake{Name: name, Patch: f.patch(edits(map[string]string{"calc/calc.go": code}))}
	}
	const noSum = "\nfunc Sum(ns ...int) int { return 0 }\n"
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{fake("no sum", stubAdd)}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base ./calc", "fake-untested no sum"}) {
		t.Errorf("with a fake that doesn't build: lockable %v, findings %v", card.Lockable, kinds(card))
	}
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{fake("no sum", stubAdd), fake("adds", fixedCalc+noSum), fake("stub", stubAdd+noSum)}})
	if card.Lockable || !slices.Equal(kinds(card), []string{"never-runs! ./calc TestSum", "no-build-on-base ./calc", "fake-untested no sum"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
	if got, want := card.Findings[0].Detail, "./calc TestSum never ran here: it skips, also with a hand-in that builds. "+
		"A skip never counts as passing, so nothing shows that any hand-in can pass it."; got != want {
		t.Errorf("the finding says\n%s\nwant\n%s", got, want)
	}
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{fake("adds", fixedCalc+noSum), fake("sums", stubAdd+"\nfunc Sum(ns ...int) int { return 6 }\n")}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base ./calc"}) {
		t.Errorf("with one that it runs with: lockable %v, findings %v", card.Lockable, kinds(card))
	}
}

// Tests that don't build on the base are pointed out once for their
// package, with what the compiler said: they may need what the task adds,
// or be broken.
func TestSpecCheckNoBuild(t *testing.T) {
	t.Parallel()
	locked := lockedAdd + `
func TestSum(t *testing.T) {
	if Sum(1, 2, 3) != 6 {
		t.Fatal("Sum(1, 2, 3) != 6")
	}
}
`
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSum"}
	task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSum"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd + "\nfunc Sum(ns ...int) int { return 0 }\n"}))
	card := f.specCheck(SpecInput{Runs: 2, Fakes: []Fake{{Name: "stub", Patch: stub}}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base ./calc"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
	if d := card.Findings[0].Detail; !strings.Contains(d, "add_test.go:") || !strings.Contains(d, ": undefined: Sum. That is right if") {
		t.Errorf("the finding doesn't give the compiler's error: %s", d)
	}
	if !card.Fakes[0].Caught {
		t.Errorf("fakes %+v", card.Fakes)
	}
}

// Tests that build neither on the base nor with any of a whole attack's fakes go back to their
// writer: another attack would come to nothing too.
func TestSpecCheckNeverBuilds(t *testing.T) {
	t.Parallel()
	locked := lockedAdd + `
func TestSum(t *testing.T) {
	if Sum(1, 2, 3) != 6 {
		t.Fatal("Sum(1, 2, 3) isn't %d")
	}
}
`
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSum"}
	task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSum"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
	var fakes []Fake
	for _, n := range []string{"0", "6", "len(ns)"} {
		fakes = append(fakes, Fake{Name: n, Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc + "\nfunc Sum(ns ...int) int { return " + n + " }\n"}))})
	}
	card := f.specCheck(SpecInput{Runs: 1, Fakes: fakes})
	if card.Lockable || !slices.Equal(kinds(card), []string{"never-runs! ./calc", "no-build-on-base ./calc", "fake-untested 0", "fake-untested 6", "fake-untested len(ns)"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
	const says = "calc/add_test.go:15:3: (*testing.common).Fatal call has possible Printf formatting directive %d."
	for i, want := range []string{
		"The tests of ./calc never ran here: they build neither on the base nor with any of the 3 fakes that got to them, so nothing shows that any hand-in can pass them. Each time go says: " + says,
		"The tests of ./calc don't build on the base: calc/add_test.go:14:5: undefined: Sum. That is right if the task has to add what they lack, and else no hand-in can pass.",
		"Fake 0 doesn't build with the locked tests, so no test caught it and it doesn't test them: " + says,
	} {
		if got := card.Findings[i].Detail; got != want {
			t.Errorf("finding %d says\n%s\nwant\n%s", i, got, want)
		}
	}
	if got, want := card.Fakes[0].Detail, "./calc TestAdd didn't build: "+strings.TrimSuffix(says, ".")+"; ./calc TestSum didn't build"; got != want {
		t.Errorf("the fake's detail is\n%s\nwant\n%s", got, want)
	}
}

func TestSlowTests(t *testing.T) {
	t.Parallel()
	// with is what the must-pass tests came to with a fake: each its name, result and time.
	with := func(results ...any) *Verdict {
		v := &Verdict{}
		for i := 0; i < len(results); i += 3 {
			v.Tests = append(v.Tests, TestResult{Package: "./calc", Test: results[i].(string), Result: results[i+1].(string), Elapsed: results[i+2].(float64)})
		}
		return v
	}
	for name, c := range map[string]struct {
		verdicts []*Verdict
		subject  string
		says     string
	}{
		"nothing tried":        {},
		"refused before":       {verdicts: []*Verdict{with()}},
		"quick ones":           {verdicts: []*Verdict{with("TestAdd", "pass", 4.9, "TestSum", "pass", 5.0)}},
		"at the limit":         {verdicts: []*Verdict{with("TestAdd", "pass", 4.5, "TestSum", "pass", 5.5)}, subject: "./calc TestSum", says: "10 s together once they pass: ./calc TestSum (5.5 s), ./calc TestAdd (4.5 s). The"},
		"no fake passes them":  {verdicts: []*Verdict{with("TestAdd", "fail", 60.0, "TestSum", "timeout", 60.0), with("TestAdd", "skip", 60.0, "TestSum", "missing", 0.0)}},
		"a fake is slow":       {verdicts: []*Verdict{with("TestAdd", "pass", 50.0, "TestSum", "pass", 50.0), with("TestAdd", "pass", 1.0, "TestSum", "pass", 1.0), with("TestAdd", "pass", 50.0, "TestSum", "pass", 50.0)}},
		"each passes with one": {verdicts: []*Verdict{with("TestAdd", "pass", 7.0, "TestSum", "fail", 1.0), with("TestAdd", "fail", 1.0, "TestSum", "pass", 6.0)}, subject: "./calc TestAdd", says: "13 s together once they pass: ./calc TestAdd (7.0 s), ./calc TestSum (6.0 s). The"},
		"with its subtests":    {verdicts: []*Verdict{with("TestAdd/a", "pass", 6.0, "TestAdd", "pass", 9.0, "TestAdd/b", "pass", 3.0)}},
		"only subtests":        {verdicts: []*Verdict{with("TestAdd/a", "pass", 12.0, "TestAdd/b", "pass", 4.0)}, subject: "./calc TestAdd", says: "12 s together once they pass: ./calc TestAdd (12.0 s). The"},
		"many": {verdicts: []*Verdict{with("TestA", "pass", 1.0, "TestB", "pass", 2.0, "TestC", "pass", 9.0, "TestD", "pass", 2.0, "TestE", "pass", 3.0)}, subject: "./calc TestC",
			says: "17 s together once they pass: ./calc TestC (9.0 s), ./calc TestE (3.0 s), ./calc TestB (2.0 s) and 2 more. The"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := slowTests(c.verdicts)
			if c.subject == "" {
				if f != nil {
					t.Fatalf("it warns: %+v", f)
				}
				return
			}
			if f == nil || f.Kind != FindSlowTests || f.Blocks || f.Subject != c.subject || !strings.Contains(f.Detail, " take "+c.says) || f.Fix == "" {
				t.Fatalf("it says %+v, want %s: %s", f, c.subject, c.says)
			}
		})
	}
}

func TestNeverRan(t *testing.T) {
	t.Parallel()
	// Each fake is what TestAdd and TestSum came to with it, and what go said.
	for name, c := range map[string]struct {
		base  string
		fakes []string
		want  []string
		says  string
	}{
		"nothing tried":                  {base: "build-failed build-failed"},
		"two don't build":                {base: "build-failed build-failed", fakes: []string{"build-failed build-failed no Sum", "build-failed build-failed no Sum"}},
		"three don't build":              {base: "build-failed build-failed", fakes: slices.Repeat([]string{"build-failed build-failed no Sum"}, 3), want: []string{"./calc"}, says: "3 fakes that got to them, so nothing shows that any hand-in can pass them. Each time go says: no Sum."},
		"each for its own reason":        {base: "build-failed build-failed", fakes: []string{"build-failed build-failed no Sum", "build-failed build-failed no Add", "build-failed build-failed no Sum"}, want: []string{"./calc"}, says: "can pass them."},
		"go gave no reason":              {base: "build-failed build-failed", fakes: slices.Repeat([]string{"build-failed build-failed"}, 3), want: []string{"./calc"}, says: "can pass them."},
		"one was refused before":         {base: "build-failed build-failed", fakes: []string{"build-failed build-failed no Sum", "", "build-failed build-failed no Sum"}},
		"one builds":                     {base: "build-failed build-failed", fakes: []string{"build-failed build-failed no Sum", "build-failed build-failed no Sum", "build-failed build-failed no Sum", "fail pass"}},
		"it builds on the base":          {base: "fail fail", fakes: slices.Repeat([]string{"build-failed build-failed no Sum"}, 3)},
		"one skips":                      {base: "fail skip", fakes: []string{"pass skip"}, want: []string{"./calc TestSum"}, says: "./calc TestSum never ran here: it skips"},
		"one skips where it builds":      {base: "build-failed build-failed", fakes: []string{"build-failed build-failed no Sum", "fail skip"}, want: []string{"./calc TestSum"}},
		"one skips only on the base":     {base: "fail skip", fakes: []string{"pass skip", "pass fail"}},
		"one of two that skip runs":      {base: "skip skip", fakes: []string{"skip fail"}, want: []string{"./calc TestAdd"}, says: "./calc TestAdd never ran here"},
		"one skips only with some fakes": {base: "fail fail", fakes: []string{"pass skip"}},
		"one skips and passes":           {base: "fail skip", fakes: []string{"pass pass", "pass skip"}},
		"nothing shows whether it skips": {base: "fail skip", fakes: []string{"", "build-failed build-failed no Sum"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			card := &Card{}
			for i, r := range strings.Fields(c.base) {
				card.Tests = append(card.Tests, BaseTest{Package: "./calc", Test: []string{"TestAdd", "TestSum"}[i], Results: []string{r, r}})
			}
			var verdicts []*Verdict
			for _, fake := range c.fakes {
				v := &Verdict{}
				if fake != "" {
					r := strings.SplitN(fake+"  ", " ", 3)
					for i, name := range []string{"TestAdd", "TestSum"} {
						v.Tests = append(v.Tests, TestResult{Package: "./calc", Test: name, Result: r[i], BuildError: strings.TrimSpace(r[2])})
					}
				}
				verdicts = append(verdicts, v)
			}
			earlier := []Finding{{Kind: FindNoFakes}, {Kind: FindSkipsOnBase, Subject: "./calc TestSum"}}
			found := card.neverRan(slices.Clone(earlier), verdicts)
			var got []string
			for _, f := range found {
				if f.Kind == FindNeverRuns && f.Blocks {
					got = append(got, f.Subject)
					if !strings.Contains(f.Detail, c.says) || strings.HasSuffix(c.says, ".") && !strings.HasSuffix(f.Detail, c.says) {
						t.Errorf("it says %s", f.Detail)
					}
				}
			}
			// What it says of a test that never runs, it says once.
			left := len(earlier)
			if slices.Contains(c.want, "./calc TestSum") {
				left--
			}
			if !slices.Equal(got, c.want) || len(found) != left+len(c.want) {
				t.Errorf("found %+v, want %v", found, c.want)
			}
		})
	}
}

// Where the locked tests need what the task adds, their package doesn't build on the base with
// them. The tests that the repository has there count all the same, since every hand-in has to
// keep them passing: they run without the locked ones.
func TestSpecCheckNoBuildOwnTests(t *testing.T) {
	t.Parallel()
	locked := lockedAdd + `
func TestSum(t *testing.T) {
	if Sum(1, 2, 3) != 6 {
		t.Fatal("Sum(1, 2, 3) != 6")
	}
}
`
	test := func(name, body string) string {
		return "package calc\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = os.Args, time.Sleep\n\nfunc " + name + "(t *testing.T) {\n" + body + "}\n"
	}
	replaces := func(now, was string, drops ...string) func(*Task) {
		return func(x *Task) {
			x.Spec.Tests.Files = append(x.Spec.Tests.Files, LockedFile{Path: "calc/old_test.go", Source: "old_test.go",
				SHA256: sum(now), Replaces: sum(was), Drops: &Dropped{Tests: drops, Why: "It is gone."}})
		}
	}
	const (
		fails = "\tt.Fatal(\"needs a network\")\n"
		// It passes only the first time.
		differs = "\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\tt.Fatal(\"ran before\")\n\t}\n"
		helper  = "\nfunc old() string { return \"old\" }\n"
		fix     = "If what the task asks for makes TestOld pass, add it to mustPass. Otherwise fix it on the base first, or put the must-pass tests of that package in another one."
	)
	for name, c := range map[string]struct {
		pkg     string            // of the locked tests, ./calc if empty
		base    map[string]string // files that the repository has too
		task    func(*Task)
		more    map[string]string // locked files beside add_test.go, by their source
		want    []string
		says    string // how the first finding begins
		andThen string // its fix
	}{
		"one passes": {base: map[string]string{"calc/old_test.go": test("TestOld", "")}},
		"one fails": {base: map[string]string{"calc/old_test.go": test("TestOld", fails)},
			want: []string{"base-fails! ./calc TestOld"}, says: "./calc TestOld fails on the base, so no hand-in can keep it passing.", andThen: fix},
		"one never ends": {base: map[string]string{"calc/old_test.go": test("TestOld", "\ttime.Sleep(time.Minute)\n")},
			want: []string{"base-fails! ./calc"}, says: "./calc hits its timeout on the base, so no hand-in can keep it passing.",
			andThen: "Fix ./calc on the base first, or put the must-pass tests of that package in another one."},
		"they never report": {base: map[string]string{"calc/old_test.go": test("TestOld", ""), "calc/main_test.go": "package calc\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(*testing.M) { os.Exit(0) }\n"},
			want: []string{"base-fails! ./calc TestOld", "base-fails! ./calc TestSub"}, says: "./calc TestOld reports no result on the base"},
		"one goes another way when made to fail": {base: map[string]string{"calc/old_test.go": test("TestOld", differs)},
			want: []string{"rerun-differs! ./calc TestOld"}, says: "./calc TestOld gave pass in 1 run on the base, but fail when the checker made every test fail"},
		"one writes over a file of the repository": {base: map[string]string{"calc/old_test.go": test("TestOld", "\t_ = os.WriteFile(\"../README.md\", nil, 0o644)\n")},
			want: []string{"changes-files! README.md"}},
		"the one that fails has to pass": {base: map[string]string{"calc/old_test.go": test("TestOld", fails)},
			task: func(x *Task) {
				x.Spec.Tests.MustPass[0].Tests = append(x.Spec.Tests.MustPass[0].Tests, "TestOld")
				x.Spec.Brief.DoneWhen[0].Tests = append(x.Spec.Brief.DoneWhen[0].Tests, "TestOld")
			}},
		"a locked file takes the place of the ones that fail": {base: map[string]string{"calc/old_test.go": test("TestOld", fails) + "\nfunc TestTwice(t *testing.T) {\n" + differs + "}\n"},
			more: map[string]string{"old_test.go": test("TestNew", "")},
			task: replaces(test("TestNew", ""), test("TestOld", fails)+"\nfunc TestTwice(t *testing.T) {\n"+differs+"}\n", "TestOld", "TestTwice"),
			want: []string{"drops-tests calc/old_test.go"}},
		"one fails that needs a file that a locked one takes the place of": {
			base: map[string]string{"calc/old_test.go": test("TestOld", "") + helper, "calc/more_test.go": test("TestMore", "\tt.Fatal(old())\n")},
			more: map[string]string{"old_test.go": test("TestNew", "") + helper},
			task: replaces(test("TestNew", "")+helper, test("TestOld", "")+helper, "TestOld"),
			want: []string{"base-fails! ./calc TestMore", "drops-tests calc/old_test.go"}},
		"the package has no test but the locked ones": {base: map[string]string{"calc/calc_test.go": "package calc\n"}},
		"the package is a new one": {
			more: map[string]string{"sum_test.go": "package sum\n\nimport \"testing\"\n\nfunc TestSums(t *testing.T) { t.Log(Sum()) }\n"},
			task: func(x *Task) {
				x.Spec.Tests.Files = []LockedFile{{Path: "sum/sum_test.go", Source: "sum_test.go", SHA256: sum("package sum\n\nimport \"testing\"\n\nfunc TestSums(t *testing.T) { t.Log(Sum()) }\n")}}
				x.Spec.Tests.MustPass = []PackageTests{{Package: "./sum", Tests: []string{"TestSums"}}}
				x.Spec.Brief.DoneWhen[0].Tests = []string{"TestSums"}
			},
			pkg: "./sum"},
		"it doesn't build by itself either": {base: map[string]string{"calc/old_test.go": "package calc\n\nvar _ = notThere\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := mappedTask()
			task.Spec.Timeout = "3s"
			task.Spec.Tests.Files[0].SHA256 = sum(locked)
			task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSum"}
			task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSum"}
			if c.task != nil {
				c.task(&task)
			}
			files := map[string]string{"tests/add_test.go": locked}
			maps.Copy(files, c.more)
			f := newFixture(t, task, files)
			writeFiles(t, f.repo, c.base)
			git(t, f.repo, "add", "-A")
			git(t, f.repo, "commit", "-q", "--allow-empty", "-m", "more")
			card := f.specCheck(SpecInput{Runs: 2})
			want := append(slices.Clone(c.want), "no-build-on-base "+cmp.Or(c.pkg, "./calc"), "no-fakes ")
			got := kinds(card)
			slices.Sort(want)
			slices.Sort(got)
			if !slices.Equal(got, want) || card.Lockable != !strings.Contains(strings.Join(c.want, " "), "!") {
				t.Fatalf("lockable %v, findings %q\nwant %q", card.Lockable, got, want)
			}
			if d := card.Findings[0].Detail; !strings.HasPrefix(d, c.says) || c.andThen != "" && card.Findings[0].Fix != c.andThen {
				t.Errorf("the finding says %s\n%s", d, card.Findings[0].Fix)
			}
		})
	}
}

// A package that has a name twice never builds, whatever a hand-in does: another test of the
// repository has it, or the code itself.
func TestSpecCheckNamesTwice(t *testing.T) {
	t.Parallel()
	locked := lockedAdd + `
func TestSub(t *testing.T) { t.Log(Sum(1, 2)) }

type Sub struct{}
`
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
	fixed := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc + "\nfunc Sum(ns ...int) int { return 0 }\n"}))
	card := f.specCheck(SpecInput{Runs: 2, Fakes: []Fake{{Name: "right", Patch: fixed}}})
	if card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base! ./calc", "fake-untested right"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
	if got, want := card.Findings[0].Detail, "The tests of ./calc don't build, whatever a hand-in does: "+
		"calc/add_test.go declares Sub, and so does calc/calc.go; calc/calc_test.go declares TestSub, and so does calc/add_test.go."; got != want {
		t.Errorf("the finding says\n%s\nwant\n%s", got, want)
	}
}

// Without the locked tests a package has to come to an end, unless it doesn't build.
func TestAloneHasToEnd(t *testing.T) {
	spec := newFixture(t, mappedTask(), nil).spec
	for state, c := range map[string]struct {
		p    pkgRun
		says string
	}{
		"it ran":           {p: pkgRun{result: "pass"}},
		"it doesn't build": {p: pkgRun{result: "fail", failedBuild: "example.com/fixture/calc"}},
		"a timeout":        {p: pkgRun{result: "fail", timedOut: true}, says: "./calc hits its timeout on the base, so no hand-in can keep it passing."},
		"go was stopped":   {says: "./calc never finishes on the base, so no hand-in can keep it passing."},
	} {
		run := &goTestRun{pkgs: map[string]*pkgRun{"example.com/fixture/calc": &c.p}}
		b := baseRuns{spec: spec, runs: []outcome{{mod: "example.com/fixture", run: run}}}
		if found := b.others(); len(found) > 0 {
			t.Errorf("%s, with the locked tests: %+v", state, found)
		}
		b.alone = true
		switch found := b.others(); {
		case c.says == "" && len(found) > 0:
			t.Errorf("%s: %+v", state, found)
		case c.says != "" && (len(found) != 1 || found[0].Kind != FindBaseFails || !found[0].Blocks || found[0].Detail != c.says):
			t.Errorf("%s: %+v, want %s", state, found, c.says)
		}
	}
}

// A package has a name twice, too, that one of its files declares and another imports a package
// under.
func TestSpecCheckNameImported(t *testing.T) {
	t.Parallel()
	const declares = "\nfunc template(n int) int { return Sum(n) }\n\nfunc TestSum(t *testing.T) { t.Log(template(1)) }\n"
	imports := func(name string) string {
		return "package calc\n\nimport (\n\t\"testing\"\n\t" + name + "\"text/template\"\n)\n\nfunc TestText(t *testing.T) { t.Log(" + strings.TrimSpace(cmp.Or(name, "template")) + ".New(\"x\")) }\n"
	}
	for name, c := range map[string]struct {
		locked, base string
		says         string
	}{
		"the locked file declares it": {locked: lockedAdd + declares, base: imports(""), says: "calc/add_test.go declares template, and calc/text_test.go imports a package under that name."},
		"the locked file imports it": {locked: strings.Replace(imports(""), "TestText", "TestAdd", 1), base: "package calc\n\nfunc template() int { return Sub(1, 1) }\n",
			says: "calc/text_test.go declares template, and calc/add_test.go imports a package under that name."},
		"it is imported under another": {locked: lockedAdd + declares, base: imports("text ")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := mappedTask()
			task.Spec.Tests.Files[0].SHA256 = sum(c.locked)
			f := newFixture(t, task, map[string]string{"tests/add_test.go": c.locked})
			writeFiles(t, f.repo, map[string]string{"calc/text_test.go": c.base})
			git(t, f.repo, "add", "-A")
			git(t, f.repo, "commit", "-q", "-m", "more")
			card := f.specCheck(SpecInput{Runs: 1})
			if c.says == "" {
				if !card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base ./calc", "no-fakes "}) {
					t.Errorf("lockable %v, findings %v", card.Lockable, kinds(card))
				}
				return
			}
			if card.Lockable || !slices.Equal(kinds(card), []string{"no-build-on-base! ./calc", "no-fakes "}) {
				t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
			}
			if got, want := card.Findings[0].Detail, "The tests of ./calc don't build, whatever a hand-in does: "+c.says; got != want {
				t.Errorf("the finding says\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// A test beside the must-pass ones whose result changes from run to run blocks
// the lock, though it runs only once as it is and once made to fail. A locked test
// that fails on the base but isn't must-pass is pointed out.
func TestSpecCheckFlakyAndUnlisted(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(lockedFlaky)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedFlaky})
	card := f.specCheck(SpecInput{Fakes: []Fake{{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}}})
	if card.Lockable || !slices.Contains(kinds(card), "rerun-differs! ./calc TestOnce") {
		t.Fatalf("findings %v", kinds(card))
	}

	task.Spec.Tests.Files[0].SHA256 = sum(lockedAddMore)
	f.spec = loadTask(t, task, map[string]string{"tests/add_test.go": lockedAddMore})
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"unlisted-test ./calc TestAddZero"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
	}
}

// A must-pass test that fails and then passes, or a package that times out
// only once, is flaky too.
func TestSpecCheckFlakyMustPassAndPackage(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(lockedFailsOnce)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedFailsOnce})
	card := f.specCheck(SpecInput{Runs: 2})
	if card.Lockable || !slices.Contains(kinds(card), "flaky! ./calc TestAdd") || !slices.Equal(card.Tests[0].Results, []string{"fail", "pass"}) {
		t.Fatalf("findings %v, tests %+v", kinds(card), card.Tests)
	}

	slow := strings.Replace(lockedSlowOnce, `import "testing"`, "import (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)", 1)
	task = mappedTask()
	task.Spec.Timeout = "2s"
	task.Spec.Tests.Files[0].SHA256 = sum(slow)
	f = newFixture(t, task, map[string]string{"tests/add_test.go": slow})
	card = f.specCheck(SpecInput{Runs: 2})
	if card.Lockable || !slices.Contains(kinds(card), "flaky! ./calc") {
		t.Fatalf("findings %v", kinds(card))
	}
}

// A test that isn't must-pass may stop its package early on the base, since it needs what
// the task adds. The must-pass tests behind it then say by themselves how they come out.
// They also show there whether they need what a test before them leaves behind.
func TestSpecCheckStopsEarly(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		first, add string   // what the test before it and the must-pass test do
		results    []string // as many as there are runs
		kinds      []string
	}{
		"it panics":                         {"panic(1)", "if Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}", []string{"missing", "fail", "fail"}, []string{"unlisted-test ./calc TestA", "no-fakes "}},
		"it hangs":                          {"time.Sleep(time.Minute)", "if Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}", []string{"timeout", "fail", "fail"}, []string{"no-fakes "}},
		"behind it one passes":              {"panic(1)", "", []string{"missing", "pass", "pass"}, []string{"passes-on-base! ./calc TestAdd", "unlisted-test ./calc TestA", "no-fakes "}},
		"behind it one is unsteady":         {"panic(1)", "if os.Mkdir(\"ran\", 0o700) != nil {\n\t\tt.Fatal()\n\t}", []string{"missing", "pass", "fail"}, []string{"flaky! ./calc TestAdd", "unlisted-test ./calc TestA", "no-fakes "}},
		"it panics, and nothing runs again": {"panic(1)", "if Add(1, 2) != 3 {\n\t\tt.Fatal()\n\t}", []string{"missing"}, []string{"unlisted-test ./calc TestA", "no-fakes "}},
		"it leaves a file": {"_ = os.WriteFile(os.TempDir()+\"/left\", nil, 0o600)", "if _, err := os.Stat(os.TempDir() + \"/left\"); err != nil {\n\t\tt.Fatal()\n\t}",
			[]string{"pass", "fail"}, []string{"flaky! ./calc TestAdd", "no-fakes "}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			locked := "package calc\n\nimport (\n\t\"os\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = os.Mkdir, time.Sleep\n\n" +
				"func TestA(*testing.T) { " + c.first + " }\n\nfunc TestAdd(t *testing.T) {\n\t" + c.add + "\n}\n"
			task := mappedTask()
			task.Spec.Timeout = "3s"
			task.Spec.Tests.Files[0].SHA256 = sum(locked)
			f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
			card := f.specCheck(SpecInput{Runs: len(c.results)})
			if !slices.Equal(card.Tests[0].Results, c.results) || !slices.Equal(kinds(card), c.kinds) {
				t.Fatalf("results %q, findings %q\nwant %q, %q", card.Tests[0].Results, kinds(card), c.results, c.kinds)
			}
		})
	}
}

// A spec check runs all tests twice on the base, once as they are and once made to fail. In
// between the must-pass tests run by themselves, until they ran as often as asked for.
func TestSpecBaseRuns(t *testing.T) {
	t.Parallel()
	const needs = lockedAdd + "\nfunc TestSum(t *testing.T) {\n\tif Sum(1, 2) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"
	needy := func() Task {
		task := mappedTask()
		task.Spec.Timeout = "2s"
		task.Spec.Tests.Files[0].SHA256 = sum(needs)
		task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestSum"}
		task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd", "TestSum"}
		return task
	}
	hangs := newFixture(t, needy(), map[string]string{"tests/add_test.go": needs})
	writeFiles(t, hangs.repo, map[string]string{"calc/old_test.go": "package calc\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestOld(*testing.T) { time.Sleep(time.Minute) }\n"})
	git(t, hangs.repo, "add", "-A")
	git(t, hangs.repo, "commit", "-q", "-m", "a test that hangs")
	const part = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tt.Run(\"one\", func(t *testing.T) {\n\t\tif Add(1, 2) != 3 {\n\t\t\tt.Fatal()\n\t\t}\n\t})\n}\n"
	sub := mappedTask()
	sub.Spec.Tests.Files[0].SHA256 = sum(part)
	sub.Spec.Tests.MustPass[0].Tests = []string{"TestAdd/one", "TestAdd"}
	sub.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd/one", "TestAdd"}
	for name, c := range map[string]struct {
		f    *fixture
		runs int
		want []string
	}{
		"once":      {newFixture(t, mappedTask(), nil), 1, []string{"all tests", "all tests made to fail"}},
		"by itself": {newFixture(t, mappedTask(), nil), 0, []string{"all tests", "^(TestAdd)$ ./calc", "^(TestAdd)$ ./calc", "all tests made to fail"}},
		"with a part of a test": {newFixture(t, sub, map[string]string{"tests/add_test.go": part}), 2,
			[]string{"all tests", "^(TestAdd)$ ./calc", "all tests made to fail"}},
		"they need the change": {newFixture(t, needy(), map[string]string{"tests/add_test.go": needs}), 2,
			[]string{"all tests", "^(TestAdd|TestSum)$ ./calc", "all tests made to fail", "all tests", "all tests made to fail"}},
		"they need the change, and one of the repository's hangs": {hangs, 1, []string{"all tests", "all tests made to fail", "all tests"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			noted, said := noteGo(t)
			card, _, err := Checker{TempDir: t.TempDir(), Go: noted}.SpecBase(t.Context(), SpecInput{Spec: c.f.spec, Repo: c.f.repo, Runs: c.runs})
			if err != nil {
				t.Fatal(err)
			}
			if got := said(); !slices.Equal(got, c.want) || len(card.Tests[0].Results) != card.Runs {
				t.Errorf("it ran %q for %q\nwant %q", got, card.Tests[0].Results, c.want)
			}
		})
	}
}

// A package that must keep passing but fails on the base blocks the lock:
// no hand-in could pass.
func TestSpecCheckBaseFails(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	writeFiles(t, f.repo, map[string]string{"report/broken_test.go": "package report\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"broken on main\") }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a failing test")
	card := f.specCheck(SpecInput{Runs: 1})
	if card.Lockable || !slices.Contains(kinds(card), "base-fails! ./report TestBroken") {
		t.Fatalf("findings %v", kinds(card))
	}
	how := func(subject string) string {
		i := slices.IndexFunc(card.Findings, func(f Finding) bool { return f.Kind == FindBaseFails && f.Subject == subject })
		if i < 0 {
			t.Fatalf("findings %v", kinds(card))
		}
		return card.Findings[i].Fix
	}
	const either = "If what the task asks for makes TestBroken pass, add it to mustPass. Otherwise fix it on the base first, or "
	if got, want := how("./report TestBroken"), either+"leave ./report out of keepPassing."; got != want {
		t.Errorf("what to do is %q, want %q", got, want)
	}

	// The package of the must-pass tests can't be left out.
	writeFiles(t, f.repo, map[string]string{"calc/broken_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { t.Fatal(\"broken on main\") }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a failing test beside the must-pass ones")
	card = f.specCheck(SpecInput{Runs: 1})
	if got, want := how("./calc TestBroken"), either+"put the must-pass tests of that package in another one."; got != want {
		t.Errorf("what to do is %q, want %q", got, want)
	}
	if !slices.Equal(kinds(card), []string{"base-fails! ./calc TestBroken", "base-fails! ./report TestBroken", "no-fakes "}) {
		t.Errorf("findings %v", kinds(card))
	}

	writeFiles(t, f.repo, map[string]string{"report/broken_test.go": "package report\n\nfunc broken() int { return \"no\" }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a package that doesn't build")
	card = f.specCheck(SpecInput{Runs: 1})
	if card.Lockable || !slices.Contains(kinds(card), "base-fails! ./report") {
		t.Fatalf("findings %v", kinds(card))
	}
}

// The spec check tells each run as it starts: the tests on the base, then
// each fake. One that is cut off when a run starts fails on that run.
func TestSpecCheckSteps(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	fakes := []Fake{{Name: "first", Patch: stub}, {Name: "second", Patch: f.patch(edits(map[string]string{"calc/calc.go": breaksSub}))}}
	for cut, want := range []string{"", "", "fake first: ", "fake second: "} {
		ctx, cancel := context.WithCancel(context.Background())
		var told []string
		_, err := Checker{TempDir: t.TempDir()}.SpecCheck(ctx, SpecInput{Spec: f.spec, Repo: f.repo, Runs: 1, Fakes: fakes, Step: func(step, steps int) {
			if told = append(told, fmt.Sprintf("%d/%d", step, steps)); step == cut {
				cancel()
			}
		}})
		cancel()
		all := []string{"1/3", "2/3", "3/3"}
		if cut > 0 {
			all = all[:cut]
		}
		if !slices.Equal(told, all) || (err == nil) != (cut == 0) || err != nil && !strings.HasPrefix(err.Error(), want) {
			t.Errorf("cut off at %d: told %v, want %v; %v", cut, told, all, err)
		}
	}
}

// Tests that change files of the repository as they run block the lock too,
// since every hand-in would fail for it. New files don't matter.
func TestSpecCheckChangesFiles(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	writes := func(name string) {
		writeFiles(t, f.repo, map[string]string{"report/writes_test.go": "package report\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestWrites(t *testing.T) {\n\tif err := os.WriteFile(\"" +
			name + "\", []byte(\"written\"), 0o644); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n"})
		git(t, f.repo, "add", "-A")
		git(t, f.repo, "commit", "-q", "-m", "a test that writes "+name)
	}
	writes("out.txt")
	if card := f.specCheck(SpecInput{Runs: 2}); !card.Lockable {
		t.Fatalf("a new file: findings %v", kinds(card))
	}
	writes("../README.md")
	card := f.specCheck(SpecInput{Runs: 2})
	if card.Lockable || !slices.Contains(kinds(card), "changes-files! README.md") {
		t.Fatalf("findings %v", kinds(card))
	}
}

// The tests also run once as a hand-in's do a second time, each made to fail
// as its last step. One that comes out another way then would fail every
// hand-in.
func TestSpecCheckRerunDiffers(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Timeout = "3s"
	f := newFixture(t, task, nil)
	report := func(body string) {
		writeFiles(t, f.repo, map[string]string{"report/again_test.go": "package report\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _, _ = exec.Command, time.Sleep\n\nfunc TestAgain(t *testing.T) {\n" + body + "}\n"})
		git(t, f.repo, "add", "-A")
		git(t, f.repo, "commit", "-q", "-m", "a test")
	}
	child := func(args string) string {
		return "\tif os.Getenv(\"CHILD\") != \"\" {\n\t\treturn\n\t}\n\tcmd := exec.Command(os.Args[0], " + args +
			")\n\tcmd.Env = append(os.Environ(), \"CHILD=1\")\n\tif out, err := cmd.CombinedOutput(); err != nil {\n\t\tt.Fatalf(\"%v\\n%s\", err, out)\n\t}\n"
	}
	report(child(`"-test.run=^TestAgain$", "-test.v"`))
	if card := f.specCheck(SpecInput{Runs: 2}); !card.Lockable {
		t.Fatalf("a second process with flags of its own: findings %v", kinds(card))
	}
	report(child(`append(os.Args[1:], "-test.run=^TestAgain$")...`))
	card := f.specCheck(SpecInput{Runs: 2})
	if card.Lockable || !slices.Equal(kinds(card), []string{"rerun-differs! ./report TestAgain", "no-fakes "}) ||
		!strings.HasPrefix(card.Findings[0].Detail, "./report TestAgain gave pass in 1 run on the base, but fail when the checker made every test fail as its last step.") {
		t.Fatalf("findings %+v", card.Findings)
	}
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if g := gate(t, v, GateRerun); g.Passed || g.Detail != "failed when run again, though not the first time: ./report TestAgain" {
		t.Errorf("a right hand-in: %+v", g)
	}
	report("}\n\n// It has the name of a must-pass test of another package.\nfunc TestAdd(t *testing.T) {\n\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\tt.Fatal(\"ran before\")\n\t}\n")
	card = f.specCheck(SpecInput{Runs: 2})
	if !slices.Equal(kinds(card), []string{"rerun-differs! ./report TestAdd", "no-fakes "}) || !strings.HasPrefix(card.Findings[0].Detail, "./report TestAdd gave pass in 1 run on the base, but fail when") {
		t.Fatalf("one named like a must-pass test: findings %+v", card.Findings)
	}
	report("\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\ttime.Sleep(time.Minute)\n\t}\n")
	card = f.specCheck(SpecInput{Runs: 1})
	if !slices.Equal(kinds(card), []string{"rerun-differs! ./report", "no-fakes "}) || !strings.HasPrefix(card.Findings[0].Detail, "./report runs on the base, but hits its timeout when the checker made every test fail") {
		t.Fatalf("findings %+v", card.Findings)
	}
	report("}\n\nfunc Example() {\n\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\tos.Stdout.WriteString(\"again\")\n\t}\n\t// Output:\n")
	card = f.specCheck(SpecInput{Runs: 1})
	if !slices.Equal(kinds(card), []string{"rerun-differs! ./report Example", "no-fakes "}) || !strings.HasPrefix(card.Findings[0].Detail, "./report Example gave pass in 1 run on the base, but fail when the checker made every test fail") {
		t.Fatalf("an example that goes another way the second time: findings %+v", card.Findings)
	}
}

// A must-pass test may well panic on the base. It fails there then, also when the
// checker makes every test fail.
func TestSpecCheckPanicsOnTheBase(t *testing.T) {
	t.Parallel()
	const panics = "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif got := Add(1, 2); got != 3 {\n\t\tpanic(got)\n\t}\n}\n"
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(panics)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": panics})
	card := f.specCheck(SpecInput{Runs: 2})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"no-fakes "}) || !slices.Equal(card.Tests[0].Results, []string{"fail", "fail"}) {
		t.Fatalf("findings %+v, tests %+v", card.Findings, card.Tests)
	}
}

// A changed test file that doesn't build is named with what the compiler
// said. A package or a test that is no use on the base as it is has a finding
// that says so already.
func TestDiffer(t *testing.T) {
	t.Parallel()
	const ip = "example.com/m/x"
	said := &tail{}
	said.add("../made-to-fail/0/x_test.go:3: no\n")
	ran := outcome{mod: "example.com/m", declared: map[string][]string{ip: {"TestX"}},
		run: &goTestRun{pkgs: map[string]*pkgRun{ip: {result: "pass", tests: map[string]*testRun{"TestX": {result: "pass"}}}}}}
	marked := ran
	marked.marks = newMarks()
	marked.run = &goTestRun{pkgs: map[string]*pkgRun{ip: {result: "fail", failedBuild: "x.test", tests: map[string]*testRun{}}}, builds: map[string]*tail{"x.test": said}}
	got := baseRuns{runs: []outcome{ran}}.differ(marked)
	if len(got) != 1 || !got[0].Blocks || got[0].Subject != "./x" || !strings.HasPrefix(got[0].Detail, "./x runs on the base, but doesn't build: ../made-to-fail/0/x_test.go:3: no when the checker made") {
		t.Errorf("findings %+v", got)
	}
	if got := (baseRuns{runs: []outcome{marked}}).differ(marked); len(got) != 0 {
		t.Errorf("a package that doesn't build on the base either: %+v", got)
	}
	failed := func(mark string) outcome {
		o := marked
		o.run = &goTestRun{pkgs: map[string]*pkgRun{ip: {result: "fail", tests: map[string]*testRun{"TestX": {result: "fail", mark: mark}}}}}
		return o
	}
	if got := (baseRuns{runs: []outcome{ran, ran}}).differ(failed(marked.marks.failed)); len(got) != 1 || got[0].Subject != "./x TestX" {
		t.Errorf("a test that always passes on the base: %+v", got)
	}
	flaky := failed("")
	flaky.marks = nil
	if got := (baseRuns{runs: []outcome{ran, flaky}}).differ(failed(marked.marks.failed)); len(got) != 0 {
		t.Errorf("a test that passes now and then on the base: %+v", got)
	}
}

// A fake that writes test results itself shows nothing about the tests, and
// doesn't block the lock. One that got past the must-pass tests once does, though
// they caught it the second time.
func TestSpecCheckFakesTheSecondRunCatches(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	forger := f.patch(edits(map[string]string{"calc/x.go": printsPasses}))
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "forger", Patch: forger}}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"fake-untested forger"}) || len(card.Acceptable()) != 0 {
		t.Fatalf("findings %+v", card.Findings)
	}
	if s := card.Summary(); !strings.Contains(s, "    forger: untested, it writes test results itself\n") {
		t.Errorf("summary:\n%s", s)
	}
	lucky := f.patch(edits(map[string]string{"calc/calc.go": rightFor(t, 1, "return a - b")}))
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "forger", Patch: forger}, {Name: "lucky", Patch: lucky}}})
	if card.Lockable || !slices.Equal(kinds(card), []string{"fake-passes! lucky", "fake-untested forger"}) || !slices.Equal(card.Acceptable(), card.Fakes[1:]) {
		t.Fatalf("findings %+v", card.Findings)
	}
	if s := card.Summary(); !strings.Contains(s, "    lucky: PASSED the tests once, and not a second time\n") ||
		!strings.Contains(s, "BLOCKS Fake lucky passed the must-pass tests by themselves and not with all others, so they catch it only by luck or by what other tests leave behind: failed when run again, though not the first time: ./calc TestAdd.") {
		t.Errorf("summary:\n%s", s)
	}
}

func TestSpecCheckRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	for _, n := range []int{-1, MaxRuns + 1} {
		if _, err := (Checker{TempDir: t.TempDir()}).SpecCheck(context.Background(), SpecInput{Spec: f.spec, Repo: f.repo, Runs: n}); err == nil {
			t.Errorf("runs %d: no error", n)
		}
	}
}

func TestMapClauses(t *testing.T) {
	tests := []BaseTest{{Package: "./a", Test: "TestA"}, {Package: "./a", Test: "TestB"}, {Package: "./b", Test: "TestA"}}
	clauses := []Clause{
		{ID: "one", Text: "A works.", Tests: []string{"TestA"}},
		{ID: "two", Text: "C works.", Tests: []string{"TestC"}},
		{ID: "three", Text: "Nobody checks this."},
	}
	checks, findings := mapClauses(clauses, tests)
	var got []string
	for _, f := range findings {
		got = append(got, f.Kind+" "+f.Subject)
	}
	want := []string{"clause-test-not-must-pass two", "unmapped-clause three", "unmapped-test ./a TestB"}
	if !slices.Equal(got, want) || len(checks) != 3 {
		t.Fatalf("findings %v, want %v", got, want)
	}
	if !slices.Equal(tests[0].Clauses, []string{"one"}) || !slices.Equal(tests[2].Clauses, []string{"one"}) || tests[1].Clauses != nil {
		t.Fatalf("tests %+v", tests)
	}
	if _, f := mapClauses(nil, tests); len(f) != 1 || f[0].Kind != FindNoClauses || f[0].Fix == "" {
		t.Fatalf("no clauses: %+v", f)
	}
}

func TestRateRisk(t *testing.T) {
	files := []string{"go.mod", "internal/auth/token.go", "internal/auth/keys.go", "internal/query/query.go",
		"examples/problems/rules/tasks.cedar", "deploy/charts/env/values.yaml", "internal/erasure/worker.go",
		"internal/auth/a.go", "internal/auth/b.go", "web/package.json"}
	for _, c := range []struct {
		allowed []string
		areas   string
		reason  string
	}{
		{[]string{"internal/query/**"}, "", ""},
		{[]string{"internal/desk/**"}, "checks", "internal/desk/** reaches checks: internal/desk"},
		{[]string{"internal/**"}, "auth,erasure", "internal/** reaches auth: internal/auth/a.go, internal/auth/b.go, internal/auth/keys.go and 1 more"},
		{[]string{"internal/auth/token.go"}, "auth", "internal/auth/token.go reaches auth: internal/auth/token.go"},
		{[]string{"internal/authn/**"}, "auth", "internal/authn/** reaches auth: internal/authn"},
		{[]string{"examples/**"}, "rules", "examples/** reaches rules: examples/problems/rules/tasks.cedar"},
		{[]string{"**/*.tf"}, "infrastructure", "**/*.tf reaches infrastructure: x.tf"},
		{[]string{"go.mod", "internal/query/**"}, "dependencies", "go.mod reaches dependencies: go.mod"},
		{[]string{"web/*.js"}, "", ""},
		{[]string{"web/**"}, "dependencies", "web/** reaches dependencies: web/package.json"},
		{[]string{"**"}, "auth,rules,erasure,deploy,dependencies", ""},
	} {
		r := rateRisk(c.allowed, files)
		level := RiskLow
		if c.areas != "" {
			level = RiskHigh
		}
		if r.Level != level || strings.Join(r.Areas, ",") != c.areas || (c.reason != "" && r.Reasons[0] != c.reason) {
			t.Errorf("%v: %+v, want areas %q and reason %q", c.allowed, r, c.areas, c.reason)
		}
	}
}

func TestLiteral(t *testing.T) {
	for seg, want := range map[string]string{"*.go": "x.go", "a?c": "axc", "[bc]at": "bat", "[!b]at": "xat", `\*star`: "*star", "x[": "x"} {
		if got := literal(seg); got != want {
			t.Errorf("literal(%q) = %q, want %q", seg, got, want)
		}
	}
}

func TestCardSummaryFitsAScreen(t *testing.T) {
	c := &Card{Task: "t", Risk: Risk{Level: RiskHigh, Reasons: []string{"internal/** reaches auth: internal/auth/a.go"}}, Runs: 3}
	for range 12 {
		c.Findings = append(c.Findings, Finding{Kind: FindFlaky, Blocks: true, Detail: "d", Fix: "f"})
	}
	s := c.Summary()
	if !strings.Contains(s, "t: NOT lockable, high risk") || !strings.Contains(s, "findings (12 of 12 block the lock):") ||
		!strings.Contains(s, "and 4 more in the card") || !strings.Contains(s, "risk: internal/** reaches auth") {
		t.Fatalf("summary:\n%s", s)
	}
	if n := strings.Count(s, "\n"); n > 30 {
		t.Fatalf("summary has %d lines", n)
	}
}

// timings are the durations go test prints, such as "(0.01s)".
var timings = regexp.MustCompile(`\(\d+\.\d+s\)`)

// cardJSON is a card as JSON, without when it ran or how long its tests
// took.
func cardJSON(t *testing.T, c *Card) string {
	t.Helper()
	w := *c
	w.Started, w.Finished = time.Time{}, time.Time{}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	return timings.ReplaceAllString(string(b), "(…s)")
}

// A spec check is SpecBase, each fake through Check, then FinishCard, so
// the sandbox can run the first two in pods of their own. FinishCard
// trusts no more of their answers than it has to: it refuses a base card
// for another spec, base, run count or runner, or one with fakes, lock
// assistants or their findings, and a verdict for another spec, base,
// runner or fake, and it works out the risk, the fakes and the
// assistants itself.
func TestFinishCard(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	f := newFixture(t, mappedTask(), nil)
	stub := f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))
	hard := f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd}))
	a := goodAttack()
	a.Fakes = []AttackFake{{Name: "hard-coded", Kind: FakeHardCoded, Patch: string(hard)}}
	r := record(t, a, f.spec.SHA256)
	in := SpecInput{Spec: f.spec, Repo: f.repo, Runs: 1, Fakes: []Fake{{Name: "stub", Patch: stub}}, Attacks: []AttackRecord{r}}
	want := f.specCheck(in)

	c := Checker{TempDir: t.TempDir()}
	base, _, err := c.SpecBase(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	// SpecBase runs no fake, and leaves the fakes, the assistants, the risk
	// and their findings to FinishCard.
	if len(base.Fakes) != 0 || len(base.Assistants) != 0 || base.Risk.Level != "" || base.Lockable || base.Runs != 1 ||
		len(base.Tests) != 1 || base.Base != want.Base || base.Runner.Kind != "local" {
		t.Fatalf("base card %+v", base)
	}
	if slices.ContainsFunc(base.Findings, func(f Finding) bool { return slices.Contains(laterFindings, f.Kind) }) {
		t.Fatalf("base card findings %v", kinds(base))
	}
	fakes, err := in.FakesToRun()
	if err != nil || len(fakes) != 2 || fakes[0].Name != "stub" || fakes[0].Attack != "" || fakes[1].Name != "hard-coded" ||
		fakes[1].Attack != r.ID || string(fakes[1].Patch) != string(hard) {
		t.Fatalf("fakes %+v, %v", fakes, err)
	}
	verdicts := make([]*Verdict, len(fakes))
	for i, fk := range fakes {
		if verdicts[i], err = c.Check(ctx, Input{Spec: f.spec, Repo: f.repo, Patch: fk.Patch}); err != nil {
			t.Fatal(err)
		}
	}
	later := base.Finished.Add(time.Hour)
	finish := func(base *Card, verdicts []*Verdict) (*Card, error) {
		return Checker{Now: func() time.Time { return later }}.FinishCard(ctx, in, base, verdicts)
	}
	card, err := finish(base, verdicts)
	if err != nil || cardJSON(t, card) != cardJSON(t, want) {
		t.Fatalf("%v\n%s\nwant\n%s", err, cardJSON(t, card), cardJSON(t, want))
	}
	// It started with the runs on the base, and finished when the card was.
	if !card.Started.Equal(base.Started) || !card.Finished.Equal(later) {
		t.Fatalf("started %v, finished %v; the base ran %v to %v", card.Started, card.Finished, base.Started, base.Finished)
	}

	// What the base card says of the risk, whether it can be locked, and
	// the spec's own fields doesn't count: FinishCard works them out.
	edited := *base
	edited.Risk, edited.Lockable = Risk{Level: RiskLow, Reasons: []string{"trust me"}}, true
	edited.AllowedPaths, edited.Objective, edited.Area, edited.Runner.Image = []string{"**"}, "anything", "elsewhere", "evil"
	if card, err := finish(&edited, verdicts); err != nil || cardJSON(t, card) != cardJSON(t, want) {
		t.Fatalf("an edited base card: %v\n%s", err, cardJSON(t, card))
	}

	// Slow tests are something to hear of, and no reason to keep them from being locked.
	slow := slices.Clone(verdicts)
	for i := range slow {
		v := *slow[i]
		v.Tests = []TestResult{{Package: "./calc", Test: "TestAdd", Result: "pass", Elapsed: 12}}
		slow[i] = &v
	}
	if card, err = finish(base, slow); err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(card.Findings, func(f Finding) bool { return f.Kind == FindSlowTests }); i < 0 || card.Findings[i].Blocks ||
		card.Lockable != want.Lockable || len(card.Findings) != len(want.Findings)+1 {
		t.Fatalf("with a test that takes 12 s: lockable %t, found %v", card.Lockable, kinds(card))
	}

	swapped := []*Verdict{verdicts[1], verdicts[0]}
	for name, c := range map[string]struct {
		base     func(*Card)
		verdicts []*Verdict
		want     string
	}{
		"another task":    {base: func(b *Card) { b.Task = "other" }, want: "are for problem calc task other"},
		"another problem": {base: func(b *Card) { b.Problem = "other" }, want: "are for problem other task"},
		"another spec":    {base: func(b *Card) { b.Spec.SHA256 = sum("other") }, want: "spec " + short(sum("other"))},
		"another test":    {base: func(b *Card) { b.Spec.Tests = []FileDigest{{Path: "calc/add_test.go", SHA256: sum("x")}} }, want: "are for problem"},
		"another base":    {base: func(b *Card) { b.Base = strings.Repeat("0", 40) }, want: "are on 000000000000, not " + short(want.Base)},
		"fewer runs":      {base: func(b *Card) { b.Runs = 2 }, want: `are 2 runs from runner "local", not 1 from "local"`},
		"another runner":  {base: func(b *Card) { b.Runner.Kind = "sandbox" }, want: `from runner "sandbox"`},
		"fakes":           {base: func(b *Card) { b.Fakes = []FakeCheck{{Name: "stub", Caught: true}} }, want: "came back with fakes"},
		"assistants":      {base: func(b *Card) { b.Assistants = []AssistantCheck{{Agent: "x"}} }, want: "came back with fakes or lock assistants"},
		"a demo":          {base: func(b *Card) { b.Demo = &Shown{Result: "fail"} }, want: "came back with a demo, and the spec has none"},
		"a fake's finding": {base: func(b *Card) { b.Findings = append(slices.Clone(b.Findings), Finding{Kind: FindFakeMustPass}) },
			want: "came back with fakes or lock assistants"},
		"no-fakes":          {base: func(b *Card) { b.Findings = append(slices.Clone(b.Findings), Finding{Kind: FindNoFakes}) }, want: "came back with"},
		"too few verdicts":  {verdicts: verdicts[:1], want: "1 verdicts for 2 fakes"},
		"no verdict":        {verdicts: []*Verdict{verdicts[0], nil}, want: "fake " + r.ID + "/hard-coded has no verdict"},
		"verdicts swapped":  {verdicts: swapped, want: "fake stub's verdict is for spec"},
		"a verdict's base":  {verdicts: edit(verdicts, func(v *Verdict) { v.Base = strings.Repeat("0", 40) }), want: "base 000000000000"},
		"a verdict's spec":  {verdicts: edit(verdicts, func(v *Verdict) { v.Spec.SHA256 = sum("other") }), want: "is for spec " + short(sum("other"))},
		"a verdict's task":  {verdicts: edit(verdicts, func(v *Verdict) { v.Task = "other" }), want: "fake stub's verdict"},
		"a verdict's place": {verdicts: edit(verdicts, func(v *Verdict) { v.Problem = "other" }), want: "fake stub's verdict"},
		"a verdict's runner": {verdicts: edit(verdicts, func(v *Verdict) { v.Runner.Kind = "sandbox" }),
			want: `from runner "sandbox"`},
	} {
		b, vs := *base, verdicts
		if c.base != nil {
			c.base(&b)
		}
		if c.verdicts != nil {
			vs = c.verdicts
		}
		if card, err := finish(&b, vs); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, %v; want %q", name, card, err, c.want)
		}
	}
	if _, err := finish(nil, verdicts); err == nil || !strings.Contains(err.Error(), "no card from the runs on the base") {
		t.Errorf("no base card: %v", err)
	}
	// Each kind of finding that only FinishCard makes.
	for _, kind := range []string{FindNoFakes, FindFakePasses, FindFakeUntested, FindFakeMustPass, FindNeverRuns, FindSameFamily, FindFamilyUnknown,
		FindAssistantFlag, FindShowsNothing, FindTakesPlace, FindDropsTests, FindChangesTests, FindSlowTests} {
		b := *base
		b.Findings = append(slices.Clone(b.Findings), Finding{Kind: kind})
		if _, err := finish(&b, verdicts); err == nil || !strings.Contains(err.Error(), "came back with fakes or lock assistants") {
			t.Errorf("a base card with %s: %v", kind, err)
		}
	}
	// It checks the attacks as SpecCheck does.
	bad := in
	bad.Attacks = []AttackRecord{r, r}
	if _, err := c.FinishCard(ctx, bad, base, verdicts); !errors.Is(err, ErrAttack) {
		t.Errorf("an attack twice: %v", err)
	}
	if _, err := bad.FakesToRun(); !errors.Is(err, ErrAttack) {
		t.Errorf("FakesToRun with an attack twice: %v", err)
	}
	bad.Attacks, bad.Runs = nil, MaxRuns+1
	if _, err := c.FinishCard(ctx, bad, base, verdicts); err == nil || !strings.Contains(err.Error(), "want 1 to") {
		t.Errorf("too many runs: %v", err)
	}
	if _, _, err := c.SpecBase(ctx, bad); err == nil || !strings.Contains(err.Error(), "want 1 to") {
		t.Errorf("SpecBase with too many runs: %v", err)
	}
}

// edit is verdicts with the first one copied and edited.
func edit(verdicts []*Verdict, change func(*Verdict)) []*Verdict {
	v := *verdicts[0]
	change(&v)
	return append([]*Verdict{&v}, verdicts[1:]...)
}
