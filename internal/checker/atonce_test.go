package checker

import (
	"cmp"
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

// Jobs are done in their order, and only as many of them at a time as may be. Whoever has
// them done hears of each one that is over while some are left.
func TestEach(t *testing.T) {
	for _, c := range []struct {
		jobs, atOnce, most int
		takes              time.Duration // when each takes a minute
	}{
		{jobs: 0, atOnce: 2, most: 0}, {jobs: 1, atOnce: 4, most: 1, takes: time.Minute},
		{jobs: 5, atOnce: 0, most: 1, takes: 5 * time.Minute}, {jobs: 5, atOnce: 1, most: 1, takes: 5 * time.Minute},
		{jobs: 5, atOnce: 2, most: 2, takes: 3 * time.Minute}, {jobs: 5, atOnce: 9, most: 5, takes: time.Minute},
	} {
		t.Run(fmt.Sprintf("%d jobs, %d at once", c.jobs, c.atOnce), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var now, most int
				var began, through []int
				jobs := make([]func(context.Context) error, c.jobs)
				for i := range jobs {
					jobs[i] = func(context.Context) error {
						mu.Lock()
						began = append(began, i)
						now++
						most = max(most, now)
						mu.Unlock()
						time.Sleep(time.Minute)
						mu.Lock()
						now--
						mu.Unlock()
						return nil
					}
				}
				start := time.Now()
				if err := each(t.Context(), c.atOnce, jobs, func(n int) { through = append(through, n) }); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start); took != c.takes || most != c.most {
					t.Errorf("it took %s with %d at a time, want %s with %d", took, most, c.takes, c.most)
				}
				var all, want []int
				for i := range c.jobs {
					if all = append(all, i); i > 0 {
						want = append(want, i)
					}
				}
				if c.atOnce > 1 { // those that begin at the same moment do so in any order
					slices.Sort(began)
				}
				if !slices.Equal(began, all) {
					t.Errorf("it did %v", began)
				}
				if !slices.Equal(through, want) {
					t.Errorf("it said that %v were through, want %v", through, want)
				}
			})
		})
	}
}

// What one can't do is left to the others. So nothing is lost over one pod that doesn't get
// ready, and only what the last one can't do ends it. One by one is how it goes if nobody
// says how many at a time.
func TestEachLeavesJobs(t *testing.T) {
	for name, c := range map[string]struct {
		fails  func(job, try int) bool
		did    string // by when it began
		takes  time.Duration
		err    string
		atOnce int
	}{
		"none":             {fails: func(int, int) bool { return false }, did: "0 1 2 3", takes: 6 * time.Minute, atOnce: 2},
		"one, once":        {fails: func(job, try int) bool { return job == 1 && try == 1 }, did: "0 1 2 3 1", takes: 10*time.Minute + 30*time.Second, atOnce: 2},
		"the last, once":   {fails: func(job, try int) bool { return job == 3 && try == 1 }, did: "0 1 2 3 3", takes: 10 * time.Minute, atOnce: 2},
		"the first":        {fails: func(job, _ int) bool { return job == 0 }, did: "0 1 2 3 0", takes: 10*time.Minute + 30*time.Second, err: "job 0", atOnce: 2},
		"the last":         {fails: func(job, _ int) bool { return job == 3 }, did: "0 1 2 3 3", takes: 10 * time.Minute, err: "job 3", atOnce: 2},
		"each one of them": {fails: func(int, int) bool { return true }, did: "0 1", takes: 2 * time.Minute, err: "job 1", atOnce: 2},
		"none, one by one": {fails: func(int, int) bool { return false }, did: "0 1 2 3", takes: 10*time.Minute + 30*time.Second},
		"one, one by one":  {fails: func(job, _ int) bool { return job == 1 }, did: "0 1", takes: 3*time.Minute + 30*time.Second, err: "job 1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var mu sync.Mutex
				var did []string
				tries := map[int]int{}
				jobs := make([]func(context.Context) error, 4)
				for i, takes := range []time.Duration{90 * time.Second, 2 * time.Minute, 3 * time.Minute, 4 * time.Minute} {
					jobs[i] = func(context.Context) error {
						mu.Lock()
						did = append(did, fmt.Sprintf("%06.0f %d", time.Since(start).Seconds(), i))
						tries[i]++
						fails := c.fails(i, tries[i])
						mu.Unlock()
						time.Sleep(takes)
						if fails {
							return fmt.Errorf("job %d", i)
						}
						return nil
					}
				}
				err := each(t.Context(), c.atOnce, jobs, func(int) {})
				if said := fmt.Sprint(err); said != cmp.Or(c.err, "<nil>") || time.Since(start) != c.takes {
					t.Errorf("it ended with %v after %s, want %q after %s", err, time.Since(start), c.err, c.takes)
				}
				slices.Sort(did)
				for i := range did {
					did[i] = did[i][len(did[i])-1:]
				}
				if got := strings.Join(did, " "); got != c.did {
					t.Errorf("it did %s, want %s", got, c.did)
				}
			})
		})
	}
}

// few are pods of which only so many get ready at the same time.
type few struct {
	Pods
	ready    int
	mu       sync.Mutex
	at, most int // work now, and did at the same moment
}

func (f *few) Claim(ctx context.Context, lifetime time.Duration) (string, func(), error) {
	f.mu.Lock()
	if f.at == f.ready {
		f.mu.Unlock()
		return "", nil, errors.New("no sandbox became ready")
	}
	f.at++
	f.most = max(f.most, f.at)
	f.mu.Unlock()
	url, release, err := f.Pods.Claim(ctx, lifetime)
	return url, func() {
		release()
		f.mu.Lock()
		f.at--
		f.mu.Unlock()
	}, err
}

func (f *few) together() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.most
}

// A spec check with several pods at a time makes the same card, also when fewer of them
// get ready. The one that compiles the base goes first in any case, since the others start
// off with that.
func TestSandboxAtOnce(t *testing.T) {
	j := specJob(t)
	one, err := (&Sandbox{Pods: &pods{t: t}}).SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	for _, ready := range []int{3, 2, 1} {
		p := &pods{t: t}
		f := &few{Pods: p, ready: ready}
		p.answer = func(phase string, _ *int, _ *response) {
			// Each waits until as many are there as get ready, or were for a moment.
			for start := time.Now(); phase != PhaseBuild && f.together() < ready; time.Sleep(time.Millisecond) {
				if time.Since(start) > 20*time.Second {
					t.Errorf("only %d of %d pods were at work at the same time", f.together(), ready)
					return
				}
			}
		}
		var steps []int
		j.Step = func(step, of int) {
			if of != 3 {
				t.Errorf("it is at step %d of %d", step, of)
			}
			steps = append(steps, step)
		}
		card, err := (&Sandbox{Pods: f, AtOnce: 3}).SpecCheck(t.Context(), j)
		if err != nil {
			t.Fatal(err)
		}
		if !sameCard(t, card, one) {
			t.Errorf("with %d pods ready the card is %+v, want %+v", ready, card, one)
		}
		if !slices.Equal(steps, []int{1, 2, 3}) {
			t.Errorf("with %d pods ready it told steps %v", ready, steps)
		}
		if got := p.claimed(); got[0].phase != PhaseBuild || !got[0].released || len(got) != 4 {
			t.Errorf("with %d pods ready it took %d, the first one for %s", ready, len(got), got[0].phase)
		}
	}
	vs, err := (&Sandbox{Pods: &pods{t: t}, AtOnce: 2}).TryFakes(t.Context(), j)
	if err != nil || len(vs) != 2 || !vs[0].Passed || vs[1].Passed || vs[0].Patch.SHA256 != sha(string(j.Fakes[0].Patch)) {
		t.Errorf("trying fakes: %+v, %v", vs, err)
	}
}
