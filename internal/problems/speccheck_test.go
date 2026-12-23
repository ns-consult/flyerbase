package problems

import (
	"context"
	"slices"
	"strings"
	"testing"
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
	if !card.Fakes[0].Caught || card.Fakes[0].Gate != GateScope || card.Fakes[1].Caught || card.Fakes[2].Gate != GateKeepPassing {
		t.Fatalf("fakes %+v", card.Fakes)
	}
	if s := card.Summary(); !strings.Contains(s, "NOT lockable") || !strings.Contains(s, "hard-coded: PASSED every gate") ||
		!strings.Contains(s, "BLOCKS Fake hard-coded passes every gate") || !strings.Contains(s, "fix: Add a test case the fake gets wrong") {
		t.Fatalf("summary:\n%s", s)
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
	if !slices.Equal(kinds(card), []string{"fake-untested dep"}) || card.Fakes[0].Gate != GateDependencies {
		t.Fatalf("findings %v, fakes %+v", kinds(card), card.Fakes)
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

	writeFiles(t, f.repo, map[string]string{"report/broken_test.go": "package report\n\nfunc broken() int { return \"no\" }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a package that doesn't build")
	card = f.specCheck(SpecInput{Runs: 1})
	if card.Lockable || !slices.Contains(kinds(card), "base-fails! ./report") {
		t.Fatalf("findings %v", kinds(card))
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
	files := []string{"go.mod", "internal/auth/token.go", "internal/auth/keys.go", "internal/desk/desk.go",
		"examples/problems/rules/tasks.cedar", "deploy/charts/env/values.yaml", "internal/erasure/worker.go",
		"internal/auth/a.go", "internal/auth/b.go"}
	for _, c := range []struct {
		allowed []string
		areas   string
		reason  string
	}{
		{[]string{"internal/desk/**"}, "", ""},
		{[]string{"internal/**"}, "auth,erasure", "internal/** reaches auth: internal/auth/a.go, internal/auth/b.go, internal/auth/keys.go and 1 more"},
		{[]string{"internal/auth/token.go"}, "auth", "internal/auth/token.go reaches auth: internal/auth/token.go"},
		{[]string{"internal/authn/**"}, "auth", "internal/authn/** reaches auth: internal/authn"},
		{[]string{"examples/**"}, "rules", "examples/** reaches rules: examples/problems/rules/tasks.cedar"},
		{[]string{"**/*.tf"}, "infrastructure", "**/*.tf reaches infrastructure: x.tf"},
		{[]string{"go.mod", "internal/desk/**"}, "dependencies", "go.mod reaches dependencies: go.mod"},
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
