package checker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// The verdict of a fake: that a gate stopped it, or nothing, with all tests or with the
// must-pass tests only.
func fakeVerdict(gate string, mustsOnly bool) *problems.Verdict {
	v := &problems.Verdict{Passed: gate == "", Gates: []problems.Gate{{Name: problems.GateScope, Passed: true}}}
	for _, name := range []string{problems.GateMustPass, problems.GateKeepPassing, problems.GateRerun} {
		if name != problems.GateMustPass && mustsOnly {
			break
		}
		v.Gates = append(v.Gates, problems.Gate{Name: name, Passed: name != gate})
		if name == gate {
			break
		}
	}
	return v
}

// One fake after the other: the first meets all tests, and the ones after it do too until
// one gets past those. From then on the must-pass tests are all that runs.
func TestOneIsEnoughInARow(t *testing.T) {
	t.Parallel()
	const past, musts, others, luck = "", problems.GateMustPass, problems.GateKeepPassing, problems.GateRerun
	for name, c := range map[string]struct {
		fakes []string // what stops each if all tests run
		want  string   // which tests ran for each
	}{
		"the first gets past":              {[]string{past, past, musts, others}, "all; musts; musts; musts"},
		"the third does":                   {[]string{musts, others, past, past, musts}, "all; all; all; musts; musts"},
		"one that they catch only by luck": {[]string{luck, past, others}, "all; musts; musts"},
		"none does":                        {[]string{musts, others, musts}, "all; all; all"},
	} {
		var one oneIsEnough
		var ran []string
		for i, gate := range c.fakes {
			var mine []string
			v, err := one.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) {
				if mustsOnly {
					mine = append(mine, "musts")
					if gate != problems.GateMustPass {
						return fakeVerdict("", true), nil
					}
					return fakeVerdict(gate, true), nil
				}
				mine = append(mine, "all")
				return fakeVerdict(gate, false), nil
			})
			if err != nil || v == nil {
				t.Fatalf("%s: fake %d has %+v, %v", name, i+1, v, err)
			}
			ran = append(ran, strings.Join(mine, " "))
		}
		if got := strings.Join(ran, "; "); got != c.want {
			t.Errorf("%s: %s ran, want %s", name, got, c.want)
		}
	}
	// Without it, each meets all tests.
	var none *oneIsEnough
	for range 2 {
		v, err := none.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) { return fakeVerdict(past, mustsOnly), nil })
		if err != nil || v.MustsOnly() {
			t.Errorf("a fake that has to meet all tests has %+v, %v", v, err)
		}
	}
}

// Fakes at the same time: one of them meets all tests, and the others the must-pass tests
// meanwhile. Those that get past these wait for it, and once it is caught after all, the
// next one meets all tests, never two at a time.
func TestOneIsEnoughAtTheSameTime(t *testing.T) {
	t.Parallel()
	var one oneIsEnough
	var atAll, most, full atomic.Int32
	meets, goOn := make(chan string, 8), make(chan string) // what stops the fake that meets all tests
	verdicts := make([]*problems.Verdict, 5)
	var doing sync.WaitGroup
	var brief sync.WaitGroup // all but the first one are through with the must-pass tests
	brief.Add(len(verdicts) - 1)
	for i := range verdicts {
		doing.Go(func() {
			v, err := one.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) {
				if mustsOnly {
					defer brief.Done()
					if i == 4 {
						return fakeVerdict(problems.GateMustPass, true), nil
					}
					return fakeVerdict("", true), nil
				}
				full.Add(1)
				most.Store(max(most.Load(), atAll.Add(1)))
				defer atAll.Add(-1)
				meets <- fmt.Sprint(i)
				select {
				case gate := <-goOn:
					return fakeVerdict(gate, false), nil
				case <-time.After(20 * time.Second):
					return nil, errors.New("nobody said what stops it")
				}
			})
			if err != nil {
				t.Errorf("fake %d: %v", i, err)
			}
			verdicts[i] = v
		})
		if i == 0 {
			if got := <-meets; got != "0" {
				t.Fatalf("fake %s meets all tests first", got)
			}
		}
	}
	brief.Wait() // the others didn't wait for the first one with that
	if n := full.Load(); n != 1 {
		t.Errorf("%d fakes meet all tests", n)
	}
	goOn <- problems.GateKeepPassing // other tests catch the first one
	second := <-meets
	goOn <- "" // nothing catches the second one
	doing.Wait()
	if full.Load() != 2 || most.Load() != 1 {
		t.Errorf("%d fakes met all tests, up to %d at a time, want two, one at a time", full.Load(), most.Load())
	}
	var alone []string
	for i, v := range verdicts {
		if v.MustsOnly() {
			alone = append(alone, fmt.Sprint(i))
		}
	}
	want := slices.DeleteFunc([]string{"1", "2", "3"}, func(i string) bool { return i == second })
	if !slices.Equal(alone, want) || second == "4" || verdicts[0].Passed || verdicts[4].Passed {
		t.Errorf("only the must-pass tests ran on %v and got past them, and %s met all tests, want %v", alone, second, want)
	}
}

// What can't run for one is an error, and the next one may meet all tests.
func TestOneIsEnoughFails(t *testing.T) {
	t.Parallel()
	var one oneIsEnough
	broken := errors.New("no pod")
	for range 2 {
		if v, err := one.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) {
			if mustsOnly {
				return nil, errors.New("another one meets all tests")
			}
			return nil, broken
		}); !errors.Is(err, broken) || v != nil {
			t.Fatalf("%+v, %v", v, err)
		}
	}
	if v, err := one.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) { return fakeVerdict("", mustsOnly), nil }); err != nil || !v.Passed || v.MustsOnly() {
		t.Fatalf("after the errors: %+v, %v", v, err)
	}
	if v, err := one.try(problems.Fake{Name: "x"}, func(mustsOnly bool) (*problems.Verdict, error) {
		if !mustsOnly {
			t.Error("a second one meets all tests")
		}
		return nil, broken
	}); !errors.Is(err, broken) || v != nil {
		t.Fatalf("with the must-pass tests only: %+v, %v", v, err)
	}
}

// Where one fake that gets past all tests is enough, a card says so of one, and of the
// others that they get past the must-pass tests or don't. It takes the pods less, and the
// spec can't be locked, as with a card that has it all.
func TestSandboxOneIsEnough(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	hardCoded := j.Fakes[0]
	for _, name := range []string{"again", "and again"} { // the same patch, for as many fakes that get past
		j.Fakes = append(j.Fakes, problems.Fake{Name: name, Patch: hardCoded.Patch})
	}
	each := &pods{t: t}
	whole, err := (&Sandbox{Pods: each}).SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	for _, pd := range each.claimed() {
		if pd.job.MustsOnly {
			t.Errorf("where all of them have to meet all tests, a pod for %s runs the must-pass tests only", pd.phase)
		}
	}
	for _, atOnce := range []int{1, 4} {
		p := &pods{t: t}
		j.OneIsEnough = true
		card, err := (&Sandbox{Pods: p, AtOnce: atOnce, Dir: t.TempDir()}).SpecCheck(context.Background(), j)
		if err != nil {
			t.Fatal(err)
		}
		if card.Lockable || len(card.Fakes) != 4 || len(card.Acceptable()) != len(whole.Acceptable()) {
			t.Fatalf("%d at a time: %+v", atOnce, card)
		}
		complete, brief := 0, 0
		for i, f := range card.Fakes {
			if f != whole.Fakes[i] {
				t.Errorf("%d at a time: fake %s is %+v, and %+v if each meets all tests", atOnce, f.Name, f, whole.Fakes[i])
			}
		}
		for _, f := range card.Findings {
			if f.Kind != problems.FindFakePasses {
				continue
			}
			if !f.Blocks {
				t.Errorf("%d at a time: %+v doesn't block the lock", atOnce, f)
			}
			if strings.Contains(f.Detail, "No other test ran on it, since another fake got past all of them") {
				brief++
			} else if strings.Contains(f.Detail, "passes every gate") {
				complete++
			}
		}
		if complete != 1 || brief != 2 {
			t.Errorf("%d at a time: %d fakes got past all tests, and %d past the must-pass tests: %+v", atOnce, complete, brief, card.Findings)
		}
		got := map[string]int{}
		for _, pd := range p.claimed() {
			what := pd.phase
			if pd.job.MustsOnly {
				what += " with the must-pass tests only"
			}
			got[what]++
			// One run of the tests, where all of it takes three.
			if want := map[bool]time.Duration{true: 2 * time.Minute, false: 6 * time.Minute}[pd.job.MustsOnly] + checkAllowance; pd.phase == PhaseFake && pd.lifetime != want {
				t.Errorf("%d at a time: a pod for %s may take %v, want %v", atOnce, what, pd.lifetime, want)
			}
		}
		if want := map[string]int{PhaseBuild: 1, PhaseSpec: 1, PhaseFake: 1, PhaseFake + " with the must-pass tests only": 3}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%d at a time: pods for %v, want %v", atOnce, got, want)
		}
	}
}

// The fake that meets all tests gets a place before those that meet the must-pass tests
// only, since it takes longest.
func TestSandboxLongRunFirst(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	for i := range 6 {
		j.Fakes = append(j.Fakes, problems.Fake{Name: fmt.Sprintf("again-%d", i), Patch: j.Fakes[0].Patch})
	}
	runs := 1 + len(j.Fakes) + 1 // on the base, on these, and on the lock assistant's fake
	p := &pods{t: t, built: make([]byte, tarEnd)}
	s := &Sandbox{Pods: p, AtOnce: 2, Dir: t.TempDir()}
	if _, err := s.SpecCheck(t.Context(), j); err != nil { // so that the next one finds the base compiled
		t.Fatal(err)
	}
	before := len(p.claimed())
	var taken []func()
	for range s.AtOnce {
		done, err := s.places.wait(t.Context(), s.AtOnce, first)
		if err != nil {
			t.Fatal(err)
		}
		taken = append(taken, done)
	}
	j.OneIsEnough = true
	var checked sync.WaitGroup
	checked.Go(func() {
		if _, err := s.SpecCheck(t.Context(), j); err != nil {
			t.Error(err)
		}
	})
	for until := time.Now().Add(20 * time.Second); len(s.places.turns()) < runs; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Errorf("%d runs wait for a place, want %d", len(s.places.turns()), runs)
			break
		}
	}
	if turns := s.places.turns(); len(turns) == runs && (turns[1] != turns[0] || turns[2] == turns[1]) {
		t.Errorf("in line are those with the turns %v, want the run on the base and the one with all tests before the others", turns)
	}
	for _, done := range taken {
		done()
	}
	checked.Wait()
	var order []string
	for _, pd := range p.claimed()[before:] {
		what := pd.phase
		if pd.job.MustsOnly {
			what = "musts"
		}
		order = append(order, what)
	}
	if len(order) != runs {
		t.Fatalf("pods for %v", order)
	}
	slices.Sort(order[:2]) // these two begin at the same moment
	want := append([]string{PhaseFake, PhaseSpec}, slices.Repeat([]string{"musts"}, runs-2)...)
	if !slices.Equal(order, want) {
		t.Errorf("pods for %v, want %v", order, want)
	}
}

// A pod that leaves out tests that it was to run has no say.
func TestSandboxNoticesMissingTests(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	p := &pods{t: t, answer: func(phase string, _ *int, res *response) {
		if phase == PhaseFake && res.Verdict.Passed {
			res.Verdict.Gates = slices.DeleteFunc(res.Verdict.Gates, func(g problems.Gate) bool { return g.Name == problems.GateKeepPassing })
		}
	}}
	if card, err := (&Sandbox{Pods: p}).SpecCheck(t.Context(), j); err == nil || !strings.Contains(err.Error(), "the check executor's verdict lacks the tests besides the must-pass ones") {
		t.Errorf("card %+v, %v", card, err)
	}
}
