package checker

import (
	"context"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// Job is one check: a hand-in, the locked spec it was handed in against
// and, while it still judges hand-ins, the spec's holdout.
type Job struct {
	Spec    problems.Loaded
	Holdout *problems.LoadedHoldout
	// Repo is a local git repository that has Base and Head: the mirror.
	Repo string
	// Base is the commit to check against, and Head the pull request's:
	// the hand-in is Head's change since its merge base with Base.
	Base, Head string
	// Protected are more paths no hand-in may change.
	Protected []string
}

// Result is how a check came out.
type Result struct {
	Verdict *problems.Verdict
	// Hidden is the holdout's report when its hidden tests ran: for the
	// problem's owner and lockers, never for the verdict's readers.
	Hidden *problems.HoldoutReport
}

// Runner runs checks somewhere. An error means the check couldn't run; a
// hand-in that fails is a verdict.
type Runner interface {
	Run(ctx context.Context, j Job) (Result, error)
}

// SpecJob is a spec check: a spec before it is locked, the fakes its
// writer brought, the lock assistants' attacks on it and the change that it was
// written against, if it was.
type SpecJob struct {
	Spec problems.Loaded
	// Repo is a local git repository that has Base, and Base the commit to
	// check against: the spec's base by default.
	Repo, Base string
	Fakes      []problems.Fake
	Attacks    []problems.AttackRecord
	// Against, if set, is the change that the spec was written against, named by
	// its hand-in's id: the card says whether that fails the spec's tests.
	Against *problems.Fake
	// OneIsEnough says that the spec goes back to its writer once one fake gets past all of
	// its tests, whatever becomes of the others. A Sandbox then runs only the must-pass tests
	// on those, which takes a pod a fraction of the time.
	OneIsEnough bool
	// Runs is how many times the must-pass tests run on the base: problems.DefaultRuns
	// by default.
	Runs int
	// Step, if set, is told by SpecCheck which run it is at, and of how many: the
	// tests on the base, then each fake, then the change that the spec was written
	// against. With several at the same time that is the one after those that are
	// done. It is told the same once more after Between did something.
	Step func(step, steps int)
	// Between, if set, does what needn't wait for the card, and says whether it did
	// anything. A Sandbox calls it before the run on the base and before each fake,
	// and maybe for two of them at the same time.
	Between func() bool
}

// SpecRunner runs spec checks somewhere, and returns the lock card. An
// error means the check couldn't run; a spec that fails it gets a card
// that isn't lockable.
type SpecRunner interface {
	SpecCheck(ctx context.Context, j SpecJob) (*problems.Card, error)
}

// FakeRunner tries fakes on a spec somewhere, as its spec check will: a
// lock assistant's program sees what the tests catch before it records its
// attack. It returns each fake's verdict, in the order SpecInput.FakesToRun
// gives the fakes, and an error if one couldn't be checked.
type FakeRunner interface {
	TryFakes(ctx context.Context, j SpecJob) ([]*problems.Verdict, error)
}

// Local runs each check in this process, with the host's git and go. The
// hand-in's code then runs here too, next to the checker's credentials,
// so Local is for development and tests: a deployed checker runs each
// check in the sandbox.
type Local struct {
	Checker problems.Checker
}

// Run implements Runner.
func (l Local) Run(ctx context.Context, j Job) (Result, error) {
	v, err := l.Checker.Check(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Head: j.Head,
		PullRequest: true, Runner: "local", Protected: j.Protected, Holdout: j.Holdout, Coverage: true})
	if err != nil {
		return Result{}, err
	}
	return Result{Verdict: v, Hidden: v.HoldoutReport()}, nil
}

// SpecCheck implements SpecRunner.
func (l Local) SpecCheck(ctx context.Context, j SpecJob) (*problems.Card, error) {
	return l.Checker.SpecCheck(ctx, problems.SpecInput{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Fakes: j.Fakes,
		Attacks: j.Attacks, Against: j.Against, Runs: j.Runs, Runner: "local", Step: j.Step})
}

// TryFakes implements FakeRunner.
func (l Local) TryFakes(ctx context.Context, j SpecJob) ([]*problems.Verdict, error) {
	fakes, err := problems.SpecInput{Spec: j.Spec, Fakes: j.Fakes, Attacks: j.Attacks}.FakesToRun()
	if err != nil {
		return nil, err
	}
	r, err := l.Checker.Resolve(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: j.Base})
	if err != nil {
		return nil, err
	}
	out := make([]*problems.Verdict, len(fakes))
	for i, fk := range fakes {
		base, err := l.Checker.FakeBase(ctx, j.Repo, r.Base, fk.Patch)
		if err != nil {
			return nil, fmt.Errorf("fake %s: %w", fk.Label(), err)
		}
		if out[i], err = l.Checker.Check(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: base, Patch: fk.Patch, Fake: true, Runner: "local"}); err != nil {
			return nil, fmt.Errorf("fake %s: %w", fk.Label(), err)
		}
	}
	return out, nil
}
