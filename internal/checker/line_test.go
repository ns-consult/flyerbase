package checker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// turns are those of all that wait, in the order in which they go on.
func (l *line) turns() (out []int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.waiting {
		out = append(out, w.turn)
	}
	return out
}

// now is how many go on at this moment.
func (l *line) now() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.at
}

// Whoever is through makes room for the one with the lowest turn, and of two with the same turn
// for the one that has waited longer.
func TestLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l line
		var mu sync.Mutex
		var all sync.WaitGroup
		var went []string
		now, most := 0, 0
		// Each comes a second after the one before, and takes a minute.
		for _, c := range []struct {
			who  string
			turn int64
		}{{"a1", 5}, {"a2", 5}, {"b1", 7}, {"a3", 5}, {"c", 9}, {"b2", 7}, {"first", 0}, {"a4", 5}} {
			all.Go(func() {
				done, err := l.wait(t.Context(), 2, c.turn)
				if err != nil {
					t.Errorf("%s: %v", c.who, err)
					return
				}
				mu.Lock()
				went = append(went, c.who)
				now++
				most = max(most, now)
				mu.Unlock()
				time.Sleep(time.Minute)
				mu.Lock()
				now--
				mu.Unlock()
				done()
				done() // as a caller may that has it deferred too
			})
			time.Sleep(time.Second)
		}
		all.Wait()
		if want := "a1 a2 first a3 a4 b1 b2 c"; strings.Join(went, " ") != want || most != 2 {
			t.Errorf("up to %d at a time went on, %q, want 2, and %q", most, went, want)
		}
		if l.at != 0 || len(l.waiting) != 0 {
			t.Errorf("once all are through there are still %d, and %d wait", l.at, len(l.waiting))
		}
	})
}

// Whoever gives up leaves the line, also at the moment when its turn comes: then either it goes
// on or the next one does.
func TestLineGivesUp(t *testing.T) {
	gaveUp, went := 0, 0
	for i := range 200 {
		synctest.Test(t, func(t *testing.T) {
			var l line
			over, stop := context.WithCancel(t.Context())
			stop()
			if done, err := l.wait(over, 1, 0); done != nil || !errors.Is(err, context.Canceled) || l.at != 0 {
				t.Fatalf("it had given up before: %v, %v, %d at it", done != nil, err, l.at)
			}
			through, err := l.wait(t.Context(), 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			early, leave := context.WithCancel(t.Context())
			late, leaveToo := context.WithCancel(t.Context())
			last := make(chan struct{})
			go func() {
				if done, err := l.wait(early, 1, 1); done != nil || !errors.Is(err, context.Canceled) {
					t.Errorf("it gave up while it waited: %v, %v", done != nil, err)
				}
			}()
			synctest.Wait()
			go func() {
				done, err := l.wait(late, 1, 2)
				if err != nil {
					gaveUp++
					return
				}
				went++
				done()
			}()
			synctest.Wait()
			go func() {
				done, err := l.wait(t.Context(), 1, 3)
				if err != nil {
					t.Errorf("the last in line: %v", err)
					return
				}
				done()
				close(last)
			}()
			synctest.Wait()
			leave()
			synctest.Wait()
			if got := l.turns(); !slices.Equal(got, []int64{2, 3}) {
				t.Fatalf("those with the turns %v wait once the first of three has given up", got)
			}
			for _, do := range []func(){leaveToo, through}[i%2:] { // both at once, either one first
				do()
			}
			leaveToo()
			<-last
			synctest.Wait()
			if l.at != 0 || len(l.waiting) != 0 {
				t.Fatalf("once all are through there are still %d, and %d wait", l.at, len(l.waiting))
			}
		})
	}
	if went == 0 || gaveUp == 0 {
		t.Errorf("of those whose turn came as they gave up %d went on, and %d didn't, want some of each", went, gaveUp)
	}
}

// Of spec checks at the same time, the pods of the one that began later get the places that the
// earlier one leaves. Before all of them go a hand-in's, and before these one that compiles a base.
func TestSandboxTakesTurns(t *testing.T) {
	early, handin := specJob(t), sandboxJob(t, rightDouble, false)
	early.Base = git(t, early.Repo, "rev-parse", "main")
	writeFile(t, early.Repo, "calc/more.go", "package calc\n\n// More is more.\nfunc More() int { return 1 }\n")
	git(t, early.Repo, "add", "-A")
	git(t, early.Repo, "commit", "-q", "-m", "another base")
	late, last := early, early
	late.Base = git(t, early.Repo, "rev-parse", "main")
	last.Base = late.Base
	late.Attacks = nil // no pod compiles a base for a single fake

	all, through := make(chan struct{}), map[string]chan struct{}{} // all pods may be through from now on, or one for a phase
	for _, phase := range []string{PhaseBuild, PhaseSpec, PhaseFake, PhaseGates, PhaseRerun, PhaseCoverage} {
		through[phase] = make(chan struct{})
	}
	p := &pods{t: t, built: make([]byte, tarEnd), holds: func(_ context.Context, phase string) {
		select {
		case <-through[phase]:
		case <-all:
		}
	}}
	s := &Sandbox{Pods: p, Dir: t.TempDir(), AtOnce: 2}
	var doing sync.WaitGroup
	check := func(j SpecJob, fakes int) {
		doing.Go(func() {
			if card, err := s.SpecCheck(t.Context(), j); err != nil || card.Base != j.Base || len(card.Fakes) != fakes {
				t.Errorf("card %+v, %v, want one with %d fakes on %s", card, err, fakes, j.Base)
			}
		})
	}
	ends := sync.OnceFunc(func() { close(all); doing.Wait() })
	defer ends()
	// inLine are the turns of a base's build and of the hand-in's runs, if they are below ten, and
	// otherwise ten more than those of the spec checks' runs.
	stands := func(when string, pods int, inLine ...int64) {
		t.Helper()
		for i, turn := range inLine {
			if turn > 10 {
				inLine[i] += specChecks - 10
			}
		}
		soon(t, fmt.Sprintf("%s there were %d pods, and in line those with the turns %v", when, pods, inLine), func() bool {
			return len(p.claimed()) == pods && slices.Equal(s.places.turns(), inLine)
		})
		if t.Failed() {
			t.Fatalf("there are %d pods, and in line those with the turns %v", len(p.claimed()), s.places.turns())
		}
	}
	is := func(phase string) { // one that is at work gets through
		t.Helper()
		select {
		case through[phase] <- struct{}{}:
		case <-time.After(40 * time.Second):
			t.Fatalf("no pod is at work on %s", phase)
		}
	}
	check(early, 2)
	stands("while its base is compiled", 1)
	is(PhaseBuild)
	stands("with two of its runs at work", 3, 13)
	check(late, 1)
	stands("with the late one", 3, 13, 14, 15)
	check(last, 2)
	stands("with the last one, which has a base to compile", 3, 0, 13, 14, 15)
	doing.Go(func() {
		if res, err := s.Run(t.Context(), handin); err != nil || !res.Verdict.Passed {
			t.Errorf("the hand-in has %+v, %v", res.Verdict, err)
		}
	})
	stands("with the hand-in", 3, 0, 1, 13, 14, 15)
	is(PhaseFake)
	stands("with one of the early one's fakes through", 4, 1, 13, 14, 15)
	is(PhaseBuild)
	stands("with the last one's base compiled, and the gates at work", 5, 1, 13, 14, 15, 16, 17, 17)
	is(PhaseSpec)
	stands("with the early one's run on the base through, and the run with coverage at work", 6, 13, 14, 15, 16, 17, 17)
	is(PhaseGates)
	stands("with the hand-in through the gates", 7, 1, 14, 15, 16, 17, 17)
	ends()
	var got []string
	for _, pd := range p.claimed()[:7] {
		who := pd.phase
		if pd.job.Base == late.Base {
			who = "late " + who
		}
		got = append(got, who)
	}
	slices.Sort(got[1:3]) // these two began at the same time
	if want := []string{PhaseBuild, PhaseFake, PhaseSpec, "late " + PhaseBuild, PhaseGates, PhaseCoverage, PhaseFake}; !slices.Equal(got, want) {
		t.Errorf("the pods were for %q, want %q", got, want)
	}
}

// Two spec checks that begin at the same time on the same base compile it once.
func TestSandboxCompilesOnceForBoth(t *testing.T) {
	j := specJob(t)
	p := &pods{t: t, built: make([]byte, tarEnd)}
	s := &Sandbox{Pods: p, Dir: t.TempDir(), AtOnce: 4}
	p.holds = func(_ context.Context, phase string) {
		if phase == PhaseBuild {
			soon(t, "the other one waits for what this one compiles", func() bool { return len(s.builds.turns()) == 1 })
		}
	}
	var both sync.WaitGroup
	for range 2 {
		both.Go(func() {
			if card, err := s.SpecCheck(t.Context(), j); err != nil || len(card.Fakes) != 2 {
				t.Errorf("card %+v, %v", card, err)
			}
		})
	}
	both.Wait()
	var phases []string
	for _, pd := range p.claimed() {
		phases = append(phases, pd.phase)
	}
	slices.Sort(phases)
	if want := []string{PhaseBuild, PhaseFake, PhaseFake, PhaseFake, PhaseFake, PhaseSpec, PhaseSpec}; !slices.Equal(phases, want) {
		t.Errorf("the pods were for %q, want %q", phases, want)
	}
}
