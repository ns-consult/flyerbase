package problems

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	// oddCalc fixes Add, and breaks Sub where no test looks.
	oddCalc = `package calc

// Add returns the sum of a and b.
func Add(a, b int) int { return a + b }

// Sub returns a minus b.
func Sub(a, b int) int {
	if a < b {
		return 0
	}
	return a - b
}
`
	moreAdds = `package calc

import "testing"

func TestAddMore(t *testing.T) {
	if got := Add(20, 3); got != 23 {
		t.Errorf("Add(20, 3) = %d, want 23", got)
	}
}
`
	subBelowZero = `package calc

import "testing"

func TestSubBelowZero(t *testing.T) {
	if got := Sub(1, 3); got != -2 {
		t.Errorf("Sub(1, 3) = %d, want -2", got)
	}
}
`
	wantsMul = `package calc

import "testing"

func TestMul(t *testing.T) {
	if Mul(2, 3) != 6 {
		t.Error("Mul(2, 3) isn't 6")
	}
}
`
)

// adding is the fixture's spec with one more locked test file, which goes to
// path. The tests that must pass are named, if any.
func adding(t *testing.T, path, content string, mustPass ...string) Loaded {
	t.Helper()
	task := mappedTask()
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: path, Source: "more_test.go", SHA256: sum(content)})
	if len(mustPass) > 0 {
		task.Spec.Tests.MustPass = append(task.Spec.Tests.MustPass, PackageTests{Package: "./calc", Tests: mustPass})
	}
	return loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd, "more_test.go": content})
}

// A change that passed a version of the tests goes through a spec check of one
// that was written against it, and has to fail that one's tests.
func TestSpecCheckAgainstAChange(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	// A hand-in brings the locked tests along.
	change := func(calc string) []byte {
		return f.patch(edits(map[string]string{"calc/calc.go": calc, "calc/add_test.go": lockedAdd}))
	}
	for name, c := range map[string]struct {
		spec   Loaded
		change []byte
		want   AgainstCheck // but for its patch
		finds  []string
		says   string // the finding that blocks the lock
	}{
		"it passes the old tests by their inputs": {
			spec: adding(t, "calc/more_test.go", moreAdds, "TestAddMore"), change: change(hardcodedAdd),
			want: AgainstCheck{Fails: true, Tests: []PackageTests{{Package: "./calc", Tests: []string{"TestAddMore"}}}, Gate: GateMustPass,
				Detail: "./calc TestAddMore failed"},
			finds: []string{"no-fakes ", "unmapped-test ./calc TestAddMore"},
		},
		"it breaks what worked": {
			spec: adding(t, "calc/more_test.go", subBelowZero), change: change(oddCalc),
			want:  AgainstCheck{Fails: true, Gate: GateKeepPassing, Detail: "./calc: TestSubBelowZero failed"},
			finds: []string{"no-fakes "},
		},
		// As a test that was locked before, and that another task's change has passed since.
		"a test that must pass does without it": {
			spec: adding(t, "calc/more_test.go", subBelowZero, "TestSubBelowZero"), change: change(oddCalc),
			want: AgainstCheck{Fails: true, Tests: []PackageTests{{Package: "./calc", Tests: []string{"TestSubBelowZero"}}}, Gate: GateMustPass,
				Detail: "./calc TestSubBelowZero failed"},
			finds: []string{"no-fakes ", "passes-on-base ./calc TestSubBelowZero", "unmapped-test ./calc TestSubBelowZero"},
		},
		"nothing is wrong with it": {
			spec: adding(t, "calc/more_test.go", moreAdds, "TestAddMore"), change: change(fixedCalc),
			finds: []string{"shows-nothing! task-1", "unmapped-test ./calc TestAddMore", "no-fakes "},
			says:  "The change that this version was written against, task-1, passes its tests. So its tests show nothing wrong with it.",
		},
		"it doesn't build with the tests": {
			spec: adding(t, "calc/more_test.go", wantsMul, "TestMul"), change: change(fixedCalc),
			want:  AgainstCheck{Gate: GateMustPass},
			finds: []string{"shows-nothing! task-1", "no-build-on-base ./calc", "unmapped-test ./calc TestMul", "no-fakes "},
			says:  "The change that this version was written against, task-1, doesn't build with its tests: ",
		},
		"it doesn't apply": {
			spec: adding(t, "calc/more_test.go", moreAdds, "TestAddMore"), change: []byte(strings.ReplaceAll(string(change(fixedCalc)), "Add returns", "Add gives")),
			want:  AgainstCheck{Gate: GateApply},
			finds: []string{"shows-nothing! task-1", "unmapped-test ./calc TestAddMore", "no-fakes "},
			says:  "The change that this version was written against, task-1, was refused by the apply gate before any of its tests ran: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			card := f.specCheck(SpecInput{Spec: c.spec, Runs: 1, Against: &Fake{Name: "task-1", Patch: c.change}})
			finds := kinds(card)
			slices.Sort(finds)
			slices.Sort(c.finds)
			if !slices.Equal(finds, c.finds) || card.Lockable != c.want.Fails {
				t.Errorf("lockable %v, findings %q, want %q", card.Lockable, finds, c.finds)
			}
			got := card.Against
			if got == nil {
				t.Fatal("the card says nothing of the change")
			}
			if got.Handin != "task-1" || got.Patch != patchSHA(c.change) || got.Fails != c.want.Fails || got.Gate != c.want.Gate ||
				!slices.EqualFunc(got.Tests, c.want.Tests, func(x, y PackageTests) bool { return x.Package == y.Package && slices.Equal(x.Tests, y.Tests) }) ||
				c.want.Detail != "" && !strings.HasPrefix(got.Detail, c.want.Detail) || (got.ChangeID == "") != (c.want.Gate == GateApply) {
				t.Errorf("against %+v, want %+v", got, c.want)
			}
			if c.says != "" && (card.Findings[0].Kind != FindShowsNothing || !strings.HasPrefix(card.Findings[0].Detail, c.says) ||
				!strings.HasSuffix(card.Findings[0].Detail, "So its tests show nothing wrong with it.")) {
				t.Errorf("the card says %q", card.Findings[0].Detail)
			}
			if len(card.Fakes) > 0 || len(card.Acceptable()) > 0 {
				t.Errorf("the change is among the fakes %+v", card.Fakes)
			}
			how := map[bool]string{true: "    fails the " + c.want.Gate + " gate each time: " + c.want.Detail, false: "    shows nothing, by the " + c.want.Gate + " gate: "}[c.want.Fails]
			if c.want.Gate == "" {
				how = "    PASSES its tests\n"
			}
			if s := card.Summary(); !strings.Contains(s, "the change that it was written against, task-1:\n"+how) {
				t.Errorf("want %q in\n%s", how, s)
			}
		})
	}
}

// What a version adds may not take the place of a file that the repository has:
// the tests in that one would go away with it.
func TestSpecCheckTakesNoPlace(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	f := newFixture(t, task, nil)
	// The version before took the place of a file too, and said so; another file is in
	// the repository as it was locked.
	git(t, f.repo, "rm", "-q", "report/report_test.go")
	writeFiles(t, f.repo, map[string]string{"calc/add_test.go": strings.ReplaceAll(lockedAdd, "TestAdd", "TestOldAdd"), "calc/same_test.go": subBelowZero})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "more tests")
	old := &task.Spec.Tests.Files[0]
	old.Replaces, old.Drops = sum(strings.ReplaceAll(lockedAdd, "TestAdd", "TestOldAdd")), &Dropped{Tests: []string{"TestOldAdd"}, Why: "It is wrong."}
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/same_test.go", Source: "same_test.go", SHA256: sum(subBelowZero)},
		LockedFile{Path: "calc/calc_test.go", Source: "more_test.go", SHA256: sum(moreAdds)})
	task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestAddMore"}
	spec := loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd, "same_test.go": subBelowZero, "more_test.go": moreAdds})
	card := f.specCheck(SpecInput{Spec: spec, Runs: 1,
		Against: &Fake{Name: "task-1", Patch: f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd, "calc/add_test.go": lockedAdd}))}})
	want := Finding{Kind: FindTakesPlace, Blocks: true, Subject: "calc/calc_test.go",
		Detail: "calc/calc_test.go would take the place of a file that the repository has, with TestSub in it. Whatever is in that one would go away.",
		Fix:    "Put the tests that this version adds in a file of a name that nothing has yet."}
	if got := kinds(card); card.Lockable || !reflect.DeepEqual(card.Findings[0], want) ||
		!slices.Equal(got, []string{"takes-a-place! calc/calc_test.go", "shows-nothing! task-1", "unmapped-test ./calc TestAddMore", "no-fakes ", "drops-tests calc/add_test.go"}) {
		t.Errorf("lockable %v, the first finding is %+v, all are %q", card.Lockable, card.Findings[0], got)
	}
}

// Only what fails the same way each time shows something wrong with a change.
func TestJudgeAgainst(t *testing.T) {
	t.Parallel()
	verdict := func(gate, detail string, tests ...TestResult) *Verdict {
		v := &Verdict{Patch: PatchDigest{SHA256: "p", ChangeID: "c"}, Tests: tests}
		for _, name := range []string{GateApply, GateScope, GateDependencies, GateMustPass, GateKeepPassing, GateRerun} {
			if v.add(Gate{Name: name, Passed: name != gate, Detail: map[bool]string{true: detail}[name == gate]}); name == gate {
				break
			}
		}
		return v
	}
	result := func(pkg, name, r string) TestResult { return TestResult{Package: pkg, Test: name, Result: r} }
	good := result("./a", "TestOld", "pass")
	for name, c := range map[string]struct {
		runs  []*Verdict
		tests []PackageTests // what fails each time
		says  string         // why it shows nothing, or "" if it does
	}{
		"some of them each time": {runs: []*Verdict{
			verdict(GateMustPass, "first", good, result("./a", "TestOne", "fail"), result("./a", "TestTwo", "timeout"), result("./b", "TestThree", "fail")),
			verdict(GateMustPass, "second", good, result("./a", "TestOne", "fail"), result("./a", "TestTwo", "fail"), result("./b", "TestThree", "pass")),
		}, tests: []PackageTests{{Package: "./a", Tests: []string{"TestOne", "TestTwo"}}}},
		"in two packages": {runs: []*Verdict{
			verdict(GateMustPass, "why", good, result("./a", "TestOne", "fail"), result("./b", "TestThree", "fail"), result("./b", "TestFour", "fail")),
			verdict(GateMustPass, "why", good, result("./a", "TestOne", "fail"), result("./b", "TestThree", "fail"), result("./b", "TestFour", "fail")),
		}, tests: []PackageTests{{Package: "./a", Tests: []string{"TestOne"}}, {Package: "./b", Tests: []string{"TestThree", "TestFour"}}}},
		"other tests than must-pass ones": {runs: []*Verdict{verdict(GateKeepPassing, "./a: TestX failed"), verdict(GateKeepPassing, "./a: TestX failed")}},
		"never":                           {runs: []*Verdict{verdict("", ""), verdict("", "")}, says: "passes its tests"},
		"only the first time": {runs: []*Verdict{verdict(GateMustPass, "why", result("./a", "TestOne", "fail")), verdict("", "")},
			says: "passed its tests one time, and failed the must-pass gate another: why"},
		"only the second time": {runs: []*Verdict{verdict("", ""), verdict(GateKeepPassing, "why")},
			says: "passed its tests one time, and failed the keep-passing gate another: why"},
		"another one each time": {runs: []*Verdict{verdict(GateMustPass, "why", result("./a", "TestOne", "fail")), verdict(GateMustPass, "but", result("./a", "TestTwo", "fail"))},
			says: "fails none of its tests each time: why"},
		"another gate each time": {runs: []*Verdict{verdict(GateMustPass, "why", result("./a", "TestOne", "fail")), verdict(GateKeepPassing, "but")},
			says: "doesn't fail the same tests each time"},
		"another package each time": {runs: []*Verdict{verdict(GateKeepPassing, "./a: TestX failed"), verdict(GateKeepPassing, "./b: TestY failed")},
			says: "doesn't fail the same tests each time"},
		"a test that skips": {runs: []*Verdict{verdict(GateMustPass, "why", good, result("./a", "TestOne", "skip")), verdict(GateMustPass, "why", good, result("./a", "TestOne", "missing"))},
			says: "fails none of its tests each time: why"},
		"tests that don't build": {runs: []*Verdict{verdict(GateMustPass, "why", good, result("./a", "TestOne", "build-failed")), verdict(GateMustPass, "why", good, result("./a", "TestOne", "build-failed"))},
			says: "doesn't build with its tests: why"},
		"only the second run of each": {runs: []*Verdict{verdict(GateRerun, "why"), verdict(GateRerun, "why")},
			says: "passes its tests one time, and fails them another: why"},
		"nothing that it may change": {runs: []*Verdict{verdict(GateScope, "why"), verdict(GateScope, "why")},
			says: "was refused by the scope gate before any of its tests ran: why"},
	} {
		got, finding := judgeAgainst(Fake{Name: "task-1"}, c.runs)
		first := c.runs[0].failedGate()
		if first == nil {
			first = c.runs[1].failedGate()
		}
		want := &AgainstCheck{Handin: "task-1", Patch: "p", ChangeID: "c", Fails: c.says == "", Tests: c.tests}
		if first != nil {
			want.Gate, want.Detail = first.Name, first.Detail
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
		switch {
		case c.says == "" && finding != nil:
			t.Errorf("%s: %+v", name, finding)
		case c.says != "" && (finding == nil || finding.Kind != FindShowsNothing || !finding.Blocks || finding.Subject != "task-1" ||
			finding.Detail != "The change that this version was written against, task-1, "+c.says+". So its tests show nothing wrong with it."):
			t.Errorf("%s: %+v, want %q", name, finding, c.says)
		}
	}
}

// The change runs after the fakes, twice, and a runner has to bring both verdicts.
func TestFinishCardAgainst(t *testing.T) {
	t.Parallel()
	f := newFixture(t, mappedTask(), nil)
	stub := Fake{Name: "stub", Patch: f.patch(edits(map[string]string{"calc/calc.go": stubAdd}))}
	change := Fake{Name: "task-1", Patch: f.patch(edits(map[string]string{"calc/calc.go": hardcodedAdd}))}
	in := SpecInput{Spec: adding(t, "calc/more_test.go", moreAdds, "TestAddMore"), Repo: f.repo, Runs: 1, Fakes: []Fake{stub}, Against: &change}
	fakes, err := in.FakesToRun()
	if err != nil || len(fakes) != 3 || fakes[0].Name != "stub" || fakes[1].Name != "task-1" || fakes[2].Name != "task-1" {
		t.Fatalf("to run: %+v, %v", fakes, err)
	}
	var steps []int
	in.Step = func(step, of int) { steps = append(steps, step, of) }
	want := f.specCheck(in)
	if !slices.Equal(steps, []int{1, 4, 2, 4, 3, 4, 4, 4}) {
		t.Errorf("steps %v", steps)
	}
	c := Checker{TempDir: t.TempDir()}
	base, _, err := c.SpecBase(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	verdicts := make([]*Verdict, len(fakes))
	for i, fk := range fakes {
		if verdicts[i], err = c.Check(context.Background(), Input{Spec: in.Spec, Repo: f.repo, Patch: fk.Patch}); err != nil {
			t.Fatal(err)
		}
	}
	card, err := c.FinishCard(context.Background(), in, base, verdicts)
	if err != nil || cardJSON(t, card) != cardJSON(t, want) || !card.Against.Fails || len(card.Fakes) != 1 || !card.Lockable {
		t.Fatalf("%v\n%s\nwant\n%s", err, cardJSON(t, card), cardJSON(t, want))
	}
	if own := verdicts[2].Patch.ChangeID; card.Against.ChangeID != own || own == verdicts[0].Patch.ChangeID {
		t.Errorf("the card goes by change %s, and the one that it was written against is %s", card.Against.ChangeID, own)
	}
	// Once is not enough, and neither is another change's verdict.
	other := *verdicts[2]
	other.Patch.SHA256 = verdicts[0].Patch.SHA256
	told := *base
	told.Against = &AgainstCheck{Fails: true}
	for name, c := range map[string]struct {
		base     *Card
		verdicts []*Verdict
		want     string
	}{
		"one run":          {base, verdicts[:2], "2 verdicts for 3 fakes"},
		"another's second": {base, []*Verdict{verdicts[0], verdicts[1], &other}, "fake task-1's verdict is for spec"},
		"no second":        {base, []*Verdict{verdicts[0], verdicts[1], nil}, "fake task-1 has no verdict"},
		"the base's word":  {&told, verdicts, "the runs on the base came back with a change that the spec was written against"},
	} {
		if card, err := (Checker{}).FinishCard(context.Background(), in, c.base, c.verdicts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, %v", name, card, err)
		}
	}
}
