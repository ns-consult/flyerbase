package checker

import (
	"context"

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
		Runner: "local", Protected: j.Protected, Holdout: j.Holdout})
	if err != nil {
		return Result{}, err
	}
	return Result{Verdict: v, Hidden: v.HoldoutReport()}, nil
}
