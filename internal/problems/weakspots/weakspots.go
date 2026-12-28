// Package weakspots finds what the tests of a shared problem's task leave
// open, before anyone attacks them (docs/problems.md, issue #658). It starts
// from a right fix, which whoever writes the tests has at hand anyway, and
// says what the tests never vary in the code that the fix touches, and which
// small mistakes in and around it they don't notice. A wrong fix that gets
// past the tests uses either one or the other.
//
// It runs on the writer's machine, and the fix stays there: a contributor
// who saw it would have the task done.
package weakspots

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// Finder looks for weak spots with the host's git and go.
type Finder struct {
	problems.Checker
	// Progress, if set, is told what a step that takes a while is on.
	Progress func(string)
}

// Input is a task's spec and right fixes for it.
type Input struct {
	Spec problems.Loaded
	// Repo is the git repository, "." by default, and Base the commit that
	// the fixes are for: the spec's base by default, then HEAD.
	Repo, Base string
	// Fixes are right fixes, as git diffs. The tests have to accept each of
	// them, and the first is the one to look at the tests with.
	Fixes []Fix
	// Mistakes has small mistakes made in the code around the fix. The tests
	// then run code that does something else than it should on this machine.
	Mistakes bool
}

// Fix is a right fix.
type Fix struct {
	Name  string
	Patch []byte
}

// Report is what the tests of a task leave open.
type Report struct {
	Task    string `json:"task"`
	Problem string `json:"problem,omitempty"`
	// Spec is the sha256 of the spec, and Base the commit it was tried on.
	Spec string `json:"spec"`
	Base string `json:"base"`
	// Fixes says whether the tests accept each right fix. Unless they accept
	// all, there is nothing else in the report.
	Fixes []FixCheck `json:"fixes"`
	// Coverage is how much of the first fix the tests run, and NotRun the
	// code in it that they don't.
	Coverage *problems.Coverage `json:"coverage,omitempty"`
	NotRun   []problems.Place   `json:"notRun,omitempty"`
	// Same is what the agreed tests never vary, the most telling first.
	Same []Same `json:"same,omitempty"`
	// Mistakes are those that no test notices, the nearest to the fix first.
	Mistakes []Mistake `json:"mistakes,omitempty"`
	// Tried is how many mistakes were made in all.
	Tried int `json:"tried,omitempty"`
	// Skipped is how many tests couldn't notice any since they skip here, as
	// without a database, and Failing names those that couldn't since they
	// fail here without a mistake too: a test, or a package that ends early.
	Skipped int      `json:"skipped,omitempty"`
	Failing []string `json:"failing,omitempty"`
}

// FixCheck is what the checker says about a right fix.
type FixCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	// Gate is the first one that it failed, and Detail why.
	Gate   string `json:"gate,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Accepted reports whether the tests accept every right fix.
func (r *Report) Accepted() bool {
	return !slices.ContainsFunc(r.Fixes, func(f FixCheck) bool { return !f.Passed })
}

// Find looks for the weak spots of a task's tests. An error means that it
// couldn't look. Tests that refuse a right fix are a finding, in the report.
func (f Finder) Find(ctx context.Context, in Input) (*Report, error) {
	if in.Spec.IsNode() {
		return nil, errors.New("weak-spots looks at Go code only, and the tests of this spec run in Node")
	}
	if len(in.Fixes) == 0 {
		return nil, errors.New("there is no right fix to look at the tests with")
	}
	r := &Report{Task: in.Spec.Metadata.Name, Problem: in.Spec.Spec.Problem, Spec: in.Spec.SHA256}
	for i, fix := range in.Fixes {
		f.say("checking " + fix.Name)
		v, err := f.Check(ctx, problems.Input{Spec: in.Spec, Repo: in.Repo, Base: in.Base, Patch: fix.Patch, Coverage: i == 0})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fix.Name, err)
		}
		r.Base = v.Base
		r.Fixes = append(r.Fixes, checked(fix.Name, v))
		if i == 0 {
			r.Coverage = v.Coverage
			for _, p := range v.ReadFirst {
				if p.Kind == problems.PlaceNotRun {
					r.NotRun = append(r.NotRun, p)
				}
			}
		}
	}
	if !r.Accepted() {
		r.Coverage, r.NotRun = nil, nil
		return r, nil
	}
	var err error
	if f.Go, err = f.GoOf(ctx, in.Repo, r.Base); err != nil {
		return nil, err
	}
	w, err := f.workspace(ctx, in, r.Base)
	if err != nil {
		return nil, err
	}
	defer w.close()
	f.say("running the tests to see what they never vary")
	if r.Same, err = w.same(ctx); err != nil {
		return nil, err
	}
	if in.Mistakes {
		if err := w.mistakes(ctx, r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (f Finder) say(what string) {
	if f.Progress != nil {
		f.Progress(what)
	}
}

func checked(name string, v *problems.Verdict) FixCheck {
	c := FixCheck{Name: name, Passed: v.Passed}
	for _, g := range v.Gates {
		if !g.Passed {
			c.Gate, c.Detail = g.Name, g.Detail
			break
		}
	}
	return c
}

// agreed are the tests that a hand-in must pass, by package, and pattern
// matches them for go test's -run and -skip. A subtest runs with its test.
func agreed(spec problems.Loaded) (pkgs []string, pattern string) {
	var names []string
	for _, m := range spec.Spec.Tests.MustPass {
		if !slices.Contains(pkgs, m.Package) {
			pkgs = append(pkgs, m.Package)
		}
		for _, t := range m.Tests {
			top, _, _ := strings.Cut(t, "/")
			if !slices.Contains(names, top) {
				names = append(names, top)
			}
		}
	}
	return pkgs, "^(" + strings.Join(names, "|") + ")$"
}

// everywhere are all packages whose tests a hand-in is checked with.
func everywhere(spec problems.Loaded) []string {
	pkgs, _ := agreed(spec)
	for _, p := range spec.Spec.Tests.KeepPassing {
		if !slices.Contains(pkgs, p) {
			pkgs = append(pkgs, p)
		}
	}
	return pkgs
}

// isCode reports whether a file holds Go code that tests can run.
func isCode(p string) bool {
	return filepath.Ext(p) == ".go" && !strings.HasSuffix(p, "_test.go")
}

// allowance is how long a build may take on top of the tests' own timeout.
const allowance = 10 * time.Minute
