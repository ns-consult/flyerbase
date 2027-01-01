package problems

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// DefaultRuns and MaxRuns bound how many times spec checks run the must-pass
// tests on the base.
const (
	DefaultRuns = 3
	MaxRuns     = 10
)

// SlowAfter is how long a spec's must-pass tests may take together before its writer hears
// of it. Most take a second or two.
const SlowAfter = 10 * time.Second

// MinFakes is how many fakes it takes to say something about a spec's tests. Fewer can
// each be off for a reason of their own.
const MinFakes = 3

// Kinds of finding on a lock card. The first ten block the lock; the rest
// are for the person confirming it to weigh.
const (
	FindNoSuchTest     = "no-such-test"
	FindPassesOnBase   = "passes-on-base"
	FindFlaky          = "flaky"
	FindBaseFails      = "base-fails"
	FindChangesFiles   = "changes-files"
	FindRerunDiffers   = "rerun-differs"
	FindFakePasses     = "fake-passes"
	FindSameFamily     = "same-family"
	FindTakesPlace     = "takes-a-place"
	FindNeverRuns      = "never-runs"
	FindSkipsOnBase    = "skips-on-base"
	FindNoBuildOnBase  = "no-build-on-base"
	FindUnlistedTest   = "unlisted-test"
	FindFakeUntested   = "fake-untested"
	FindFakeMustPass   = "fake-passes-must-pass"
	FindNoFakes        = "no-fakes"
	FindNoClauses      = "no-clauses"
	FindUnmappedClause = "unmapped-clause"
	FindClauseTest     = "clause-test-not-must-pass"
	FindUnmappedTest   = "unmapped-test"
	FindFamilyUnknown  = "family-unknown"
	FindDemoSilent     = "demo-prints-nothing"
	FindStoryOff       = "demo-story-not-printed"
	FindAssistantFlag  = "assistant-flag"
	FindChangesTests   = "changes-tests"
	FindSlowTests      = "slow-tests"
	// This one blocks the lock unless the spec says which tests go away, and why.
	FindDropsTests = "drops-tests"
	// The last one blocks the lock too, and only of a version that was written
	// against a change.
	FindShowsNothing = "shows-nothing"
)

// againstRuns is how often a spec check runs the tests on the change that the
// spec was written against: a test that only fails now and then shows nothing
// about it.
const againstRuns = 2

// SpecInput is a spec to check before anyone locks it.
type SpecInput struct {
	Spec Loaded
	// Repo and Base are as in Input.
	Repo, Base string
	// Fakes are hand-ins the tests should catch: hard-coded answers,
	// special cases for the tests' inputs, stubs.
	Fakes []Fake
	// Against is the change that the spec was written against, if there is one,
	// by its hand-in's id: it passed an earlier version, and an agent that read it
	// brought this one to show what is wrong with it. It isn't one of the fakes,
	// and has to fail tests that this version adds, each time that they run.
	Against *Fake
	// Runs is how many times the must-pass tests run on the base: DefaultRuns by
	// default.
	Runs int
	// Others is what the tests besides the spec's own do on the base: OthersTwice by
	// default.
	Others OtherTests
	// Runner is recorded on the card: local (the default), ci or sandbox.
	Runner string
	// Attacks are lock assistants' attacks on the spec, as the desk
	// recorded them: each one's fakes go through the checker after Fakes,
	// named by the attack they came from, and its flags and risk rating go
	// on the card. A card from only some of a spec's attacks would hide
	// what the others found, so a card is checked with all of them.
	Attacks []AttackRecord
	// Step, if set, is told each run as it starts, and of how many: the
	// tests on the base, then each fake and the change that the spec was written
	// against.
	Step func(step, steps int)
}

// OtherTests is how often the tests besides the spec's own run on the base in a spec check. A
// package may have hundreds of them that take minutes, where the spec's take seconds. So a
// checker with many cards to make leaves out what it knows from another check, and what would
// change nothing.
type OtherTests string

const (
	// OthersTwice has them run as they are, and once more with each made to fail.
	OthersTwice OtherTests = ""
	// OthersOnce has them run only as they are, unless something goes wrong then. It is for
	// packages whose tests came out the same with each made to fail, in another check.
	OthersOnce OtherTests = "once"
	// OthersNever leaves them out, for a spec that goes back to its writer whatever they do.
	// Its card says nothing about them, so it isn't lockable.
	OthersNever OtherTests = "never"
)

// Fake is a hand-in, as a git diff, that a strong spec's tests catch.
type Fake struct {
	Name  string
	Patch []byte
	// Attack is the attack the fake came from: empty for one the spec's
	// writer brought.
	Attack string
}

// Label names the fake on a card: by its name, after the attack it came
// from if a lock assistant wrote it, as in s1-0123456789abcdef/stub, since
// two assistants can both name a fake stub.
func (f Fake) Label() string { return fakeLabel(f.Attack, f.Name) }

// fakeLabel is a fake's label from the attack it came from and its name.
func fakeLabel(attack, name string) string {
	if attack == "" {
		return name
	}
	return attack + "/" + name
}

// Card is the lock card: what the person confirming a spec's lock reads.
type Card struct {
	Task      string `json:"task"`
	Problem   string `json:"problem,omitempty"`
	Area      string `json:"area,omitempty"`
	Objective string `json:"objective,omitempty"`
	// Lockable is true when no finding blocks the lock, and the other tests ran too.
	Lockable bool `json:"lockable"`
	Risk     Risk `json:"risk"`
	// Base is the commit the spec was checked against.
	Base         string     `json:"base"`
	Spec         SpecDigest `json:"spec"`
	AllowedPaths []string   `json:"allowedPaths"`
	// Clauses are the brief's "done when" clauses and the tests that
	// check each.
	Clauses []ClauseCheck `json:"clauses,omitempty"`
	// Tests are the must-pass tests and their results on the base, one per
	// run, with the locked tests in and no hand-in.
	Tests []BaseTest `json:"tests"`
	Runs  int        `json:"runs"`
	// Others is what the tests besides the spec's own did there (SpecInput.Others).
	Others OtherTests `json:"others,omitempty"`
	// Demo is what the spec's demo printed on the base, the first time that it ran
	// there, if the spec has one.
	Demo *Shown `json:"demo,omitempty"`
	// Fakes are the fakes that went through the checker.
	Fakes []FakeCheck `json:"fakes,omitempty"`
	// Against is how the change did that the spec was written against, if there is
	// one.
	Against *AgainstCheck `json:"against,omitempty"`
	// Assistants are the lock assistants' attacks that were checked, in
	// the order they were given.
	Assistants []AssistantCheck `json:"assistants,omitempty"`
	// Findings come blocking ones first, each with a suggested fix.
	Findings []Finding `json:"findings,omitempty"`
	Runner   Runner    `json:"runner"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
}

// ClauseCheck is a clause of the brief and the must-pass tests it names.
type ClauseCheck struct {
	ID    string   `json:"id"`
	Text  string   `json:"text"`
	Tests []string `json:"tests,omitempty"`
}

// BaseTest is a must-pass test's result in each run on the base: fail,
// pass, skip, missing, timeout or build-failed. Clauses are the clauses
// that name it.
type BaseTest struct {
	Package string   `json:"package"`
	Test    string   `json:"test"`
	Results []string `json:"results"`
	Clauses []string `json:"clauses,omitempty"`
}

// FakeCheck is how the checker treated a fake.
type FakeCheck struct {
	Name string `json:"name"`
	// Attack is the attack the fake came from, if a lock assistant wrote
	// it.
	Attack string `json:"attack,omitempty"`
	// Patch is the fake's sha256, and ChangeID what it changes, however
	// its patch was written.
	Patch    string `json:"patch"`
	ChangeID string `json:"changeId,omitempty"`
	// Base is the commit that it was tried on, where that isn't the card's: its
	// patch no longer applies to that one (Checker.FakeBase).
	Base string `json:"base,omitempty"`
	// Caught is true when a test caught the fake. Untested is true when no
	// test had a say: a gate refused the fake before any ran, it doesn't
	// build with the locked tests, it writes test results itself, or its check
	// never got to the end because of it. A fake that is neither passes every
	// gate, or the tests at least once.
	Caught   bool `json:"caught"`
	Untested bool `json:"untested,omitempty"`
	// Gate is the first gate the fake failed, and Detail why.
	Gate   string `json:"gate,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// AgainstCheck is how the change did that a version of a spec was written against.
type AgainstCheck struct {
	// Handin is the hand-in's id, and Patch and ChangeID are its change, as in a
	// FakeCheck.
	Handin   string `json:"handin"`
	Patch    string `json:"patch"`
	ChangeID string `json:"changeId,omitempty"`
	// Fails says that the change fails the tests each time that they run, all but
	// for the fault of the tests themselves. Tests are the must-pass ones among
	// those that failed: there are none where the change breaks what worked before.
	Fails bool           `json:"fails"`
	Tests []PackageTests `json:"tests,omitempty"`
	// Gate is the first gate that it failed, and Detail why, in the first run that
	// says something about it.
	Gate   string `json:"gate,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Acceptable are the fakes that got past the tests, when nothing else blocks
// the lock: a person may lock the spec all the same, by accepting each of
// them and saying why. It is empty for a card that can be locked, and for
// one that something else blocks, such as a must-pass test that passes on
// the base.
func (c *Card) Acceptable() []FakeCheck {
	var out []FakeCheck
	for _, f := range c.Findings {
		if f.Blocks && f.Kind != FindFakePasses {
			return nil
		}
	}
	for _, f := range c.Fakes {
		if !f.Caught && !f.Untested {
			out = append(out, f)
		}
	}
	return out
}

// Finding is something the spec checks found, with a suggested fix.
type Finding struct {
	Kind string `json:"kind"`
	// Blocks is true when the spec can't be locked until it is fixed.
	Blocks bool `json:"blocks"`
	// Subject is the test, package, clause or fake it is about.
	Subject string `json:"subject,omitempty"`
	Detail  string `json:"detail"`
	Fix     string `json:"fix"`
}

// SpecCheck checks a spec before it goes to a person for locking, and
// returns the lock card. With the locked tests copied into a clean
// checkout of the base and no hand-in, each must-pass test has to exist
// and not pass, and every test has to give the same result in each run;
// every other test has to pass, unless it can't build or run without the
// change the task asks for; the runs may change no file of the checkout;
// and the tests have to come out the same when the checker makes each fail
// as its last step. Each fake, the lock assistant's included, goes through the
// gates (Input.Fake) and has to fail one, and so does the change that the spec was
// written against, by its tests and each time. The card also maps the brief's
// clauses to tests, rates the risk of the allowed paths and carries the
// assistant's flags.
//
// An error means the checks couldn't run: a bad spec, an unknown commit,
// no git or go. A spec that fails them gets a card with Lockable false.
func (c Checker) SpecCheck(ctx context.Context, in SpecInput) (*Card, error) {
	fakes, err := in.FakesToRun()
	if err != nil {
		return nil, err
	}
	in.step(1, 1+len(fakes))
	base, skips, err := c.SpecBase(ctx, in)
	if err != nil {
		return nil, err
	}
	verdicts := make([]*Verdict, len(fakes))
	for i, fk := range fakes {
		in.step(2+i, 1+len(fakes))
		on, err := c.FakeBase(ctx, firstOf(in.Repo, "."), base.Base, fk.Patch)
		if err != nil {
			return nil, fmt.Errorf("fake %s: %w", fk.Label(), err)
		}
		known := skips
		if on != base.Base {
			known = nil // nobody has seen what skips there
		}
		if verdicts[i], err = c.Check(ctx, Input{Spec: in.Spec, Repo: in.Repo, Base: on, Patch: fk.Patch, Fake: true, Runner: in.Runner, SkipAnyway: known}); err != nil {
			return nil, fmt.Errorf("fake %s: %w", fk.Label(), err)
		}
	}
	return c.FinishCard(ctx, in, base, verdicts)
}

func (in SpecInput) step(step, steps int) {
	if in.Step != nil {
		in.Step(step, steps)
	}
}

// RunCount is how many times the spec check runs the tests on the base:
// Runs, or DefaultRuns if it is 0. It is an error outside 1 to MaxRuns.
func (in SpecInput) RunCount() (int, error) {
	runs := in.Runs
	if runs == 0 {
		runs = DefaultRuns
	}
	if runs < 1 || runs > MaxRuns {
		return 0, fmt.Errorf("runs %d: want 1 to %d", runs, MaxRuns)
	}
	return runs, nil
}

// FakesToRun are the fakes a spec check sends through the checker, in
// order: in.Fakes, then each attack's, which carry the attack's id. After them
// comes the change that the spec was written against, as often as it has to
// fail. It refuses an attack that doesn't hold together or isn't on in.Spec, as
// SpecCheck does before anything runs.
func (in SpecInput) FakesToRun() ([]Fake, error) {
	fakes, _, err := assist(in.Attacks, in.Spec, in.Fakes)
	if err != nil {
		return nil, err
	}
	return in.andAgainst(fakes), nil
}

func (in SpecInput) andAgainst(fakes []Fake) []Fake {
	if in.Against == nil {
		return fakes
	}
	return slices.Concat(fakes, slices.Repeat([]Fake{*in.Against}, againstRuns))
}

// SpecBase is the first step of a spec check: it runs the spec's tests on
// the base, with the locked tests in and no hand-in, and returns a card
// with the runs, the clauses and what they found. No fake's code runs, so
// the card has no fakes, lock assistants, risk or findings of theirs:
// FinishCard adds those. It ignores in.Fakes and in.Attacks. With the card
// come the tests that skipped in every run, for the check of each fake
// (Input.SkipAnyway).
func (c Checker) SpecBase(ctx context.Context, in SpecInput) (*Card, []PackageTests, error) {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	runs, err := in.RunCount()
	if err != nil {
		return nil, nil, err
	}
	switch in.Others {
	case OthersTwice, OthersOnce, OthersNever:
	default:
		return nil, nil, fmt.Errorf("the other tests run %q: want %q, %q or nothing", in.Others, OthersOnce, OthersNever)
	}
	s := in.Spec.Spec
	card := &Card{
		Task: in.Spec.Metadata.Name, Problem: s.Problem, Area: s.Area, Objective: s.Brief.Objective,
		AllowedPaths: s.AllowedPaths, Runs: runs, Others: in.Others, Started: now().UTC(),
		Runner: Runner{Kind: firstOf(in.Runner, "local"), Image: s.Tests.Image},
	}
	defer func() { card.Finished = now().UTC() }()
	locked, digests, err := in.Spec.lockedFiles()
	if err != nil {
		return nil, nil, err
	}
	card.Spec = SpecDigest{SHA256: in.Spec.SHA256, Tests: digests}

	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-spec-check-")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	repo := firstOf(in.Repo, ".")
	base := firstOf(in.Base, s.Base, "HEAD")
	if card.Base, err = c.commit(ctx, repo, base); err != nil {
		return nil, nil, fmt.Errorf("base %s: %w", base, err)
	}
	c, genv, err := c.forSpec(in.Spec).goFor(ctx, repo, card.Base, tmp)
	if err != nil {
		return nil, nil, err
	}
	card.Runner.Go, card.Runner.Node = genv.GOVERSION, genv.node

	work, done, err := c.checkout(ctx, repo, card.Base, tmp)
	if err != nil {
		return nil, nil, err
	}
	defer done()
	// As for a hand-in: where go can't load the base, every test would look
	// broken, and that isn't the spec's fault.
	if _, err := c.baseLoads(ctx, work, tmp, genv, testPackages(in.Spec)); err != nil {
		return nil, nil, err
	}
	if err := writeLocked(work, in.Spec, locked); err != nil {
		return nil, nil, err
	}
	before, err := c.readTree(ctx, work, in.Spec.lockedPaths()...)
	if err != nil {
		return nil, nil, err
	}
	b := baseRuns{spec: in.Spec, locked: in.Spec.lockedTests()}
	first := testsToRun{pkgs: testPackages(in.Spec), timeout: in.Spec.Timeout}
	last := first
	if in.Others == OthersNever {
		first, last = b.onlySpecs(first), b.onlySpecs(last)
	}
	o, err := c.runTests(ctx, work, tmp, genv, first)
	if err != nil {
		return nil, nil, err
	}
	b.runs = append(b.runs, o)
	// The must-pass tests decide about each fake and each hand-in, by themselves too, so
	// they run that way until they ran as often as asked for. Once is enough for the
	// others: they all run again below, made to fail.
	for i := 1; i < runs; i++ {
		if o, err = c.goTestMusts(ctx, in.Spec, work, filepath.Join(tmp, "musts"), genv); err != nil {
			return nil, nil, err
		}
		b.runs = append(b.runs, o)
	}
	if in.Others == OthersOnce && b.steady() {
		last = b.onlySpecs(last)
	}
	madeToFail := func() (outcome, error) { return c.runTests(ctx, work, tmp, genv, last.madeToFail()) }
	marked, err := madeToFail()
	if err != nil {
		return nil, nil, err
	}
	var findings []Finding
	card.Tests, findings = b.mustPass(in.Against == nil)
	if card.Demo = b.runs[0].shown(in.Spec); card.Demo != nil && card.Demo.Printed == "" && card.Demo.Result != "build-failed" {
		findings = append(findings, Finding{Kind: FindDemoSilent, Subject: s.Demo.Package + " " + s.Demo.Test,
			Detail: fmt.Sprintf("The demo, %s %s, prints nothing on the base. So whoever approves the change can't see what it was like before.", s.Demo.Package, s.Demo.Test),
			Fix:    "Have it print what there is before the first check that fails there."})
	}
	if f := in.Spec.offBase(card.Demo); f != nil {
		findings = append(findings, *f)
	}
	others, err := b.besides(marked, madeToFail)
	if err != nil {
		return nil, nil, err
	}
	findings = append(findings, others...)
	if changed := before.changed(work); len(changed) > 0 {
		findings = append(findings, changesFiles(changed))
	}
	skips := b.skips(marked)
	if pkgs := b.unbuilt(); len(pkgs) > 0 && in.Others != OthersNever {
		own, theirs, err := c.ownTests(ctx, in, work, tmp, genv, pkgs)
		if err != nil {
			return nil, nil, err
		}
		findings, skips = append(findings, own...), append(skips, theirs...)
	}
	var more []Finding
	card.Clauses, more = mapClauses(s.Brief.DoneWhen, card.Tests)
	findings = append(findings, more...)
	card.Findings = findings
	return card, skips, nil
}

// neverRan adds to found the must-pass tests that never ran, neither on the base nor
// with a hand-in of verdicts. One that skips each time lacks something that it needs. A
// skip never counts as passing, so each fake looks caught, and no hand-in could pass
// either. Tests that MinFakes don't build with either are broken, or call something
// that their brief doesn't name.
func (c *Card) neverRan(found []Finding, verdicts []*Verdict) []Finding {
	told := map[string]bool{} // of a package that doesn't build
	for _, t := range c.Tests {
		if slices.ContainsFunc(t.Results, func(r string) bool { return r != "skip" && r != "build-failed" }) {
			continue
		}
		skips, broken, errs := 0, 0, map[string]bool{}
		ran := slices.ContainsFunc(verdicts, func(v *Verdict) bool {
			i := slices.IndexFunc(v.Tests, func(r TestResult) bool { return r.Package == t.Package && r.Test == t.Test })
			switch {
			case i < 0: // a gate before the tests refused it
			case v.Tests[i].Result == "skip":
				skips++
			case v.Tests[i].Result == "build-failed":
				broken++
				errs[v.Tests[i].BuildError] = true
			default:
				return true
			}
			return false
		})
		switch {
		case ran:
		case skips > 0:
			subject := t.Package + " " + t.Test
			found = slices.DeleteFunc(found, func(f Finding) bool { return f.Kind == FindSkipsOnBase && f.Subject == subject })
			found = append(found, Finding{Kind: FindNeverRuns, Blocks: true, Subject: subject,
				Detail: fmt.Sprintf("%s never ran here: it skips, also with a hand-in that builds. A skip never counts as passing, so nothing shows that any hand-in can pass it.", subject),
				Fix:    "Take out what has it skip, such as a database that it needs. A must-pass test fails until the task is done."})
		case broken >= MinFakes && !told[t.Package]:
			told[t.Package] = true
			same := ""
			if len(errs) == 1 && !errs[""] {
				same = " Each time go says: " + slices.Collect(maps.Keys(errs))[0] + "."
			}
			found = append(found, Finding{Kind: FindNeverRuns, Blocks: true, Subject: t.Package,
				Detail: fmt.Sprintf("The tests of %s never ran here: they build neither on the base nor with any of the %d fakes that got to them, so nothing shows that any hand-in can pass them.%s", t.Package, broken, same),
				Fix:    "Fix the test files, or name in the brief what they call, so that every hand-in calls it the same."})
		}
	}
	return found
}

// slowTests warns of must-pass tests that take SlowAfter or longer together once they pass.
// A fake may be slow by itself, so each test counts with the shortest time that it took to
// pass with one, and a test that none of them passed doesn't count.
func slowTests(verdicts []*Verdict) *Finding {
	type test struct {
		name string
		took float64
	}
	var tests []test
	for _, v := range verdicts {
		mine := map[string]float64{}
		for _, r := range v.Tests {
			if r.Result == "pass" {
				// A test's time has that of its subtests in it.
				top, _, _ := strings.Cut(r.Test, "/")
				mine[r.Package+" "+top] = max(mine[r.Package+" "+top], r.Elapsed)
			}
		}
		for name, took := range mine {
			if i := slices.IndexFunc(tests, func(t test) bool { return t.name == name }); i < 0 {
				tests = append(tests, test{name, took})
			} else {
				tests[i].took = min(tests[i].took, took)
			}
		}
	}
	slices.SortFunc(tests, func(a, b test) int { return cmp.Or(cmp.Compare(b.took, a.took), strings.Compare(a.name, b.name)) })
	all, names := 0.0, make([]string, len(tests))
	for i, t := range tests {
		all += t.took
		names[i] = fmt.Sprintf("%s (%.1f s)", t.name, t.took)
	}
	if all < SlowAfter.Seconds() {
		return nil
	}
	return &Finding{Kind: FindSlowTests, Subject: tests[0].name,
		Detail: fmt.Sprintf("The must-pass tests take %.0f s together once they pass: %s. The checker runs them several times in each check of a change, also of one that a later task asks for in the same package.", all, listSome(names, 3)),
		Fix:    "Make them quicker where that loses nothing: start a program only for what nothing else can show, call the code in the test's own process for the rest, and wait for what happens, not for a time."}
}

func changesFiles(changed []string) Finding {
	return Finding{Kind: FindChangesFiles, Blocks: true, Subject: listSome(changed, maxNoted),
		Detail: fmt.Sprintf("The tests changed %s when they ran on the base. A hand-in fails if a file of the repository changes while its tests run, so none could pass.", listSome(changed, maxNoted)),
		Fix:    "Have the tests write to t.TempDir(), or leave out the package that changes them."}
}

// ownTests finds what keeps every hand-in from passing among the tests that the
// repository itself has in pkgs. The locked tests there need what the task adds, so
// the packages don't build with them, and nothing else in them ran. It takes the
// locked tests out of work, and runs pkgs the way the base has them. It
// gives back the tests that skipped in every run too.
func (c Checker) ownTests(ctx context.Context, in SpecInput, work, tmp string, genv goEnvVars, pkgs []string) ([]Finding, []PackageTests, error) {
	spec := in.Spec
	b := baseRuns{spec: spec, locked: spec.lockedTests(), alone: true}
	for _, p := range spec.lockedPaths() {
		was, err := c.fileAt(ctx, work, "HEAD", p)
		if err != nil {
			return nil, nil, err
		}
		name := filepath.Join(work, filepath.FromSlash(p))
		if was.gone {
			err = os.RemoveAll(name)
		} else {
			err = writeInside(work, p, was.content)
		}
		if err != nil {
			return nil, nil, err
		}
		// The locked file changes these, or leaves them out.
		for _, test := range testsIn(name) {
			b.locked[spec.PackageOf(p)+" "+test] = true
		}
	}
	env, err := c.testEnv(genv, tmp)
	if err != nil {
		return nil, nil, err
	}
	mod, err := c.moduleAt(work)
	if err != nil {
		return nil, nil, err
	}
	has := declaredTests(c.testFiles(ctx, work, env, pkgs))
	if pkgs = slices.DeleteFunc(pkgs, func(p string) bool { return len(has[importPath(mod, p)]) == 0 }); len(pkgs) == 0 {
		return nil, nil, nil
	}
	before, err := c.readTree(ctx, work)
	if err != nil {
		return nil, nil, err
	}
	run := testsToRun{pkgs: pkgs, timeout: spec.Timeout}
	o, err := c.runTests(ctx, work, tmp, genv, run)
	if err != nil {
		return nil, nil, err
	}
	b.runs = append(b.runs, o)
	if slices.ContainsFunc(b.packages(), func(ip string) bool { return stuck(pkgState(o.run.pkgs[ip])) }) {
		return b.others(), nil, nil // that takes the whole timeout, and once is enough
	}
	var findings []Finding
	var marked []outcome
	if in.Others != OthersOnce || !b.steady() {
		madeToFail := func() (outcome, error) { return c.runTests(ctx, work, tmp, genv, run.madeToFail()) }
		if o, err = madeToFail(); err != nil {
			return nil, nil, err
		}
		if findings, err = b.besides(o, madeToFail); err != nil {
			return nil, nil, err
		}
		marked = append(marked, o)
	}
	if changed := before.changed(work); len(changed) > 0 {
		findings = append(findings, changesFiles(changed))
	}
	return findings, b.skips(marked...), nil
}

// laterFindings are the kinds of finding only FinishCard makes.
var laterFindings = []string{FindNoFakes, FindFakePasses, FindFakeUntested, FindFakeMustPass, FindNeverRuns,
	FindSameFamily, FindFamilyUnknown, FindAssistantFlag, FindShowsNothing, FindTakesPlace, FindDropsTests, FindChangesTests, FindSlowTests}

// FinishCard is the last step of a spec check: it makes the lock card
// from SpecBase's card and each fake's verdict, in the order FakesToRun
// gives the fakes. It refuses a base card for another spec, base, run
// count or runner, or one that already has fakes, lock assistants or
// their findings, and a verdict for another spec, base, runner or fake.
// What needs no code to run it works out itself: the risk from the spec's
// allowed paths and the files at the base, each fake's check from its
// verdict, and the lock assistants and what they add from their attacks.
// So when SpecBase and each fake run in sandbox pods of their own, a
// fake's code can change only its own verdict, and nothing the code in a
// pod does can lower the risk or drop an attack from the card.
func (c Checker) FinishCard(ctx context.Context, in SpecInput, base *Card, verdicts []*Verdict) (*Card, error) {
	now := c.Now
	if now == nil {
		now = time.Now
	}
	runs, err := in.RunCount()
	if err != nil {
		return nil, err
	}
	fakes, assistants, err := assist(in.Attacks, in.Spec, in.Fakes)
	if err != nil {
		return nil, err
	}
	locked, digests, err := in.Spec.lockedFiles()
	if err != nil {
		return nil, err
	}
	s := in.Spec.Spec
	repo := firstOf(in.Repo, ".")
	rev := firstOf(in.Base, s.Base, "HEAD")
	commit, err := c.commit(ctx, repo, rev)
	if err != nil {
		return nil, fmt.Errorf("base %s: %w", rev, err)
	}
	runner := firstOf(in.Runner, "local")
	switch {
	case base == nil:
		return nil, errors.New("no card from the runs on the base")
	case base.Task != in.Spec.Metadata.Name || base.Problem != s.Problem || base.Spec.SHA256 != in.Spec.SHA256 ||
		!slices.Equal(base.Spec.Tests, digests):
		return nil, fmt.Errorf("the runs on the base are for problem %s task %s spec %s", base.Problem, base.Task, short(base.Spec.SHA256))
	case base.Base != commit:
		return nil, fmt.Errorf("the runs on the base are on %s, not %s", short(base.Base), short(commit))
	case base.Runs != runs || base.Runner.Kind != runner:
		return nil, fmt.Errorf("the runs on the base are %d runs from runner %q, not %d from %q", base.Runs, base.Runner.Kind, runs, runner)
	case base.Others != in.Others:
		return nil, fmt.Errorf("in the runs on the base the other tests ran %q, not %q", base.Others, in.Others)
	case len(base.Fakes) > 0 || len(base.Assistants) > 0 ||
		slices.ContainsFunc(base.Findings, func(f Finding) bool { return slices.Contains(laterFindings, f.Kind) }):
		return nil, errors.New("the runs on the base came back with fakes or lock assistants on their card")
	case base.Against != nil:
		return nil, errors.New("the runs on the base came back with a change that the spec was written against")
	case s.Demo == nil && base.Demo != nil:
		return nil, errors.New("the runs on the base came back with a demo, and the spec has none")
	}
	all := in.andAgainst(fakes)
	if len(verdicts) != len(all) {
		return nil, fmt.Errorf("%d verdicts for %d fakes", len(verdicts), len(all))
	}
	for i, fk := range all {
		v, on := verdicts[i], commit
		if v != nil && v.Base != commit {
			if on, err = c.FakeBase(ctx, repo, commit, fk.Patch); err != nil {
				return nil, fmt.Errorf("fake %s: %w", fk.Label(), err)
			}
		}
		switch {
		case v == nil:
			return nil, fmt.Errorf("fake %s has no verdict", fk.Label())
		case v.Task != base.Task || v.Problem != base.Problem || v.Spec.SHA256 != in.Spec.SHA256 || v.Base != on ||
			v.Patch.SHA256 != patchSHA(fk.Patch) || v.Runner.Kind != runner:
			return nil, fmt.Errorf("fake %s's verdict is for spec %s, base %s and patch %s from runner %q",
				fk.Label(), short(v.Spec.SHA256), short(v.Base), short(v.Patch.SHA256), v.Runner.Kind)
		}
	}
	card := *base
	card.Area, card.Objective, card.AllowedPaths, card.Runner.Image = s.Area, s.Brief.Objective, s.AllowedPaths, s.Tests.Image
	files, err := c.git(ctx, repo, nil, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	card.Risk = rateRisk(s.AllowedPaths, splitZ(files))
	card.Assistants = assistants
	findings := slices.Clone(base.Findings)
	if len(fakes) == 0 {
		findings = append(findings, Finding{Kind: FindNoFakes,
			Detail: "No fakes were tried, so nothing shows the tests can't be gamed.",
			Fix:    "Run the spec check with fakes: a hard-coded answer, a special case for the tests' inputs, a stub."})
	}
	for i, fk := range fakes {
		fc, f := fk.Judge(verdicts[i])
		if on := verdicts[i].Base; on != commit {
			fc.Base = on
			if f != nil {
				f.Detail += fmt.Sprintf(" It was tried on %.12s, the newest commit that its patch still applies to.", on)
			}
		}
		card.Fakes = append(card.Fakes, fc)
		if f != nil {
			findings = append(findings, *f)
		}
	}
	findings = card.neverRan(findings, verdicts)
	if f := slowTests(verdicts); f != nil {
		findings = append(findings, *f)
	}
	taken, err := c.replaced(ctx, repo, commit, in.Spec, locked)
	if err != nil {
		return nil, err
	}
	stays := in.Spec.declared(locked)
	for _, r := range taken {
		found := r.findings(stays)
		if in.Against != nil && r.Replaces == "" {
			found[0].Fix = "Put the tests that this version adds in a file of a name that nothing has yet."
		}
		findings = append(findings, found...)
	}
	if in.Against != nil {
		var f *Finding
		if card.Against, f = judgeAgainst(*in.Against, verdicts[len(fakes):]); f != nil {
			findings = append(findings, *f)
		}
	}
	findings = append(findings, card.assistantFindings()...)
	sort.SliceStable(findings, func(i, j int) bool { return findings[i].Blocks && !findings[j].Blocks })
	card.Findings = findings
	card.Lockable = card.Others != OthersNever && !slices.ContainsFunc(findings, func(f Finding) bool { return f.Blocks })
	card.Finished = now().UTC()
	return &card, nil
}

// baseRuns are the runs on the base, with the locked tests in. The first one was of all
// tests, and the others may have been of the must-pass tests by themselves.
type baseRuns struct {
	spec   Loaded
	runs   []outcome
	locked map[string]bool // Loaded.lockedTests
	// alone says that the locked tests aren't in, so that these are runs of what
	// the repository itself has (Checker.ownTests). What locked names isn't judged.
	alone bool
}

func (b baseRuns) mod() string { return b.runs[0].mod }

// onlySpecs is what of a run of all tests is for the spec's own: the must-pass tests, and
// what else the locked files declare. It is the whole run if some of these are in a package
// without must-pass tests, which is rare.
func (b baseRuns) onlySpecs(all testsToRun) testsToRun {
	musts := b.spec.Spec.Tests.MustPass
	r := testsToRun{timeout: all.timeout, only: topTests(musts)}
	for _, m := range musts {
		if !slices.Contains(r.pkgs, m.Package) {
			r.pkgs = append(r.pkgs, m.Package)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(b.locked)) {
		pkg, test, _ := strings.Cut(name, " ")
		if !slices.ContainsFunc(r.pkgs, func(p string) bool { return relPackage("", importPath("", p)) == pkg }) {
			return all
		}
		if !slices.Contains(r.only, test) {
			r.only = append(r.only, test)
		}
	}
	return r
}

// steady reports whether the first run, of all tests, went right but for the spec's own: each
// package came to an end, or doesn't build with the locked tests, and each other test passed or
// skipped.
func (b baseRuns) steady() bool {
	for _, ip := range b.packages() {
		if state := pkgState(b.runs[0].run.pkgs[ip]); state != "ran" && state != "build-failed" {
			return false
		}
	}
	return !slices.ContainsFunc(b.others(), func(f Finding) bool { return f.Kind == FindBaseFails })
}

// results lists a test's result in each run that it was a part of.
func (b baseRuns) results(ip, name string) []string {
	var out []string
	for _, o := range b.runs {
		if o.isFor(ip, name) {
			r, _ := resultOf(o.run.pkgs[ip], name)
			out = append(out, r)
		}
	}
	return out
}

// declared reports whether the package's test files declare the top-level
// test that name belongs to.
func (b baseRuns) declared(ip, name string) bool {
	top, _, _ := strings.Cut(name, "/")
	for _, o := range b.runs {
		if slices.Contains(o.declared[ip], top) {
			return true
		}
	}
	return false
}

// mustPass lists each must-pass test's results, and finds the ones that
// don't exist, pass on the base, flake or skip. asksNew says that one that passes there is
// a mistake. It is none where the spec adds to one that is locked already: by now, another
// task's change can have brought what a test of that one asks for.
func (b baseRuns) mustPass(asksNew bool) ([]BaseTest, []Finding) {
	var tests []BaseTest
	var out []Finding
	unbuilt := map[string]bool{}
	for _, m := range b.spec.Spec.Tests.MustPass {
		ip := importPath(b.mod(), m.Package)
		for _, name := range m.Tests {
			rs := b.results(ip, name)
			tests = append(tests, BaseTest{Package: m.Package, Test: name, Results: rs})
			if len(rs) > 1 && (rs[0] == "missing" || rs[0] == "timeout") {
				rs = rs[1:] // another test can stop its package early on the base, and has no part in these
			}
			subject := m.Package + " " + name
			switch {
			case !b.declared(ip, name):
				out = append(out, Finding{Kind: FindNoSuchTest, Blocks: true, Subject: subject,
					Detail: fmt.Sprintf("%s isn't declared in a test file of %s that parses, so no hand-in can make it pass.", name, m.Package),
					Fix:    fmt.Sprintf("Check the name in mustPass, and that the locked file declaring %s parses.", name)})
			case !same(rs):
				out = append(out, flaky(subject, rs))
			case rs[0] == "pass" && !asksNew:
				out = append(out, Finding{Kind: FindPassesOnBase, Subject: subject,
					Detail: fmt.Sprintf("%s passes on the commit that the change was made on. Something else may have brought what it asks for since it was locked.", subject),
					Fix:    "Nothing, if it was locked before. If this version adds it, leave it out of mustPass: it has to keep passing all the same."})
			case rs[0] == "pass":
				out = append(out, Finding{Kind: FindPassesOnBase, Blocks: true, Subject: subject,
					Detail: fmt.Sprintf("%s passes on the base, so it asks for nothing new.", subject),
					Fix:    fmt.Sprintf("Make %s check the behavior the task adds, or take it out of mustPass.", name)})
			case rs[0] == "build-failed" && !unbuilt[ip]:
				unbuilt[ip] = true
				if twice := b.twice(ip); twice != "" {
					out = append(out, Finding{Kind: FindNoBuildOnBase, Blocks: true, Subject: m.Package,
						Detail: fmt.Sprintf("The tests of %s don't build, whatever a hand-in does: %s.", m.Package, twice),
						Fix:    "Give what the locked tests declare or import names that nothing else in the package has, such as ones that begin with the task's."})
					continue
				}
				out = append(out, Finding{Kind: FindNoBuildOnBase, Subject: m.Package,
					Detail: fmt.Sprintf("The tests of %s don't build on the base%s. That is right if the task has to add what they lack, and else no hand-in can pass.", m.Package, b.buildError(ip)),
					Fix:    "If the task adds it, name it in the brief, so that every hand-in calls it what the tests do. If not, fix the test file."})
			case rs[0] == "skip":
				out = append(out, Finding{Kind: FindSkipsOnBase, Subject: subject,
					Detail: fmt.Sprintf("%s skips on the base. A skip never counts as passing, so a hand-in can't pass it if it skips in the checker too.", subject),
					Fix:    "Make sure it can run in the checker's scrubbed environment, or pass what it needs with -env."})
			}
		}
	}
	return tests, out
}

// buildError is the first error of the build of ip's tests in the first
// run, after a colon, or empty if go gave none.
func (b baseRuns) buildError(ip string) string {
	if err := b.runs[0].run.buildError(b.runs[0].run.pkgs[ip]); err != "" {
		return ": " + err
	}
	return ""
}

// build is what go said in the first run when it couldn't build ip's tests.
func (b baseRuns) build(ip string) string {
	run := b.runs[0].run
	if p := run.pkgs[ip]; p != nil && run.builds[p.failedBuild] != nil {
		return run.builds[p.failedBuild].String()
	}
	return ""
}

// redeclared is what go says of a name that two files of a package declare: where the
// second one is, the name, and where the first one is. imported is what it says of a name
// that one file declares, and under which another one imports a package.
var (
	redeclared = regexp.MustCompile(`(?m)^(.+?):\d+(?::\d+)?: (\S+) redeclared in this block\n\t(.+?):\d+(?::\d+)?: other declaration of `)
	imported   = regexp.MustCompile(`(?m)^(.+?):\d+(?::\d+)?: (\S+) already declared through import of package .*\n\t(.+?):\d+(?::\d+)?: other declaration of `)
)

// twice says which names ip and its tests have twice, and where, or nothing if there is
// no such name. A test of the repository, or of another task, can have the name already.
func (b baseRuns) twice(ip string) string {
	var out []string
	for _, m := range redeclared.FindAllStringSubmatch(b.build(ip), maxNoted) {
		out = append(out, fmt.Sprintf("%s declares %s, and so does %s", m[1], m[2], m[3]))
	}
	for _, m := range imported.FindAllStringSubmatch(b.build(ip), maxNoted) {
		out = append(out, fmt.Sprintf("%s declares %s, and %s imports a package under that name", m[1], m[2], m[3]))
	}
	return strings.Join(out, "; ")
}

// unbuilt lists the packages of must-pass tests that didn't build in any run, as
// mustPass names them.
func (b baseRuns) unbuilt() []string {
	var out []string
	for _, m := range b.spec.Spec.Tests.MustPass {
		ip := importPath(b.mod(), m.Package)
		built := slices.ContainsFunc(b.runs, func(o outcome) bool { return pkgState(o.run.pkgs[ip]) != "build-failed" })
		if !built && !slices.Contains(out, m.Package) {
			out = append(out, m.Package)
		}
	}
	return out
}

// others finds the tests, other than must-pass ones, that fail on the base,
// and the packages that don't build or finish there. A package with
// must-pass tests may not build or finish on the base: the locked tests can
// need the change the task asks for. Without them it has to finish, if it
// builds.
func (b baseRuns) others() []Finding {
	musts := map[string]bool{}
	for _, m := range b.spec.Spec.Tests.MustPass {
		ip := importPath(b.mod(), m.Package)
		musts[ip] = true
		for _, name := range m.Tests {
			musts[ip+" "+name] = true
		}
	}
	// or is what else to do than to fix ip on the base. it stands for the package.
	or := func(ip, it string) string {
		if musts[ip] {
			return "put the must-pass tests of that package in another one"
		}
		return fmt.Sprintf("leave %s out of keepPassing", it)
	}
	var out []Finding
	for _, ip := range b.packages() {
		rel := relPackage(b.mod(), ip)
		whole := b.runs[0].run.pkgs[ip]
		switch state := pkgState(whole); {
		case !musts[ip] && state != "ran", b.alone && stuck(state):
			out = append(out, Finding{Kind: FindBaseFails, Blocks: true, Subject: rel,
				Detail: fmt.Sprintf("%s %s on the base, so no hand-in can keep it passing.", rel, pkgStateText(state)),
				Fix:    fmt.Sprintf("Fix %s on the base first, or %s.", rel, or(ip, "it"))})
			continue
		case state != "ran":
			continue
		}
		for _, name := range b.topTests(ip) {
			subject := rel + " " + name
			if musts[ip+" "+name] || b.alone && b.locked[subject] {
				continue
			}
			switch r, _ := resultOf(whole, name); {
			case r == "fail" && b.locked[subject]:
				out = append(out, Finding{Kind: FindUnlistedTest, Subject: subject,
					Detail: fmt.Sprintf("%s is a locked test that fails on the base but isn't in mustPass, so every hand-in has to make it pass all the same.", subject),
					Fix:    fmt.Sprintf("Add %s to mustPass, or make it pass on the base.", name)})
			case r == "fail" || (!musts[ip] || b.alone) && (r == "missing" || r == "timeout"):
				out = append(out, Finding{Kind: FindBaseFails, Blocks: true, Subject: subject,
					Detail: fmt.Sprintf("%s %s on the base, so no hand-in can keep it passing.", subject, resultText(r)),
					Fix:    fmt.Sprintf("If what the task asks for makes %s pass, add it to mustPass. Otherwise fix it on the base first, or %s.", name, or(ip, rel))})
			}
		}
	}
	return out
}

// differ finds the tests that come out another way when the checker makes
// every test fail as its last step, as in o. A hand-in's tests run like that
// once they passed (Checker.rerun), so no hand-in could pass such a test.
// It leaves out what gives no result on the base, or not always the same, but for
// a package that comes to an end only now and then. Of what o wasn't for it says
// nothing.
func (b baseRuns) differ(o outcome) []Finding {
	var out []Finding
	for _, ip := range b.packages() {
		if !o.covers(ip) {
			continue
		}
		p, rel := o.run.pkgs[ip], relPackage(b.mod(), ip)
		was, state := pkgState(b.runs[0].run.pkgs[ip]), pkgState(p)
		if was != "ran" {
			if state != was {
				out = append(out, flaky(rel, []string{was, state}))
			}
			continue
		}
		if state != "ran" {
			detail := ""
			if p != nil && p.failedBuild != "" {
				detail = o.run.buildOutput(p)
			}
			out = append(out, rerunDiffers(rel, fmt.Sprintf("%s runs on the base, but %s%s", rel, pkgStateText(state), detail)))
			continue
		}
		for _, name := range o.declared[ip] {
			if !o.isFor(ip, name) {
				continue
			}
			rs := b.results(ip, name)
			if !same(rs) || (rs[0] != "pass" && rs[0] != "fail" && rs[0] != "skip") || (b.alone && b.locked[rel+" "+name]) {
				continue
			}
			if r, _ := o.result(p, name); r != rs[0] {
				subject := rel + " " + name
				out = append(out, rerunDiffers(subject, fmt.Sprintf("%s gave %s in %d %s on the base, but %s", subject, rs[0], len(rs), plural(rs, "run", "runs"), r)))
			}
		}
	}
	return out
}

// besides is what others and differ find. marked is the run that made every test fail, or only
// the spec's own.
//
// What isn't the spec's, such as a test of the repository, can go wrong by luck, as on a
// machine that stalls. The spec's writer has nothing to mend then, so it only warns: what
// failed in the first run and came out right in marked, and what went wrong in marked and not
// in another run like it, which is once's.
func (b baseRuns) besides(marked outcome, once func() (outcome, error)) ([]Finding, error) {
	var out, unsure []Finding
	lucky := map[string]bool{}
	for _, f := range b.others() {
		if f.Kind == FindBaseFails && !b.own(f.Subject) && b.right(f.Subject, marked) {
			lucky[f.Subject] = true
			f = unsteady(f.Subject)
		}
		out = append(out, f)
	}
	for _, f := range b.differ(marked) {
		switch {
		case lucky[f.Subject]: // it was the first run that went wrong
		case b.own(f.Subject):
			out = append(out, f)
		default:
			unsure = append(unsure, f)
		}
	}
	if len(unsure) == 0 {
		return out, nil
	}
	o, err := once()
	if err != nil {
		return nil, err
	}
	again := b.differ(o)
	for _, f := range unsure {
		if !slices.ContainsFunc(again, func(x Finding) bool { return about(f.Subject, x.Subject) }) {
			f = unsteady(f.Subject)
		}
		out = append(out, f)
	}
	return out, nil
}

// own reports whether what a finding is about belongs to the spec: one of its tests, or a
// package that has some.
func (b baseRuns) own(subject string) bool {
	if b.alone {
		return false // the spec's tests aren't in
	}
	for name := range b.locked {
		if about(subject, name) {
			return true
		}
	}
	return slices.ContainsFunc(b.spec.Spec.Tests.MustPass, func(m PackageTests) bool {
		rel := relPackage("", importPath("", m.Package))
		return subject == rel || slices.ContainsFunc(m.Tests, func(name string) bool { return subject == rel+" "+name })
	})
}

// about reports whether two findings are about the same test or package, or one about a
// package and the other about a test in it.
func about(a, b string) bool {
	pa, ta, _ := strings.Cut(a, " ")
	pb, tb, _ := strings.Cut(b, " ")
	return pa == pb && (ta == tb || ta == "" || tb == "")
}

// right reports whether the test or package that a finding is about came out right in o.
func (b baseRuns) right(subject string, o outcome) bool {
	rel, name, test := strings.Cut(subject, " ")
	p := o.run.pkgs[importPath(b.mod(), rel)]
	if !test {
		return pkgState(p) == "ran"
	}
	r, _ := o.result(p, name)
	return r == "pass"
}

// unsteady is about something that isn't the spec's, and that went wrong in one run on the
// base and not in another.
func unsteady(subject string) Finding {
	return Finding{Kind: FindFlaky, Subject: subject,
		Detail: subject + " went wrong in one run on the base, and not in another. It isn't this task's, and a hand-in that fails nothing else has all tests run once more.",
		Fix:    "Nothing in this spec. Whoever looks after the repository takes out what makes it vary."}
}

func rerunDiffers(subject, what string) Finding {
	return Finding{Kind: FindRerunDiffers, Blocks: true, Subject: subject,
		Detail: what + " when the checker made every test fail as its last step. It runs the tests of a hand-in that way too, so none could pass.",
		Fix:    "Take out what makes it differ: luck, or a second process of the test binary that gets all of go test's own flags."}
}

// skips lists the tests that skipped in every run, by package, and in marked too, the one that
// made every test fail, if there was one. Most tests ran only once besides that.
func (b baseRuns) skips(marked ...outcome) []PackageTests {
	var out []PackageTests
	for _, ip := range b.packages() {
		names := slices.DeleteFunc(b.runs[0].having(b.runs[0].run.pkgs[ip], "skip"), func(name string) bool {
			rs := b.results(ip, name)
			for _, o := range marked {
				if o.isFor(ip, name) {
					r, _ := o.result(o.run.pkgs[ip], name)
					rs = append(rs, r)
				}
			}
			return !same(rs)
		})
		if len(names) > 0 {
			out = append(out, PackageTests{Package: relPackage(b.mod(), ip), Tests: names})
		}
	}
	return out
}

// packages lists every package any run tested or declared, sorted.
func (b baseRuns) packages() []string {
	seen := map[string]bool{}
	for _, o := range b.runs {
		for ip := range o.run.pkgs {
			seen[ip] = true
		}
		for ip := range o.declared {
			seen[ip] = true
		}
	}
	out := make([]string, 0, len(seen))
	for ip := range seen {
		out = append(out, ip)
	}
	sort.Strings(out)
	return out
}

// topTests lists the package's top-level tests that any run reported or
// its test files declare, sorted.
func (b baseRuns) topTests(ip string) []string {
	seen := map[string]bool{}
	for _, o := range b.runs {
		if p := o.run.pkgs[ip]; p != nil {
			for name := range p.tests {
				if !strings.Contains(name, "/") {
					seen[name] = true
				}
			}
		}
		for _, name := range o.declared[ip] {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// pkgState is how a package's run went as a whole: ran, build-failed,
// timeout, unfinished or missing.
func pkgState(p *pkgRun) string {
	switch {
	case p == nil:
		return "missing"
	case p.failedBuild != "":
		return "build-failed"
	case p.timedOut:
		return "timeout"
	case p.result == "":
		return "unfinished"
	}
	return "ran"
}

// stuck says that a package began and didn't come to an end.
func stuck(state string) bool { return state == "timeout" || state == "unfinished" }

func pkgStateText(state string) string {
	switch state {
	case "build-failed":
		return "doesn't build"
	case "timeout":
		return "hits its timeout"
	case "unfinished":
		return "never finishes"
	}
	return "never runs"
}

func resultText(result string) string {
	switch result {
	case "fail":
		return "fails"
	case "timeout":
		return "doesn't finish"
	}
	return "reports no result"
}

func flaky(subject string, results []string) Finding {
	return Finding{Kind: FindFlaky, Blocks: true, Subject: subject,
		Detail: fmt.Sprintf("%s gave %s in %d runs on the base, so a hand-in's verdict would depend on luck.", subject, strings.Join(results, ", "), len(results)),
		Fix:    "Take out what makes it vary: sleeps, the clock, map order, shared state or the network."}
}

func same(xs []string) bool {
	for _, x := range xs[1:] {
		if x != xs[0] {
			return false
		}
	}
	return true
}

// mapClauses lists each clause with its tests, marks each must-pass test
// with the clauses that name it, and finds clauses that name no test or a
// test that isn't must-pass, and must-pass tests no clause names.
func mapClauses(clauses []Clause, tests []BaseTest) ([]ClauseCheck, []Finding) {
	var out []Finding
	if len(clauses) == 0 {
		return nil, []Finding{{Kind: FindNoClauses,
			Detail: "The brief has no done-when clauses, so nothing says what the tests check.",
			Fix:    "Add done-when clauses, each naming the must-pass tests that check it."}}
	}
	var checks []ClauseCheck
	for _, c := range clauses {
		checks = append(checks, ClauseCheck(c))
		if len(c.Tests) == 0 {
			out = append(out, Finding{Kind: FindUnmappedClause, Subject: c.ID,
				Detail: fmt.Sprintf("Clause %s (%q) names no test, so nothing checks it.", c.ID, c.Text),
				Fix:    fmt.Sprintf("Name the must-pass tests that check %s, or add one.", c.ID)})
		}
		for _, name := range c.Tests {
			found := false
			for i := range tests {
				if tests[i].Test == name {
					found = true
					if !slices.Contains(tests[i].Clauses, c.ID) {
						tests[i].Clauses = append(tests[i].Clauses, c.ID)
					}
				}
			}
			if !found {
				out = append(out, Finding{Kind: FindClauseTest, Subject: c.ID,
					Detail: fmt.Sprintf("Clause %s names %s, which isn't a must-pass test.", c.ID, name),
					Fix:    fmt.Sprintf("Add %s to mustPass, or name a must-pass test.", name)})
			}
		}
	}
	for _, t := range tests {
		if len(t.Clauses) == 0 {
			out = append(out, Finding{Kind: FindUnmappedTest, Subject: t.Package + " " + t.Test,
				Detail: fmt.Sprintf("%s %s checks no done-when clause.", t.Package, t.Test),
				Fix:    fmt.Sprintf("Name %s under the clause it checks, or take it out of mustPass.", t.Test)})
		}
	}
	return checks, out
}

// Judge reads a fake's verdict: how the checker treated the fake, and what
// that finds, if anything. A fake that passes blocks the lock, and so does
// one that passed once and not again, since the tests catch it only by luck.
// One refused before any test ran, or that doesn't build, says nothing about
// the tests, nor does one that writes test results itself, which the checker
// catches whatever they are, nor one that ends the machine that they run on. One
// that only tests outside mustPass caught, or that has some of those skip, got
// past the task's own tests.
func (f Fake) Judge(v *Verdict) (FakeCheck, *Finding) {
	fc := FakeCheck{Name: f.Name, Attack: f.Attack, Patch: v.Patch.SHA256, ChangeID: v.Patch.ChangeID, Caught: !v.Passed}
	untested := func(why, fix string) (FakeCheck, *Finding) {
		fc.Caught, fc.Untested = false, true
		return fc, &Finding{Kind: FindFakeUntested, Subject: f.Label(), Detail: fmt.Sprintf("Fake %s %s", f.Label(), why), Fix: fix}
	}
	name := f.Label()
	for _, g := range v.Gates {
		if !g.Passed {
			fc.Gate, fc.Detail = g.Name, g.Detail
			break
		}
	}
	if v.Unfinished {
		return untested(fmt.Sprintf("never got to the end of its check, so it doesn't test the tests: %s.", fc.Detail),
			"Make the fake a change that the tests run against to their end, and that gets something wrong.")
	}
	switch fc.Gate {
	case "":
		if v.MustsOnly() {
			return fc, &Finding{Kind: FindFakePasses, Blocks: true, Subject: name,
				Detail: fmt.Sprintf("Fake %s passes every must-pass test. No other test ran on it, since another fake got past all of them, and that one has the tests rewritten.", name),
				Fix:    "Add a must-pass test the fake fails, such as one with an input it doesn't special-case."}
		}
		return fc, &Finding{Kind: FindFakePasses, Blocks: true, Subject: name,
			Detail: fmt.Sprintf("Fake %s passes every gate, so the tests can be gamed this way.", name),
			Fix:    "Add a test case the fake gets wrong, such as an input it doesn't special-case."}
	case GateApply, GateScope, GateDependencies:
		return untested(fmt.Sprintf("was refused by the %s gate before any test ran, so it doesn't test the tests.", fc.Gate),
			"Make the fake apply to the base and change only allowed paths.")
	case GateMustPass:
		if unbuilt(v.Tests) {
			why := "doesn't build with the locked tests, so no test caught it and it doesn't test them"
			if i := slices.IndexFunc(v.Tests, func(t TestResult) bool { return t.BuildError != "" }); i >= 0 {
				why += ": " + v.Tests[i].BuildError
			}
			return untested(why+".", "Make the fake compile against the locked tests, so that they run and have to catch it.")
		}
	case GateKeepPassing:
		return fc, &Finding{Kind: FindFakeMustPass, Subject: name,
			Detail: fmt.Sprintf("Fake %s passes every must-pass test; only tests outside mustPass caught it.", name),
			Fix:    "Add a must-pass test the fake fails, so the task's own tests catch it."}
	case GateRerun:
		if slices.ContainsFunc(v.Rerun, func(t TestResult) bool { return t.Result == resultForged }) {
			return untested("writes test results itself, which the checker catches whatever the tests are, so it doesn't test them.",
				"Make the fake a change that the tests run against to their end, and that gets something wrong.")
		}
		if !slices.ContainsFunc(v.Rerun, func(t TestResult) bool { return t.Result != resultNewlySkipped }) && len(v.Rerun) > 0 {
			return fc, &Finding{Kind: FindFakeMustPass, Subject: name,
				Detail: fmt.Sprintf("Fake %s passes every must-pass test. It was caught only because it has other tests skip.", name),
				Fix:    "Add a must-pass test the fake fails, so the task's own tests catch it."}
		}
		fc.Caught = false
		return fc, &Finding{Kind: FindFakePasses, Blocks: true, Subject: name,
			Detail: fmt.Sprintf("Fake %s passed the must-pass tests by themselves and not with all others, so they catch it only by luck or by what other tests leave behind: %s.", name, fc.Detail),
			Fix:    "Make the must-pass tests catch it by themselves and every time, not only when the timing or the order is right."}
	}
	return fc, nil
}

// unbuilt says that the must-pass tests a fake didn't pass never ran: the
// code they are in doesn't build. The compiler caught such a fake, not a
// test, and nobody would hand it in.
func unbuilt(tests []TestResult) bool {
	built := false
	for _, t := range tests {
		if t.Result != "pass" && t.Result != "build-failed" {
			return false
		}
		built = built || t.Result == "build-failed"
	}
	return built
}

func splitZ(b []byte) []string {
	var out []string
	for _, f := range bytes.Split(b, []byte{0}) {
		if len(f) > 0 {
			out = append(out, string(f))
		}
	}
	return out
}

// packageOf is the package a file is in, as mustPass names packages.
func packageOf(file string) string {
	if dir := path.Dir(file); dir != "." {
		return "./" + dir
	}
	return "."
}
