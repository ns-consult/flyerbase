package problems

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// resultForged is the result of a test that the checker made fail, and that
// reported a pass or a skip: the hand-in's code wrote it.
const resultForged = "forged"

// resultNewlySkipped is the result of a test that skips with the hand-in, and
// runs without it.
const resultNewlySkipped = "newly-skipped"

// RerunReport is what the second run of a hand-in's tests found: the rerun
// gate, for a verdict that doesn't have it yet.
type RerunReport struct {
	Task    string `json:"task"`
	Problem string `json:"problem,omitempty"`
	// Spec and Patch are the sha256 of the spec and the hand-in; Base is the
	// commit checked against.
	Spec   string `json:"spec"`
	Patch  string `json:"patch"`
	Base   string `json:"base"`
	Passed bool   `json:"passed"`
	// Tests are the ones that passed the first time and not now, or that skip
	// only with the hand-in, and Detail says why the gate failed.
	Tests  []TestResult `json:"tests,omitempty"`
	Detail string       `json:"detail,omitempty"`
}

// Rerun runs only the rerun gate, for a runner that keeps the hand-in's
// second run away from its first. Code that ran once can leave a process
// behind, or a changed build cache, that has a say in what comes after it.
// So the sandbox runs Check with RerunApart in one sandbox and, once that
// verdict passed, Rerun in a fresh one, with the tests that skipped in the
// first. It runs no other gate, so call it only for a hand-in whose verdict
// passed them, and add its report to that verdict with AddRerun.
func (c Checker) Rerun(ctx context.Context, in Input, skipped []PackageTests) (*RerunReport, error) {
	var report *RerunReport
	err := c.apart(ctx, in, func(c Checker, r Resolved, tmp string, genv goEnvVars, locked [][]byte) error {
		var err error
		report, err = c.secondRun(ctx, in, skipped, r.Base, r.Patch, tmp, genv, locked)
		return err
	})
	return report, err
}

// apart sets up a run of a hand-in's tests in a place of its own, for the
// gates that Check can leave to one. run gets the checker to do it with.
func (c Checker) apart(ctx context.Context, in Input, run func(c Checker, r Resolved, tmp string, genv goEnvVars, locked [][]byte) error) error {
	locked, _, err := in.Spec.lockedFiles()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	r, err := c.Resolve(ctx, in)
	if err != nil {
		return err
	}
	c, genv, err := c.forSpec(in.Spec).goFor(ctx, firstOf(in.Repo, "."), r.Base, tmp)
	if err != nil {
		return err
	}
	return run(c, r, tmp, genv, locked)
}

// AddRerun adds the report of a second run apart from the other gates
// (Rerun) to the verdict of those gates, as Check would have. The report has
// to be for the same hand-in, spec and base as the verdict, and the verdict
// has to have passed.
func (v *Verdict) AddRerun(r *RerunReport) error {
	switch {
	case r == nil:
		return errors.New("no report of a second run")
	case v.has(GateRerun):
		return errors.New("the verdict's tests ran a second time already")
	case !v.Passed:
		return errors.New("the hand-in failed a gate, so its tests don't run a second time")
	case r.Task != v.Task || r.Problem != v.Problem || r.Spec != v.Spec.SHA256 || r.Patch != v.Patch.SHA256 || r.Base != v.Base:
		return errors.New("the report is for another check")
	case r.Passed != (r.Detail == "") || r.Passed && len(r.Tests) > 0:
		return errors.New("the report doesn't say why it failed, or why it didn't")
	}
	v.setRerun(r)
	return nil
}

// OthersFailed reports whether tests besides spec's must-pass ones are all that a hand-in
// failed when its tests ran again. That may be luck, as in a verdict (Verdict.OthersFailed),
// so whoever runs the check runs them once more, and has AddRerunAgain look at both reports.
func (r *RerunReport) OthersFailed(spec Loaded) bool {
	musts := map[string]bool{}
	for _, m := range spec.Spec.Tests.MustPass {
		for _, name := range m.Tests {
			musts[relPackage("", importPath("", m.Package))+" "+name] = true
		}
	}
	return r != nil && !r.Passed && len(r.Tests) > 0 && !slices.ContainsFunc(r.Tests, func(t TestResult) bool {
		return t.Result != "fail" || musts[t.Package+" "+t.Test]
	})
}

// AddRerunAgain adds the report of one more run of a hand-in's tests as AddRerun does, after
// only tests besides the must-pass ones had failed in first. If they passed now, the verdict
// says which did.
func (v *Verdict) AddRerunAgain(first, r *RerunReport) error {
	if err := v.AddRerun(r); err != nil {
		return err
	}
	if v.Passed {
		v.byLuck(GateRerun, first.Tests)
	}
	return nil
}

func (v *Verdict) setRerun(r *RerunReport) {
	v.Rerun = r.Tests
	v.add(Gate{Name: GateRerun, Passed: r.Passed, Detail: r.Detail})
}

// secondRun runs the spec's tests a second time, in a fresh checkout, with
// each made to fail as its last step (marks). A test that passed the first
// time now has to fail, and say that it had passed until then. One that
// skipped, which skipped names, has to skip without the hand-in too. That is
// looked at first, before any of the hand-in's code runs here.
func (c Checker) secondRun(ctx context.Context, in Input, skipped []PackageTests, base string, patch []byte, tmp string, genv goEnvVars, locked [][]byte) (*RerunReport, error) {
	newly, err := c.newlySkipped(ctx, in, skipped, base, tmp, genv)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(tmp, "rerun")
	work, done, err := c.checkoutAgain(ctx, in.Spec, firstOf(in.Repo, "."), base, patch, dir, genv, testPackages(in.Spec), locked)
	if err != nil {
		return nil, err
	}
	defer done()
	o, err := c.goTest(ctx, in.Spec, work, dir, genv, newMarks())
	if err != nil {
		return nil, err
	}
	wrong, detail, err := o.differs(o.allTests(in.Spec), skipped, newly)
	if err != nil {
		return nil, err
	}
	return &RerunReport{Task: in.Spec.Metadata.Name, Problem: in.Spec.Spec.Problem, Spec: in.Spec.SHA256, Patch: patchSHA(patch), Base: base,
		Passed: detail == "", Tests: wrong, Detail: detail}, nil
}

// judgeRest adds the gates that a fake's verdict still lacks once it got past the
// must-pass tests by themselves. o is a run of all tests that made each fail as
// its last step.
//
// First comes what a must-pass test makes of the fake now, and didn't before: then
// those catch it by luck, or only in company, and what the other tests do has no
// say. A result that no test gave comes first too. Then come the other tests, and
// last a must-pass test that didn't get to its end, for which none of those is to
// blame, and the tests that skip only with the fake.
func (c Checker) judgeRest(ctx context.Context, in Input, v *Verdict, o outcome, tmp string, genv goEnvVars) error {
	musts, first := o.mustTests(in.Spec), map[string][]string{}
	for ip, names := range o.allTests(in.Spec) {
		for _, name := range names {
			result, _ := o.result(o.run.pkgs[ip], name)
			ended := result == "fail" || result == "skip" || result == "build-failed"
			if result == resultForged || ended && slices.Contains(musts[ip], name) {
				first[ip] = append(first[ip], name)
			}
		}
	}
	wrong, detail, err := o.differs(first, nil, nil)
	if err != nil {
		return err
	}
	if detail == "" {
		o.judgeOthers(in.Spec, v)
		if !v.Passed {
			return nil
		}
		newly, err := c.newlySkipped(ctx, in, v.Skipped, v.Base, tmp, genv)
		if err != nil {
			return err
		}
		if wrong, detail, err = o.differs(musts, nil, newly); err != nil {
			return err
		}
	}
	v.setRerun(&RerunReport{Passed: detail == "", Tests: wrong, Detail: detail})
	return nil
}

// newlySkipped are those of the tests that skipped with the hand-in, which
// skipped names, that run on the base. The hand-in can't change a test, but
// what its code does can have one skip: it could set the flag for short mode,
// say. A locked test isn't one of them: the base may not have it, or another
// version of it.
func (c Checker) newlySkipped(ctx context.Context, in Input, skipped []PackageTests, base, tmp string, genv goEnvVars) ([]TestResult, error) {
	if skipped = notAmong(skipped, in.SkipAnyway); len(skipped) == 0 {
		return nil, nil
	}
	dir := filepath.Join(tmp, "without")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	work, done, err := c.checkout(ctx, firstOf(in.Repo, "."), base, dir)
	if err != nil {
		return nil, err
	}
	defer done()
	env, err := c.testEnv(genv, dir)
	if err != nil {
		return nil, err
	}
	mod, err := c.moduleAt(work)
	if err != nil {
		return nil, err
	}
	// Which packages and tests to run comes from the base. The names of those
	// that skipped may come from where the hand-in's code ran.
	declared, locked := declaredTests(c.testFiles(ctx, work, env, testPackages(in.Spec))), in.Spec.lockedTests()
	var look []TestResult
	var pkgs, tops []string
	for _, ip := range slices.Sorted(maps.Keys(declared)) {
		rel := relPackage(mod, ip)
		for _, s := range skipped {
			if s.Package != rel {
				continue
			}
			for _, name := range s.Tests {
				top, _, _ := strings.Cut(name, "/")
				if locked[rel+" "+top] || !slices.Contains(declared[ip], top) {
					continue
				}
				look = append(look, TestResult{Package: rel, Test: name, Result: resultNewlySkipped})
				if !slices.Contains(pkgs, ip) {
					pkgs = append(pkgs, ip)
				}
				if !slices.Contains(tops, top) {
					tops = append(tops, top)
				}
			}
		}
	}
	if len(look) == 0 {
		return nil, nil
	}
	o, err := c.runTests(ctx, work, dir, genv, testsToRun{pkgs: pkgs, timeout: in.Spec.Timeout, only: tops})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(look, func(r TestResult) bool {
		result, _ := resultOf(o.run.pkgs[importPath(mod, r.Package)], r.Test)
		return result != "pass" && result != "fail"
	}), nil
}

// notAmong are those of tests that known doesn't have.
func notAmong(tests, known []PackageTests) []PackageTests {
	has := map[string]bool{}
	for _, k := range known {
		for _, name := range k.Tests {
			has[k.Package+" "+name] = true
		}
	}
	var out []PackageTests
	for _, t := range tests {
		names := slices.DeleteFunc(slices.Clone(t.Tests), func(name string) bool { return has[t.Package+" "+name] })
		if len(names) > 0 {
			out = append(out, PackageTests{Package: t.Package, Tests: names})
		}
	}
	return out
}

// topTests are the top-level tests among these, each once. A subtest runs with
// the test that it is in.
func topTests(tests []PackageTests) []string {
	var out []string
	for _, t := range tests {
		for _, name := range t.Tests {
			if top, _, _ := strings.Cut(name, "/"); !slices.Contains(out, top) {
				out = append(out, top)
			}
		}
	}
	return out
}

// onlyTests is go test's -run pattern for these top-level tests, with all
// their subtests.
func onlyTests(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// checkoutAgain makes a second checkout of base, in dir, with the hand-in
// applied and the locked tests copied in: what the first one was before any
// of the hand-in's code ran there, and could have changed it. The packages
// to test have to load in it, as they did in the first. done removes it.
func (c Checker) checkoutAgain(ctx context.Context, spec Loaded, repo, base string, patch []byte, dir string, genv goEnvVars,
	pkgs []string, locked [][]byte,
) (work string, done func(), err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", nil, err
	}
	work, remove, err := c.checkout(ctx, repo, base, dir)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if err != nil {
			remove()
		}
	}()
	if _, err := c.baseLoads(ctx, work, dir, genv, pkgs); err != nil {
		return "", nil, err
	}
	if _, err := c.git(ctx, work, patch, "apply", "--index", "--whitespace=nowarn", "-"); err != nil {
		return "", nil, fmt.Errorf("the hand-in applied once but not again: %w", err)
	}
	if err := writeLocked(work, spec, locked); err != nil {
		return "", nil, err
	}
	return work, remove, nil
}

// differs lists those of tests, by import path, that a hand-in passed the first
// time and not the second, and those that newly skip with it, with why. o is the
// second run, so each of tests had to get to its last step without a failure, and
// without a skip unless skipped, from the first run, names it. When go ran no
// package, or no longer builds one of theirs, that is an error: the hand-in is the
// same that built the first time. A test that the binary crashed in comes first.
func (o outcome) differs(tests map[string][]string, skipped []PackageTests, newly []TestResult) (wrong []TestResult, detail string, err error) {
	if len(o.run.pkgs) == 0 {
		return nil, "", fmt.Errorf("%s ran no package the second time: %s", o.runner(), strings.TrimSpace(o.stderr))
	}
	before := map[string]bool{} // skipped the first time
	for _, s := range skipped {
		for _, name := range s.Tests {
			before[s.Package+" "+name] = true
		}
	}
	named := map[string][]string{} // by result
	var crashed []TestResult
	var crash string
	add := func(r TestResult, t *testRun) {
		if t != nil && r.Result != resultForged {
			r.Elapsed, r.Output = t.elapsed, t.output.String()
		}
		named[r.Result] = append(named[r.Result], r.Package+" "+r.Test)
		if r.Result == "missing" && t != nil && t.output.why() != "" {
			// Whoever reads the first few has to see this one: the others only waited.
			crashed = append(crashed, r)
			return
		}
		wrong = append(wrong, r)
	}
	for _, r := range newly {
		// Whatever it does this time, it skipped the first time.
		add(r, testOf(o.run.pkgs[importPath(o.mod, r.Package)], r.Test))
	}
	said := slices.Clone(named[resultNewlySkipped])
	for _, ip := range slices.Sorted(maps.Keys(tests)) {
		p, rel := o.run.pkgs[ip], relPackage(o.mod, ip)
		if p != nil && p.failedBuild != "" {
			return nil, "", fmt.Errorf("%s built the first time but not the second%s", rel, o.run.buildOutput(p))
		}
		for _, name := range tests[ip] {
			result, t := o.result(p, name)
			if result == "missing" && p != nil {
				crash = firstOf(crash, p.crash())
			}
			if result != "pass" && (result != "skip" || !before[rel+" "+name]) && !slices.Contains(said, rel+" "+name) {
				add(TestResult{Package: rel, Test: name, Result: result}, t)
			}
		}
	}
	var why []string
	for _, x := range []struct{ result, text string }{
		{resultForged, "these tests reported a pass or a skip although the checker had made them fail, so the hand-in's code writes test results of its own"},
		{resultNewlySkipped, "skip with the hand-in, though they run without it"},
		{"fail", "failed when run again, though not the first time"},
		{"skip", "skipped when run again, though not the first time"},
		{"timeout", fmt.Sprintf("didn't finish within the %s timeout when run again", o.timeout)},
		{"missing", "reported no result when run again, though they did the first time"},
	} {
		if len(named[x.result]) > 0 {
			why = append(why, x.text+": "+listSome(named[x.result], maxNoted))
		}
	}
	if crash != "" {
		why = append(why, o.program()+" crashed: "+crash)
	}
	if o.killedAfter > 0 {
		why = append(why, fmt.Sprintf("%s didn't finish within %s when run again, and was stopped", o.runner(), o.killedAfter))
	}
	return append(crashed, wrong...), strings.Join(why, "; "), nil
}
