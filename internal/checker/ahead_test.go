package checker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// checkAlone checks a hand-in with one pod after the other. It returns what came of it and what
// the pods answered, so that others can say the same (pods.said).
func checkAlone(t *testing.T, j Job) (Result, map[string]response) {
	t.Helper()
	said := map[string]response{}
	p := &pods{t: t, answer: func(phase string, _ *int, res *response) { said[phase] = *res }}
	res, err := (&Sandbox{Pods: p}).Run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	return res, said
}

// sameResult reports whether two checks of a hand-in found the same.
func sameResult(t *testing.T, a, b Result) bool {
	t.Helper()
	return same(t, a.Verdict, b.Verdict) && sameReport(t, a.Hidden, b.Hidden) && a.Verdict.CoverageText() == b.Verdict.CoverageText()
}

// withSkips has a repository get two more tests: TestDatabase, which skips, and TestDoubleZero,
// which only skipsDouble has skip. Pull request 1 changes calc/double.go to pull on top of that.
func withSkips(t *testing.T, repo, pull string) {
	t.Helper()
	writeFile(t, repo, "calc/zero_test.go", zeroTest+"\nfunc TestDatabase(t *testing.T) { t.Skip(\"no database\") }\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "a test that may skip, and one that does")
	pullRequest(t, repo, 1, pull)
}

// database is what skips there with most hand-ins.
var database = []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDatabase"}}}

// begun counts the pods that began with their check, by phase.
type begun struct {
	mu sync.Mutex
	n  map[string]int
}

// one counts another one, and returns the how manyeth of its phase it is.
func (b *begun) one(phase string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.n == nil {
		b.n = map[string]int{}
	}
	b.n[phase]++
	return b.n[phase]
}

func (b *begun) all(phases ...string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !slices.ContainsFunc(phases, func(p string) bool { return b.n[p] == 0 })
}

// With several pods at a time a hand-in's second run and the one with coverage are at work beside
// its gates, and the verdict is what they find one after the other. Whichever run isn't
// needed any more is called off, and no pod is left once the verdict is there.
func TestSandboxBesideTheGates(t *testing.T) {
	t.Parallel()
	three := []string{PhaseGates, PhaseRerun, PhaseCoverage}
	for name, c := range map[string]struct {
		pull     string
		atOnce   int
		usual    []problems.PackageTests
		together []string // the pods that begin together
		off      []string // which of them are called off
		pods     []string // all of them
		passed   bool
	}{
		"a fix":                            {knownDouble, 3, database, three, nil, []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseHoldout}, true},
		"a fix with two pods":              {knownDouble, 2, database, three[:2], nil, []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseHoldout}, true},
		"a fix when others skipped before": {knownDouble, 3, nil, three, []string{PhaseRerun}, []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseRerun, PhaseHoldout}, true},
		"one that has a test skip":         {skipsDouble, 3, database, three, three[1:], []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseRerun}, false},
		"a fake":                           {fakeDouble, 3, database, three, nil, []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseHoldout}, false},
		"one that writes its own pass":     {forgedDouble, 3, database, three, three[2:], three, false},
		"a wrong one":                      {wrongDouble, 3, database, three, three[1:], three, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := sandboxJob(t, c.pull, true)
			withSkips(t, j.Repo, c.pull)
			alone, said := checkAlone(t, j)
			var b, gone begun
			p := &pods{t: t, said: said, gone: func(pd *pod) { gone.one(pd.phase) }}
			p.holds = func(ctx context.Context, phase string) {
				if b.one(phase) > 1 && !gone.all(phase) {
					t.Errorf("there is another pod for %s, and the first one is still at work", phase)
				}
				if gone.all(phase) || !slices.Contains(c.together, phase) {
					return
				}
				soon(t, fmt.Sprintf("the pods for %q are at work together", c.together), func() bool { return b.all(c.together...) })
				if slices.Contains(c.off, phase) {
					select {
					case <-ctx.Done():
					case <-time.After(40 * time.Second):
						t.Errorf("not after 40 seconds: the pod for %s is called off", phase)
					}
				}
			}
			f := &few{Pods: p, ready: 100}
			s := &Sandbox{Pods: f, AtOnce: c.atOnce}
			s.usual.are(j.Spec, c.usual, false)
			res, err := s.Run(t.Context(), j)
			if err != nil || res.Verdict.Passed != c.passed || !sameResult(t, res, alone) {
				t.Errorf("verdict %+v, %v, want %+v", res.Verdict, err, alone.Verdict)
			}
			var phases []string
			for _, pd := range p.claimed() {
				phases = append(phases, pd.phase)
				if !pd.released {
					t.Errorf("the pod for %s is still there", pd.phase)
				}
			}
			slices.Sort(phases)
			want := slices.Sorted(slices.Values(c.pods))
			if !slices.Equal(phases, want) || f.together() != c.atOnce {
				t.Errorf("pods for %q, up to %d at the same time, want %q and %d", phases, f.together(), want, c.atOnce)
			}
		})
	}
}

// Which tests skip a sandbox knows once it made a card for tests of the same packages, or
// checked a hand-in that passed. Without that a second run waits for the gates to say so.
func TestSandboxLearnsWhatSkips(t *testing.T) {
	t.Parallel()
	j, odd, sj := sandboxJob(t, rightDouble, false), sandboxJob(t, skipsDouble, false), specJob(t)
	withSkips(t, j.Repo, rightDouble)
	withSkips(t, odd.Repo, skipsDouble)
	withSkips(t, sj.Repo, rightDouble)
	sj.Fakes, sj.Attacks = nil, nil
	alone, said := checkAlone(t, j)
	oddAlone, oddSaid := checkAlone(t, odd)
	if oddAlone.Verdict.Passed {
		t.Fatalf("the one that has a test skip passed: %+v", oddAlone.Verdict)
	}
	// check has s check a hand-in, whose gates look who else has a place once the run with coverage
	// has begun. A second run beside them has one by then, since it goes first. Neither
	// ends before that.
	check := func(s *Sandbox, p *pods, j Job, said map[string]response, want Result, beside bool) {
		t.Helper()
		var b begun
		var early bool
		looked := make(chan struct{})
		before := len(p.claimed())
		p.said = said
		p.holds = func(_ context.Context, phase string) {
			b.one(phase)
			if phase == PhaseGates {
				soon(t, "the run with coverage is at work beside the gates", func() bool { return b.all(PhaseCoverage) })
				early = s.places.now() == 3
				close(looked)
			}
			<-looked
		}
		if res, err := s.Run(t.Context(), j); err != nil || !sameResult(t, res, want) {
			t.Errorf("verdict %+v, %v, want %+v", res.Verdict, err, want.Verdict)
		}
		if early != beside {
			t.Errorf("the second run began beside the gates: %v, want %v", early, beside)
		}
		for _, pd := range p.claimed()[before:] {
			if got := fmt.Sprint(pd.job.Skipped); pd.phase == PhaseRerun && got != "[{./calc [TestDatabase]}]" && got != "[{./calc [TestDatabase TestDoubleZero]}]" {
				t.Errorf("the second run took %s to skip", got)
			}
		}
	}
	p := &pods{t: t}
	s := &Sandbox{Pods: p, AtOnce: 3}
	check(s, p, odd, oddSaid, oddAlone, false)
	check(s, p, j, said, alone, false)
	check(s, p, j, said, alone, true)
	check(s, p, odd, oddSaid, oddAlone, true)
	if skips, known := s.usual.of(j.Spec); !known || !sameTests(skips, database) {
		t.Errorf("after one that has a test skip the usual ones are %v, %v", skips, known)
	}
	check(s, p, j, said, alone, true)

	p = &pods{t: t}
	s = &Sandbox{Pods: p, AtOnce: 3}
	if _, err := s.SpecCheck(t.Context(), sj); err != nil {
		t.Fatal(err)
	}
	check(s, p, j, said, alone, true)
}

// What is usual goes by the packages, in whatever order a spec names them.
func TestUsual(t *testing.T) {
	t.Parallel()
	spec := func(packages ...string) problems.Loaded {
		var l problems.Loaded
		l.Spec.Tests.MustPass = []problems.PackageTests{{Package: packages[0], Tests: []string{"TestA"}}}
		l.Spec.Tests.KeepPassing = packages
		return l
	}
	var u usual
	if skips, known := u.of(spec("./a")); known || skips != nil {
		t.Errorf("it knows %v, %v", skips, known)
	}
	u.are(spec("./a", "./b"), database, true)
	u.are(spec("./a"), nil, false)
	for _, c := range []struct {
		packages []string
		skips    int
		known    bool
	}{{[]string{"./b", "./a"}, 1, true}, {[]string{"./a"}, 0, true}, {[]string{"./b"}, 0, false}, {[]string{"./a", "./b", "./c"}, 0, false}} {
		if skips, known := u.of(spec(c.packages...)); len(skips) != c.skips || known != c.known {
			t.Errorf("for %q it knows %v, %v", c.packages, skips, known)
		}
	}
	elsewhere := spec("./a", "./b") // another problem, whose repository may be another one
	elsewhere.Spec.Problem = "p2"
	if _, known := u.of(elsewhere); known || u.others(elsewhere) != problems.OthersTwice {
		t.Error("it knows another problem's tests")
	}
	u.are(spec("./a", "./b"), nil, false)
	if u.others(spec("./b", "./a")) != problems.OthersOnce || u.others(spec("./a")) != problems.OthersTwice {
		t.Errorf("the others are to run %q and %q", u.others(spec("./b", "./a")), u.others(spec("./a")))
	}
	a := []problems.PackageTests{{Package: "./a", Tests: []string{"TestX", "TestY/one"}}, {Package: "./b", Tests: []string{"TestX"}}}
	for name, c := range map[string]struct {
		b    []problems.PackageTests
		same bool
	}{
		"in another order":  {[]problems.PackageTests{{Package: "./b", Tests: []string{"TestX"}}, {Package: "./a", Tests: []string{"TestY/one", "TestX"}}}, true},
		"one less":          {a[:1], false},
		"one more":          {append(slices.Clone(a), problems.PackageTests{Package: "./c", Tests: []string{"TestX"}}), false},
		"another one":       {[]problems.PackageTests{{Package: "./a", Tests: []string{"TestX", "TestY/two"}}, a[1]}, false},
		"in other packages": {[]problems.PackageTests{{Package: "./b", Tests: a[0].Tests}, {Package: "./a", Tests: a[1].Tests}}, false},
		"none":              {nil, false},
	} {
		if sameTests(a, c.b) != c.same || sameTests(c.b, a) != c.same {
			t.Errorf("%s: the same is %v, want %v", name, !c.same, c.same)
		}
	}
	if !sameTests(nil, []problems.PackageTests{}) || !sameTests(nil, []problems.PackageTests{{Package: "./a"}}) {
		t.Error("no tests aren't the same as none")
	}
}

// scarce are pods of which there is none for a run beside the gates, whose own may live longer
// than theirs.
type scarce struct {
	*pods
	gates time.Duration // how long that is
	mu    sync.Mutex
	none  int  // how often there was none
	after bool // the gates are through
}

func (s *scarce) Claim(ctx context.Context, lifetime time.Duration) (string, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lifetime != s.gates && !s.after {
		s.none++
		return "", nil, errors.New("no sandbox became ready")
	}
	url, release, err := s.pods.Claim(ctx, lifetime)
	return url, func() {
		release()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.after = true
	}, err
}

// A second run that doesn't work beside the gates is done after them, as if there had been none.
func TestSandboxBesideGoesWrong(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, false)
	alone, said := checkAlone(t, j)
	for name, c := range map[string]struct {
		pods    func(p *pods, b *begun) Pods
		reruns  int
		covered bool
	}{
		"its pods go away": {func(p *pods, b *begun) Pods {
			p.ends = func(pd *pod) bool { return pd.phase == PhaseRerun && b.one("gone") <= mostGone }
			return p
		}, mostGone + 1, true},
		"its pod can't check": {func(p *pods, b *begun) Pods {
			p.exec, p.said = func() *Exec { return &Exec{Dir: t.TempDir()} }, nil
			p.answer = func(phase string, status *int, res *response) {
				if phase == PhaseRerun && b.one("broken") == 1 {
					*status, *res = http.StatusInternalServerError, response{Error: "out of disk"}
				}
			}
			return p
		}, 2, true},
		"there is no pod for it": {func(p *pods, _ *begun) Pods {
			s := &scarce{pods: p, gates: 2*j.Spec.Timeout + checkAllowance}
			p.holds = func(_ context.Context, phase string) {
				if phase == PhaseGates {
					soon(t, "neither the second run nor the one with coverage gets a pod", func() bool {
						s.mu.Lock()
						defer s.mu.Unlock()
						return s.none == 2
					})
				}
			}
			return s
		}, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := &pods{t: t, said: said}
			var b begun
			s := &Sandbox{Pods: c.pods(p, &b), AtOnce: 3}
			s.usual.are(j.Spec, nil, false)
			want := *alone.Verdict
			if !c.covered {
				want.Coverage = nil
			}
			res, err := s.Run(t.Context(), j)
			if err != nil || !res.Verdict.Passed || !same(t, res.Verdict, &want) {
				t.Errorf("verdict %+v, %v, want %+v", res.Verdict, err, want)
			}
			reruns := 0
			for _, pd := range p.claimed() {
				if pd.phase == PhaseRerun {
					reruns++
				}
				if !pd.released {
					t.Errorf("the pod for %s is still there", pd.phase)
				}
			}
			if reruns != c.reruns {
				t.Errorf("%d pods for the second run, want %d", reruns, c.reruns)
			}
		})
	}
}

// A second run that is called off may still be in line for its pod. The one with coverage goes
// on then, though it let that one go first.
func TestSandboxCallsOffOneInLine(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, false)
	withSkips(t, j.Repo, rightDouble)
	alone, said := checkAlone(t, j)
	p := &pods{t: t, said: said}
	s := &Sandbox{Pods: p, AtOnce: 2}
	s.usual.are(j.Spec, nil, false)
	// Others have one of the places all the time, and get the one of the gates after them.
	place := func() func() {
		done, err := s.places.wait(t.Context(), s.AtOnce, first)
		if err != nil {
			t.Error(err)
			return func() {}
		}
		return done
	}
	defer place()()
	inLine := func(turns ...int64) {
		t.Helper()
		soon(t, fmt.Sprintf("those with the turns %v are in line", turns), func() bool { return slices.Equal(s.places.turns(), turns) })
	}
	var other sync.WaitGroup
	p.holds = func(_ context.Context, phase string) {
		if phase != PhaseGates {
			return
		}
		inLine(1)
		other.Go(func() {
			done := place()
			defer done()
			inLine(1, 1) // the run with coverage, and the second run anew
		})
		inLine(first, 1)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if res, err := s.Run(ctx, j); err != nil || !sameResult(t, res, alone) {
		t.Errorf("verdict %+v, %v, want %+v", res.Verdict, err, alone.Verdict)
	}
	other.Wait()
	if got := p.claimed(); len(got) != 3 || fmt.Sprint(got[1].job.Skipped, got[2].job.Skipped) != "[] [{./calc [TestDatabase]}]" && fmt.Sprint(got[1].job.Skipped, got[2].job.Skipped) != "[{./calc [TestDatabase]}] []" {
		t.Errorf("there were %d pods", len(got))
	}
}

// All runs of a hand-in get their pods before those of one that came after it.
func TestSandboxHandinsTakeTurns(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, false)
	alone, said := checkAlone(t, j)
	p := &pods{t: t, said: said}
	s := &Sandbox{Pods: p, AtOnce: 2}
	s.usual.are(j.Spec, nil, false)
	// Others have both places, and only one of them makes room.
	var others []func()
	for range 2 {
		done, err := s.places.wait(t.Context(), s.AtOnce, first)
		if err != nil {
			t.Fatal(err)
		}
		others = append(others, done)
	}
	inLine := func(turns ...int64) {
		t.Helper()
		soon(t, fmt.Sprintf("those with the turns %v are in line", turns), func() bool { return slices.Equal(s.places.turns(), turns) })
	}
	then := [][]int64{{1, 2}, {1, 2}, {2}, {2}, {2}, {}} // who is in line while each pod is at work
	p.holds = func(context.Context, string) { inLine(then[len(p.claimed())-1]...) }
	var both sync.WaitGroup
	for i := range 2 {
		both.Go(func() {
			if res, err := s.Run(t.Context(), j); err != nil || !sameResult(t, res, alone) {
				t.Errorf("verdict %+v, %v, want %+v", res.Verdict, err, alone.Verdict)
			}
		})
		inLine([]int64{1, 2}[:i+1]...)
	}
	others[0]()
	both.Wait()
	others[1]()
	var phases []string
	for _, pd := range p.claimed() {
		phases = append(phases, pd.phase)
	}
	if want := []string{PhaseGates, PhaseRerun, PhaseCoverage, PhaseGates, PhaseRerun, PhaseCoverage}; !slices.Equal(phases, want) {
		t.Errorf("the pods were for %q, want %q", phases, want)
	}
}
