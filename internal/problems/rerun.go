package problems

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// resultForged is the result of a test that the checker made fail, and that
// reported a pass or a skip: the hand-in's code wrote it.
const resultForged = "forged"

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
	// Tests are the ones that passed the first time and not now, and Detail
	// says why the gate failed.
	Tests  []TestResult `json:"tests,omitempty"`
	Detail string       `json:"detail,omitempty"`
}

// Rerun runs only the rerun gate, for a runner that keeps the hand-in's
// second run away from its first. Code that ran once can leave a process
// behind, or a changed build cache, that has a say in what comes after it.
// So the sandbox runs Check with RerunApart in one sandbox and, once that
// verdict passed, Rerun in a fresh one. It runs no other gate, so call it
// only for a hand-in whose verdict passed them, and add its report to that
// verdict with AddRerun.
func (c Checker) Rerun(ctx context.Context, in Input) (*RerunReport, error) {
	var report *RerunReport
	err := c.apart(ctx, in, func(r Resolved, tmp string, genv goEnvVars, locked [][]byte) error {
		var err error
		report, err = c.secondRun(ctx, in, r.Base, r.Patch, tmp, genv, locked)
		return err
	})
	return report, err
}

// apart sets up a run of a hand-in's tests in a place of its own, for the
// gates that Check can leave to one.
func (c Checker) apart(ctx context.Context, in Input, run func(r Resolved, tmp string, genv goEnvVars, locked [][]byte) error) error {
	locked, _, err := in.Spec.lockedFiles()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-check-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	genv, err := c.goEnv(ctx, tmp)
	if err != nil {
		return err
	}
	r, err := c.Resolve(ctx, in)
	if err != nil {
		return err
	}
	return run(r, tmp, genv, locked)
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

func (v *Verdict) setRerun(r *RerunReport) {
	v.Rerun = r.Tests
	v.add(Gate{Name: GateRerun, Passed: r.Passed, Detail: r.Detail})
}

// secondRun runs the spec's tests a second time, in a fresh checkout, with
// each made to fail as its last step (marks). A test that passed the first
// time now has to fail, and say that it had passed until then.
func (c Checker) secondRun(ctx context.Context, in Input, base string, patch []byte, tmp string, genv goEnvVars, locked [][]byte) (*RerunReport, error) {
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
	wrong, detail, err := o.differs(in.Spec)
	if err != nil {
		return nil, err
	}
	return &RerunReport{Task: in.Spec.Metadata.Name, Problem: in.Spec.Spec.Problem, Spec: in.Spec.SHA256, Patch: patchSHA(patch), Base: base,
		Passed: detail == "", Tests: wrong, Detail: detail}, nil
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

// differs lists the tests that a hand-in passed the first time and not the
// second, with why. o is the second run, so each test the packages declare
// had to get to its last step without a failure, and each must-pass one
// without a skip. When go ran no package, or no longer builds one, that is an
// error: the hand-in is the same that built the first time.
func (o outcome) differs(spec Loaded) (wrong []TestResult, detail string, err error) {
	if len(o.run.pkgs) == 0 {
		return nil, "", fmt.Errorf("go test ran no package the second time: %s", strings.TrimSpace(o.stderr))
	}
	tests, must := map[string][]string{}, map[string]bool{}
	for _, m := range spec.Spec.Tests.MustPass {
		ip := importPath(o.mod, m.Package)
		for _, name := range m.Tests {
			tests[ip], must[ip+" "+name] = append(tests[ip], name), true
		}
	}
	for ip, names := range o.declared {
		for _, name := range names {
			if !must[ip+" "+name] {
				tests[ip] = append(tests[ip], name)
			}
		}
	}
	named := map[string][]string{} // by result
	for _, ip := range slices.Sorted(maps.Keys(tests)) {
		p, rel := o.run.pkgs[ip], relPackage(o.mod, ip)
		if p != nil && p.failedBuild != "" {
			return nil, "", fmt.Errorf("%s built the first time but not the second%s", rel, o.run.buildOutput(p))
		}
		for _, name := range tests[ip] {
			result, t := o.result(p, name)
			if result == "pass" || (result == "skip" && !must[ip+" "+name]) {
				continue
			}
			r := TestResult{Package: rel, Test: name, Result: result}
			if t != nil && result != resultForged {
				r.Elapsed, r.Output = t.elapsed, t.output.String()
			}
			wrong = append(wrong, r)
			named[result] = append(named[result], rel+" "+name)
		}
	}
	var why []string
	for _, x := range []struct{ result, text string }{
		{resultForged, "these tests reported a pass or a skip although the checker had made them fail, so the hand-in's code writes test results of its own"},
		{"fail", "failed when run again, though not the first time"},
		{"skip", "skipped when run again, though not the first time"},
		{"timeout", fmt.Sprintf("didn't finish within the %s timeout when run again", o.timeout)},
		{"missing", "reported no result when run again, though they did the first time"},
	} {
		if len(named[x.result]) > 0 {
			why = append(why, x.text+": "+listSome(named[x.result], maxNoted))
		}
	}
	if o.killedAfter > 0 {
		why = append(why, fmt.Sprintf("go test didn't finish within %s when run again, and was stopped", o.killedAfter))
	}
	return wrong, strings.Join(why, "; "), nil
}
