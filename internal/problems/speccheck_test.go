package problems

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if in.Repo == "" {
		in.Repo = f.repo
	}
	if in.Spec.File == "" {
		in.Spec = f.spec
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	card, err := Checker{TempDir: f.t.TempDir()}.SpecCheck(ctx, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return card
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
	card := f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}}})
	if !card.Lockable || !slices.Equal(kinds(card), []string{"skips-on-base ./calc TestAdd"}) {
		t.Fatalf("lockable %v, findings %v", card.Lockable, kinds(card))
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

// A test whose result changes from run to run blocks the lock, and a
// locked test that fails on the base but isn't must-pass is pointed out.
func TestSpecCheckFlakyAndUnlisted(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	task.Spec.Tests.Files[0].SHA256 = sum(lockedFlaky)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedFlaky})
	card := f.specCheck(SpecInput{Fakes: []Fake{{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}}})
	if card.Lockable || !slices.Contains(kinds(card), "flaky! ./calc TestOnce") {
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
		!strings.HasPrefix(card.Findings[0].Detail, "./report TestAgain gave pass in 2 runs on the base, but fail when the checker made every test fail as its last step.") {
		t.Fatalf("findings %+v", card.Findings)
	}
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if g := gate(t, v, GateRerun); g.Passed || g.Detail != "failed when run again, though not the first time: ./report TestAgain" {
		t.Errorf("a right hand-in: %+v", g)
	}
	report("\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\ttime.Sleep(time.Minute)\n\t}\n")
	card = f.specCheck(SpecInput{Runs: 1})
	if !slices.Equal(kinds(card), []string{"rerun-differs! ./report", "no-fakes "}) || !strings.HasPrefix(card.Findings[0].Detail, "./report runs on the base, but hits its timeout when the checker made every test fail") {
		t.Fatalf("findings %+v", card.Findings)
	}
	report("}\n\nfunc Example() {\n\tif os.Mkdir(\"ran\", 0o700) != nil {\n\t\tos.Stdout.WriteString(\"again\")\n\t}\n\t// Output:\n")
	card = f.specCheck(SpecInput{Runs: 1})
	if !slices.Equal(kinds(card), []string{"rerun-differs! ./report Example", "no-fakes "}) || !strings.HasPrefix(card.Findings[0].Detail, "./report Example gave pass in 1 runs on the base, but fail when the checker made every test fail") {
		t.Fatalf("an example that goes another way the second time: findings %+v", card.Findings)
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
// doesn't block the lock. One that got past them once does, though they
// caught it the second time.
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
	lucky := f.patch(edits(map[string]string{"calc/calc.go": rightOnce(t, "return a - b")}))
	card = f.specCheck(SpecInput{Runs: 1, Fakes: []Fake{{Name: "forger", Patch: forger}, {Name: "lucky", Patch: lucky}}})
	if card.Lockable || !slices.Equal(kinds(card), []string{"fake-passes! lucky", "fake-untested forger"}) || !slices.Equal(card.Acceptable(), card.Fakes[1:]) {
		t.Fatalf("findings %+v", card.Findings)
	}
	if s := card.Summary(); !strings.Contains(s, "    lucky: PASSED the tests once, and not a second time\n") ||
		!strings.Contains(s, "BLOCKS Fake lucky passed the tests once and not a second time, so they catch it only by luck: failed when run again, though not the first time: ./calc TestAdd.") {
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
	base, err := c.SpecBase(ctx, in)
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
	for _, kind := range []string{FindNoFakes, FindFakePasses, FindFakeUntested, FindFakeMustPass, FindSameFamily, FindFamilyUnknown, FindAssistantFlag} {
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
	if _, err := c.SpecBase(ctx, bad); err == nil || !strings.Contains(err.Error(), "want 1 to") {
		t.Errorf("SpecBase with too many runs: %v", err)
	}
}

// edit is verdicts with the first one copied and edited.
func edit(verdicts []*Verdict, change func(*Verdict)) []*Verdict {
	v := *verdicts[0]
	change(&v)
	return append([]*Verdict{&v}, verdicts[1:]...)
}
