package problems

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// HoldoutKind is the kind of a holdout's file.
const HoldoutKind = "ProblemTaskHoldout"

// holdoutFailed is the holdout gate's detail when a hidden test didn't
// pass. It names nothing more: which tests ran and what they printed are
// only in the holdout report.
const holdoutFailed = "a hidden test didn't pass"

// Holdout is a task's hidden tests: test files the contributors who hand
// in never see, and the tests to run from them. It lives outside the
// repository, and the task's spec pins it by the sha256 of its file, so
// the person who locks the spec locks its holdout too.
type Holdout struct {
	v1alpha1.TypeMeta `json:",inline"`
	Metadata          v1alpha1.ObjectMeta `json:"metadata"`
	Spec              HoldoutSpec         `json:"spec"`
}

// HoldoutSpec is the body of a holdout.
type HoldoutSpec struct {
	// Files are the hidden test files, copied into a checkout after the
	// locked tests. Each has to be a path no hand-in may change, such as a
	// _test.go file, so a hand-in can't have put anything there.
	Files []LockedFile `json:"files"`
	// Tests are the hidden tests that must pass.
	Tests []PackageTests `json:"tests"`
}

// HoldoutError is a holdout that can't be used: its file doesn't load, it
// doesn't fit the spec, or a hidden test isn't what it pins. It is an
// ErrSpec too. What it says can name the hidden tests, so it is for the
// holdout's writers, never for a contributor whose hand-in it was to judge.
type HoldoutError struct{ Err error }

func (e *HoldoutError) Error() string { return e.Err.Error() }
func (e *HoldoutError) Unwrap() error { return e.Err }

func holdoutError(format string, args ...any) error {
	return &HoldoutError{Err: fmt.Errorf(format, args...)}
}

// LoadedHoldout is a holdout read from a file and validated.
type LoadedHoldout struct {
	Holdout
	// File is the holdout's file as given; Dir is where its sources live.
	File, Dir string
	// SHA256 is the hex sha256 of the file: what a spec pins.
	SHA256 string
}

// HoldoutDigest is what a verdict says about the spec's holdout: whether
// the check ran its hidden tests, and whether they passed. A check runs
// them only when it has the holdout and every other gate passed.
type HoldoutDigest struct {
	SHA256 string `json:"sha256"`
	Ran    bool   `json:"ran"`
	Passed bool   `json:"passed,omitempty"`
}

// HoldoutReport is what a check found with a task's hidden tests. It goes
// to the problem's owner and lockers, never to the contributor: anyone who
// saw it could write a hand-in that passes those tests and nothing else.
type HoldoutReport struct {
	Task    string `json:"task"`
	Problem string `json:"problem,omitempty"`
	// Holdout, Spec and Patch are the sha256 of the holdout's file, the
	// spec and the hand-in; Base is the commit checked against.
	Holdout string `json:"holdout"`
	Spec    string `json:"spec"`
	Patch   string `json:"patch"`
	Base    string `json:"base"`
	Passed  bool   `json:"passed"`
	// Tests are the hidden tests' results.
	Tests []TestResult `json:"tests"`
	// Detail says what went wrong beyond single tests: a package that
	// didn't build, or a run that ran out of time.
	Detail string `json:"detail,omitempty"`
}

// HoldoutReport is the report of the hidden tests the check ran, or nil
// when it ran none. It is never part of the verdict's JSON.
func (v *Verdict) HoldoutReport() *HoldoutReport { return v.hidden }

// LoadHoldout reads and validates a holdout. Unknown fields are errors.
func LoadHoldout(file string) (LoadedHoldout, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return LoadedHoldout{}, err
	}
	return ParseHoldout(file, b)
}

// ParseHoldout validates a holdout read from elsewhere; file names it and
// places its sources.
func ParseHoldout(file string, b []byte) (LoadedHoldout, error) {
	var h Holdout
	if err := yaml.UnmarshalStrict(b, &h); err != nil {
		return LoadedHoldout{}, holdoutError("%w %s: %w", ErrSpec, file, err)
	}
	sum := sha256.Sum256(b)
	l := LoadedHoldout{Holdout: h, File: file, Dir: filepath.Dir(file), SHA256: hex.EncodeToString(sum[:])}
	if err := l.validate(); err != nil {
		return LoadedHoldout{}, holdoutError("%w %s: %w", ErrSpec, file, err)
	}
	return l, nil
}

func (h *LoadedHoldout) validate() error {
	if h.APIVersion != APIVersion || h.Kind != HoldoutKind {
		return fmt.Errorf("want apiVersion %s and kind %s, have %q and %q", APIVersion, HoldoutKind, h.APIVersion, h.Kind)
	}
	if n := h.Metadata.Name; len(n) > 63 || !nameRE.MatchString(n) {
		return fmt.Errorf("metadata.name %q must be the task's name: lowercase letters, digits and dashes", n)
	}
	if len(h.Spec.Files) == 0 {
		return errors.New("spec.files is empty, so the hidden tests would be ones contributors can see")
	}
	seen := map[string]bool{}
	for i, f := range h.Spec.Files {
		if err := checkRepoPath(f.Path); err != nil {
			return fmt.Errorf("spec.files[%d].path: %w", i, err)
		}
		if seen[f.Path] {
			return fmt.Errorf("spec.files[%d].path %s is listed twice", i, f.Path)
		}
		seen[f.Path] = true
		if err := checkRepoPath(f.Source); err != nil {
			return fmt.Errorf("spec.files[%d].source: %w", i, err)
		}
		if !hexRE.MatchString(f.SHA256) {
			return fmt.Errorf("spec.files[%d].sha256 must be 64 lowercase hex digits", i)
		}
	}
	if len(h.Spec.Tests) == 0 {
		return errors.New("spec.tests is empty, so no hidden test would have to pass")
	}
	for i, m := range h.Spec.Tests {
		if err := checkPackage(m.Package, false); err != nil {
			return fmt.Errorf("spec.tests[%d].package: %w", i, err)
		}
		if len(m.Tests) == 0 {
			return fmt.Errorf("spec.tests[%d] names no tests", i)
		}
		for _, n := range m.Tests {
			if !testRE.MatchString(n) {
				return fmt.Errorf("spec.tests[%d]: %q is not a test name", i, n)
			}
		}
	}
	return nil
}

// CheckHoldout checks what a check does before it runs anything with the
// holdout: that the spec pins it, that it is for the spec's task and puts
// its files only where no hand-in may write, and that its hidden tests are
// the ones it pins. Its errors are HoldoutErrors.
func (l Loaded) CheckHoldout(h LoadedHoldout) error {
	if err := l.holds(h); err != nil {
		return err
	}
	_, err := h.files()
	return err
}

// holds checks that the spec pins this holdout, which is for its task and
// puts its files only where no hand-in may write.
func (l Loaded) holds(h LoadedHoldout) error {
	switch pin := l.Spec.Tests.Holdout; {
	case pin == "":
		return holdoutError("%w %s: the spec pins no holdout, so it can't be checked with %s", ErrSpec, l.File, h.File)
	case pin != h.SHA256:
		return holdoutError("%w %s: the spec pins holdout %.12s, not %s (%.12s)", ErrSpec, l.File, pin, h.File, h.SHA256)
	case h.Metadata.Name != l.Metadata.Name:
		return holdoutError("%w %s: holdout %s is for task %s, not %s", ErrSpec, l.File, h.File, h.Metadata.Name, l.Metadata.Name)
	}
	locked := map[string]bool{}
	for _, f := range l.Spec.Tests.Files {
		locked[f.Path] = true
	}
	for _, f := range h.Spec.Files {
		if locked[f.Path] {
			return holdoutError("%w %s: holdout file %s is a locked test's path too", ErrSpec, h.File, f.Path)
		}
		if !l.Protected(f.Path) {
			return holdoutError("%w %s: holdout file %s is a path a hand-in may change: make it a _test.go file or test data", ErrSpec, h.File, f.Path)
		}
	}
	return nil
}

// files reads the holdout's files and checks each against its pinned hash.
func (h LoadedHoldout) files() ([][]byte, error) {
	var bodies [][]byte
	for _, f := range h.Spec.Files {
		b, err := os.ReadFile(filepath.Join(h.Dir, filepath.FromSlash(f.Source)))
		if err != nil {
			return nil, holdoutError("%w %s: hidden test: %w", ErrSpec, h.File, err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != f.SHA256 {
			return nil, holdoutError("%w %s: hidden test %s has sha256 %s, but the holdout pins %s", ErrSpec, h.File, f.Source, got, f.SHA256)
		}
		bodies = append(bodies, b)
	}
	return bodies, nil
}

// packages are the packages the hidden tests are in, once each.
func (h LoadedHoldout) packages() []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range h.Spec.Tests {
		if !seen[m.Package] {
			seen[m.Package] = true
			out = append(out, m.Package)
		}
	}
	return out
}

// runPattern is go test's -run pattern for the hidden tests' top-level
// names; a subtest runs with its parent.
func (h LoadedHoldout) runPattern() string {
	var names []string
	seen := map[string]bool{}
	for _, m := range h.Spec.Tests {
		for _, n := range m.Tests {
			top, _, _ := strings.Cut(n, "/")
			if !seen[top] {
				seen[top] = true
				names = append(names, regexp.QuoteMeta(top))
			}
		}
	}
	return "^(" + strings.Join(names, "|") + ")$"
}

// Holdout runs only the hidden tests, for a runner that keeps the holdout
// away from the hand-in's first run: the sandbox runs Check without the
// holdout in one sandbox and, once that verdict passed, Holdout in a fresh
// one, so the hand-in's code never runs where the hidden tests are until
// they are what it is tested with. It checks out the base, applies the
// hand-in, copies in the locked and hidden tests and runs the hidden ones,
// as Check does after the other gates. It runs no other gate, so call it
// only for a hand-in whose verdict passed them, and add its report to that
// verdict with AddHoldout.
func (c Checker) Holdout(ctx context.Context, in Input) (*HoldoutReport, error) {
	if in.Holdout == nil {
		return nil, errors.New("no holdout to run")
	}
	if err := in.Spec.holds(*in.Holdout); err != nil {
		return nil, err
	}
	locked, _, err := in.Spec.lockedFiles()
	if err != nil {
		return nil, err
	}
	hidden, err := in.Holdout.files()
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-holdout-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	genv, err := c.goEnv(ctx, tmp)
	if err != nil {
		return nil, err
	}
	r, err := c.Resolve(ctx, in)
	if err != nil {
		return nil, err
	}
	return c.hiddenRun(ctx, in, firstOf(in.Repo, "."), r.Base, r.Patch, tmp, genv, locked, hidden)
}

// AddHoldout adds the report of hidden tests that ran apart from the other
// gates (Holdout) to the verdict of those gates, as Check would have: the
// verdict then says whether the hidden tests passed, and HoldoutReport
// returns the report. The report has to be for the same hand-in, spec,
// base and holdout as the verdict, and the verdict has to have passed.
func (v *Verdict) AddHoldout(r *HoldoutReport) error {
	switch {
	case r == nil:
		return errors.New("no holdout report")
	case v.Holdout == nil:
		return errors.New("the verdict's spec pins no holdout")
	case v.Holdout.Ran:
		return errors.New("the verdict's hidden tests ran already")
	case !v.Passed:
		return errors.New("the hand-in failed a gate, so its hidden tests mustn't run")
	case r.Holdout != v.Holdout.SHA256:
		return fmt.Errorf("the report is for holdout %.12s, not %.12s", r.Holdout, v.Holdout.SHA256)
	case r.Task != v.Task || r.Problem != v.Problem || r.Spec != v.Spec.SHA256 || r.Patch != v.Patch.SHA256 || r.Base != v.Base:
		return errors.New("the report is for another check")
	case r.Passed && !allPassed(r.Tests):
		return errors.New("the report says passed, but not every hidden test did")
	}
	v.setHoldout(r)
	return nil
}

func allPassed(tests []TestResult) bool {
	for _, t := range tests {
		if t.Result != "pass" {
			return false
		}
	}
	return len(tests) > 0
}

// runHoldout runs the hidden tests after Check's other gates passed, and
// adds what they found to the verdict.
func (c Checker) runHoldout(ctx context.Context, in Input, v *Verdict, repo string, patch []byte, tmp string,
	genv goEnvVars, locked, hidden [][]byte,
) error {
	r, err := c.hiddenRun(ctx, in, repo, v.Base, patch, tmp, genv, locked, hidden)
	if err != nil {
		return err
	}
	v.setHoldout(r)
	return nil
}

// hiddenRun runs the hidden tests in a fresh checkout of base, with the
// hand-in applied and the locked tests and hidden tests copied in. It
// doesn't reuse the first checkout: the hand-in's code has run there and
// could have changed it.
func (c Checker) hiddenRun(ctx context.Context, in Input, repo, base string, patch []byte, tmp string,
	genv goEnvVars, locked, hidden [][]byte,
) (*HoldoutReport, error) {
	h := *in.Holdout
	htmp := filepath.Join(tmp, "holdout")
	if err := os.Mkdir(htmp, 0o700); err != nil {
		return nil, err
	}
	work := filepath.Join(htmp, "work")
	done, err := c.checkoutAt(ctx, repo, base, work)
	if err != nil {
		return nil, err
	}
	defer done()
	if _, err := c.baseLoads(ctx, work, htmp, genv, h.packages()); err != nil {
		return nil, err
	}
	if _, err := c.git(ctx, work, patch, "apply", "--index", "--whitespace=nowarn", "-"); err != nil {
		return nil, fmt.Errorf("the hand-in applied once but not again: %w", err)
	}
	if err := writeLocked(work, in.Spec, locked); err != nil {
		return nil, err
	}
	for i, f := range h.Spec.Files {
		if err := writeInside(work, f.Path, hidden[i]); err != nil {
			return nil, fmt.Errorf("hidden test %s: %w", f.Path, err)
		}
	}
	paths := in.Spec.lockedPaths()
	for _, f := range h.Spec.Files {
		paths = append(paths, f.Path)
	}
	before, err := c.readTree(ctx, work, paths...)
	if err != nil {
		return nil, err
	}
	o, err := c.runTests(ctx, work, htmp, genv, h.packages(), in.Spec.Timeout, h.runPattern(), false)
	if err != nil {
		return nil, err
	}
	r := &HoldoutReport{Task: in.Spec.Metadata.Name, Problem: in.Spec.Spec.Problem, Holdout: h.SHA256,
		Spec: in.Spec.SHA256, Patch: patchSHA(patch), Base: base, Passed: true}
	var why []string
	noted := map[string]bool{}
	for _, m := range h.Spec.Tests {
		p := o.run.pkgs[importPath(o.mod, m.Package)]
		for _, name := range m.Tests {
			res := TestResult{Package: m.Package, Test: name}
			var t *testRun
			res.Result, t = resultOf(p, name)
			if t != nil && t.result != "" {
				res.Elapsed = t.elapsed
			}
			if res.Result != "pass" {
				r.Passed = false
				if t != nil {
					res.Output = t.output.String()
				}
			}
			r.Tests = append(r.Tests, res)
		}
		if noted[m.Package] {
			continue
		}
		noted[m.Package] = true
		switch {
		case p == nil && len(o.run.pkgs) > 0: // no package at all is said once, below
			why = append(why, m.Package+" never ran")
		case p == nil:
		case p.failedBuild != "":
			if b := o.run.builds[p.failedBuild]; b != nil {
				why = append(why, fmt.Sprintf("%s didn't build: %s", m.Package, strings.TrimSpace(b.String())))
			}
		case p.timedOut:
			why = append(why, fmt.Sprintf("%s hit the %s timeout", m.Package, o.timeout))
		}
	}
	if len(o.run.pkgs) == 0 { // every hidden test is missing, so r.Passed is false already
		why = append(why, "go test ran no package: "+strings.TrimSpace(o.stderr))
	}
	if o.killedAfter > 0 {
		r.Passed = false
		why = append(why, fmt.Sprintf("go test didn't finish within %s and was stopped", o.killedAfter))
	}
	if changed := before.changed(work); len(changed) > 0 {
		r.Passed = false
		why = append(why, "the run changed "+listSome(changed, maxNoted))
	}
	r.Detail = strings.Join(why, "; ")
	return r, nil
}

// setHoldout records a hidden run's report on the verdict: the report for
// HoldoutReport, and for everyone else only whether it passed.
func (v *Verdict) setHoldout(r *HoldoutReport) {
	v.hidden = r
	v.Holdout.Ran, v.Holdout.Passed = true, r.Passed
	g := Gate{Name: GateHoldout, Passed: r.Passed}
	if !r.Passed {
		g.Detail = holdoutFailed
	}
	v.add(g)
}
