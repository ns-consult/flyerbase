package checker

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// With several pods at a time, the runs of its tests that a hand-in needs once it passed the
// gates don't wait for those: they begin beside them. So a verdict is there after about half
// the time. A hand-in that the gates stop had them for nothing, and they end with it.

// ahead is a run that begins before anybody knows whether its answer will be needed.
type ahead[T any] struct {
	cancel context.CancelFunc
	over   chan struct{}
	answer T
	err    error
}

// begin has run go on by itself as soon as may is closed.
func begin[T any](ctx context.Context, may <-chan struct{}, run func(context.Context) (T, error)) *ahead[T] {
	ctx, cancel := context.WithCancel(ctx)
	a := &ahead[T]{cancel: cancel, over: make(chan struct{})}
	go func() {
		defer close(a.over)
		select {
		case <-may:
			a.answer, a.err = run(ctx)
		case <-ctx.Done():
			a.err = ctx.Err()
		}
	}()
	return a
}

// wait returns what came of it, once it is over.
func (a *ahead[T]) wait() (T, error) {
	<-a.over
	return a.answer, a.err
}

// stop calls it off, and returns once its pod is gone. It may be over long since.
func (a *ahead[T]) stop() {
	a.cancel()
	<-a.over
}

// besideGates are the runs of a hand-in's tests that go on beside its gates. Without several
// pods at a time there are none, and they follow the gates.
type besideGates struct {
	// second is the second run of the tests, which takes the tests in skipped to skip. It is
	// nil if nobody knows yet which ones do.
	second  *ahead[*problems.RerunReport]
	skipped []problems.PackageTests
	// covered is the run with coverage.
	covered *ahead[*problems.CoverageReport]
}

// besideGates begins what may go on beside a hand-in's gates. b is what those have to be run
// with: each run gets in line for its pod only once the one before it has a place, so that
// the gates have theirs first.
func (s *Sandbox) besideGates(ctx context.Context, spec problems.Loaded, b *specBase, patch []byte, req request) besideGates {
	var out besideGates
	if s.AtOnce <= 1 {
		return out
	}
	second, last := *b, *b
	next, placed := signal()
	b.placed = placed
	if skipped, known := s.usual.of(spec); known {
		may := next
		next, placed = signal()
		second.placed = placed
		out.skipped = skipped
		out.second = begin(ctx, may, func(ctx context.Context) (*problems.RerunReport, error) {
			defer second.placed() // if it never got one
			res, err := s.secondRun(ctx, spec, second, patch, req, skipped)
			return res.Rerun, err
		})
	}
	out.covered = begin(ctx, next, func(ctx context.Context) (*problems.CoverageReport, error) {
		return s.coverage(ctx, spec, last, patch)
	})
	return out
}

// signal returns a channel that is closed once say was called.
func signal() (said <-chan struct{}, say func()) {
	c := make(chan struct{})
	return c, sync.OnceFunc(func() { close(c) })
}

// stop calls off all of them.
func (g besideGates) stop() {
	if g.second != nil {
		g.second.stop()
	}
	if g.covered != nil {
		g.covered.stop()
	}
}

// report is what the second run says, if that counts as if the run had followed the gates: it
// got to its end, and the tests that it took to skip are those that did in the gates. If not
// it is called off, and has to be done again.
func (g besideGates) report(ctx context.Context, skipped []problems.PackageTests) (_ *problems.RerunReport, counts bool) {
	if g.second == nil {
		return nil, false
	}
	if !sameTests(g.skipped, skipped) {
		g.second.stop()
		slog.InfoContext(ctx, "the second run of a hand-in's tests begins anew, since others skipped in the gates than the last time")
		return nil, false
	}
	report, err := g.second.wait()
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "the second run of a hand-in's tests begins anew, since the one beside the gates didn't work", "err", err)
		}
		return nil, false
	}
	return report, true
}

// usual is which tests skipped when those of some packages ran last, such as the ones that need
// a database. The second run of a hand-in's tests wants to know that of the first run, so
// that it can run them without the hand-in before anything else. One that goes on beside the
// first run is told what is usual, and counts only if it was the same this time
// (besideGates.report). So this never has a say in a verdict, only in how soon one is there.
//
// It is also which packages' tests came out the same with each made to fail, all of them in one
// check. That is so because of how a test is written, whatever it tests. So a spec check after
// that has only the spec's own run that way (problems.OthersOnce): what is new among the others
// came with a hand-in, whose spec check did that, or with a commit that is no hand-in. If one of
// those has a test that can't be made to fail, a hand-in finds that out, and no spec check before.
type usual struct {
	mu sync.Mutex
	// Both are by the problem and its packages, for as many as there are specs with others.
	skips map[string][]problems.PackageTests
	same  map[string]bool
}

func (u *usual) are(spec problems.Loaded, skips []problems.PackageTests, same bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.skips == nil {
		u.skips, u.same = map[string][]problems.PackageTests{}, map[string]bool{}
	}
	of := packagesOf(spec)
	u.skips[of] = skips
	u.same[of] = u.same[of] || same
}

// others is what the tests besides the spec's own have to do in its next check.
func (u *usual) others(spec problems.Loaded) problems.OtherTests {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.same[packagesOf(spec)] {
		return problems.OthersOnce
	}
	return problems.OthersTwice
}

func (u *usual) of(spec problems.Loaded) (skips []problems.PackageTests, known bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	skips, known = u.skips[packagesOf(spec)]
	return skips, known
}

// packagesOf names the packages whose tests a spec's checks run, in whatever order it has
// them. The problem comes first: another one may have packages of the same names, in a
// repository of its own.
func packagesOf(spec problems.Loaded) string {
	return strings.Join(append([]string{spec.Spec.Problem}, slices.Sorted(slices.Values(spec.TestPackages()))...), " ")
}

// sameTests reports whether a and b name the same tests, in whatever order.
func sameTests(a, b []problems.PackageTests) bool {
	names := func(tests []problems.PackageTests) map[string]bool {
		out := map[string]bool{}
		for _, t := range tests {
			for _, name := range t.Tests {
				out[t.Package+" "+name] = true
			}
		}
		return out
	}
	return maps.Equal(names(a), names(b))
}
