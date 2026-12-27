package checker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// A pod is gone with its check if it got all of that and no whole answer came back. Anything
// else that goes wrong isn't what the hand-in did.
func TestSendGone(t *testing.T) {
	t.Parallel()
	goes := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	hangs := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	half := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	says := func(status int, res response) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, res) }
	}
	for name, c := range map[string]struct {
		early   bool // it doesn't take in the check first
		does    http.HandlerFunc
		timeout time.Duration // of the spec: its pod lives checkAllowance longer
		stop    time.Duration // when whoever waits for the answer goes, if at all
		gone    bool
		after   time.Duration
	}{
		"it goes before it has the check":     {early: true, does: goes},
		"it goes with the check":              {does: goes, gone: true},
		"it goes in its answer":               {does: half(200, `{"verdict":`), gone: true},
		"it goes while it says what is wrong": {does: half(500, `{"error":`), gone: true},
		"it says what is wrong":               {does: says(500, response{Error: "no git"})},
		"it answers with nothing":             {does: func(http.ResponseWriter, *http.Request) {}},
		"it answers with another thing":       {does: says(200, response{Rerun: &problems.RerunReport{}})},
		"it never answers":                    {does: hangs, timeout: 300*time.Millisecond - checkAllowance, gone: true, after: 300 * time.Millisecond},
		"nobody waits for it":                 {does: hangs, stop: 300 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if c.stop > 0 {
				var cancel func()
				ctx, cancel = context.WithTimeout(ctx, c.stop)
				defer cancel()
			}
			pod := servedBy(func(w http.ResponseWriter, r *http.Request) {
				if !c.early {
					_, _ = io.Copy(io.Discard, r.Body)
				}
				c.does(w, r)
			})
			pack := []byte("a pack")
			if c.early {
				pack = make([]byte, 32<<20) // more than a connection takes in before anyone reads from it
			}
			_, err := (&Sandbox{Pods: pod}).call(ctx, c.timeout, request{Phase: PhaseGates}, specBase{pack: pack}, nil)
			if err == nil {
				t.Fatal("no error")
			}
			var gone *goneError
			if errors.As(err, &gone) != c.gone {
				t.Fatalf("gone %v: %v", !c.gone, err)
			}
			if c.gone && (gone.after != c.after || gone.times != 1) {
				t.Errorf("%+v, want it to go after %v", gone, c.after)
			}
		})
	}
}

// late is a Pods and its executor. It notes when the one began to look for a pod, and when a call
// to the other is over at the latest.
type late struct{ claimed, ends time.Time }

func (l *late) Claim(context.Context, time.Duration) (string, func(), error) {
	l.claimed = time.Now()
	return "http://pod.example", func() {}, nil
}

func (l *late) RoundTrip(r *http.Request) (*http.Response, error) {
	l.ends, _ = r.Context().Deadline()
	return nil, errors.New("nobody there")
}

// A call may take as long as its pod lives by itself, and that begins when the pod is claimed,
// not once it is there.
func TestSendEndsWithItsPod(t *testing.T) {
	t.Parallel()
	l, began := &late{}, time.Now()
	if _, err := (&Sandbox{Pods: l, HTTP: &http.Client{Transport: l}}).call(t.Context(), time.Hour, request{Phase: PhaseGates}, specBase{}, nil); err == nil {
		t.Fatal("no error")
	}
	if most := time.Hour + checkAllowance; l.ends.Before(began.Add(most)) || l.ends.After(l.claimed.Add(most)) {
		t.Errorf("claimed after %s, and over after %s at the latest, want %s", l.claimed.Sub(began), l.ends.Sub(began), most)
	}
}

// A pod that goes away gets two more tries, and the last error says how many there were. What
// went wrong otherwise, or took all its time, isn't tried again.
func TestAgain(t *testing.T) {
	t.Parallel()
	other := errors.New("no git")
	went, late := func() error { return &goneError{err: io.EOF} }, func() error { return &goneError{err: io.EOF, after: time.Hour} }
	for name, c := range map[string]struct {
		errs  []error
		calls int
		why   string // of the hand-in, if that is what it was
	}{
		"it works":                 {errs: []error{nil}, calls: 1},
		"it works the third time":  {errs: []error{went(), went(), nil}, calls: 3},
		"it always goes":           {errs: []error{went(), went(), went(), nil}, calls: 3, why: "it ended the machine that its tests ran on, each of the 3 times that they were tried, as a change does that takes more memory or disk than there is"},
		"it never answers":         {errs: []error{late(), nil}, calls: 1, why: "it stopped the check that it was in: the machine that its tests ran on gave no answer for 1h0m0s, though each step there has a time limit of its own"},
		"it goes, then no answer":  {errs: []error{went(), late(), nil}, calls: 2, why: "it stopped the check that it was in: the machine that its tests ran on gave no answer for 1h0m0s, though each step there has a time limit of its own"},
		"something else is wrong":  {errs: []error{other, nil}, calls: 1},
		"it goes, then it's wrong": {errs: []error{went(), other, nil}, calls: 2},
	} {
		calls := 0
		res, err := again(t.Context(), func() (response, error) {
			calls++
			return response{Error: "the answer"}, c.errs[calls-1]
		})
		why := ""
		var gone *goneError
		if errors.As(err, &gone) {
			why = gone.why()
		}
		if calls != c.calls || why != c.why || !errors.Is(err, errors.Unwrap(c.errs[calls-1])) && why != "" || why == "" && !errors.Is(err, c.errs[calls-1]) {
			t.Errorf("%s: %d calls, then %v: %q, want %d and %q", name, calls, err, why, c.calls, c.why)
		}
		if err == nil && res.Error != "the answer" {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

// endless is what a gate, or a finding, says of a hand-in that ended all its pods.
const endless = "it ended the machine that its tests ran on, each of the 3 times that they were tried, as a change does that takes more memory or disk than there is"

// A fake that ends each pod that it is in has a place on the lock card all the same, as one that says
// nothing about the tests, and the others have theirs. One pod that goes away changes nothing.
func TestFakeEndsItsPods(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		ends     int // how many pods of the first fake go away
		untested bool
	}{"two of its pods": {2, false}, "each of its pods": {3, true}} {
		fakes := 0
		p := &pods{t: t, ends: func(pd *pod) bool {
			if pd.phase == PhaseFake {
				fakes++
			}
			return pd.phase == PhaseFake && fakes <= c.ends
		}}
		card, err := (&Sandbox{Pods: p}).SpecCheck(t.Context(), j)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := c.ends + 2 - map[bool]int{true: 1}[c.untested]; fakes != n {
			t.Errorf("%s: %d pods for two fakes, want %d", name, fakes, n)
		}
		if !c.untested {
			if !sameCard(t, card, local) {
				t.Errorf("%s: another card than without", name)
			}
			continue
		}
		first, second := card.Fakes[0], card.Fakes[1]
		if first.Caught || !first.Untested || first.Gate != problems.GateMustPass || first.Detail != endless || first.Patch != local.Fakes[0].Patch {
			t.Errorf("%s: the fake is %+v", name, first)
		}
		if !second.Caught || second.Untested {
			t.Errorf("%s: the other fake is %+v", name, second)
		}
		i := slices.IndexFunc(card.Findings, func(f problems.Finding) bool { return f.Kind == problems.FindFakeUntested })
		if i < 0 || card.Findings[i].Subject != "hard-coded" || card.Findings[i].Blocks ||
			card.Findings[i].Detail != "Fake hard-coded never got to the end of its check, so it doesn't test the tests: "+endless+"." {
			t.Errorf("%s: findings %+v", name, card.Findings)
		}
	}
}

// A change that ends each pod that it is in fails its check, with the reason, once a pod
// without it did its work. If that goes away too, the check couldn't run.
func TestHandInEndsItsPods(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, true)
	for name, c := range map[string]struct {
		ends    map[string]int // how many pods of a phase go away
		pods    []string
		outcome []string
		err     bool
	}{
		"its first pod": {ends: map[string]int{PhaseGates: 1}, pods: []string{PhaseGates, PhaseGates, PhaseRerun, PhaseHoldout, PhaseCoverage},
			outcome: []string{"apply: true", "scope: true", "dependencies: true", "must-pass: true", "keep-passing: true", "rerun: true", "holdout: true"}},
		"each of them": {ends: map[string]int{PhaseGates: 9}, pods: []string{PhaseGates, PhaseGates, PhaseGates, PhaseBuild},
			outcome: []string{"must-pass: false"}},
		"each of its second run": {ends: map[string]int{PhaseRerun: 9}, pods: []string{PhaseGates, PhaseRerun, PhaseRerun, PhaseRerun, PhaseBuild},
			outcome: []string{"apply: true", "scope: true", "dependencies: true", "must-pass: true", "keep-passing: true", "rerun: false"}},
		"each with the hidden tests": {ends: map[string]int{PhaseHoldout: 9}, pods: []string{PhaseGates, PhaseRerun, PhaseHoldout, PhaseHoldout, PhaseHoldout, PhaseBuild},
			outcome: []string{"apply: true", "scope: true", "dependencies: true", "must-pass: true", "keep-passing: true", "rerun: true", "holdout: false"}},
		"each of them, and the one without it": {ends: map[string]int{PhaseGates: 9, PhaseBuild: 9},
			pods: []string{PhaseGates, PhaseGates, PhaseGates, PhaseBuild}, err: true},
		"each of its second run, and the one without it": {ends: map[string]int{PhaseRerun: 9, PhaseBuild: 9},
			pods: []string{PhaseGates, PhaseRerun, PhaseRerun, PhaseRerun, PhaseBuild}, err: true},
		"each with the hidden tests, and the one without it": {ends: map[string]int{PhaseHoldout: 9, PhaseBuild: 9},
			pods: []string{PhaseGates, PhaseRerun, PhaseHoldout, PhaseHoldout, PhaseHoldout, PhaseBuild}, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			went := map[string]int{}
			p := &pods{t: t, exec: func() *Exec { return &Exec{Dir: t.TempDir(), GoCache: t.TempDir()} }, ends: func(pd *pod) bool {
				went[pd.phase]++
				return went[pd.phase] <= c.ends[pd.phase]
			}}
			res, err := (&Sandbox{Pods: p, Dir: t.TempDir()}).Run(t.Context(), j)
			var phases []string
			for _, pd := range p.claimed() {
				phases = append(phases, pd.phase)
				if !pd.released {
					t.Errorf("the pod for %s is still there", pd.phase)
				}
			}
			if !slices.Equal(phases, c.pods) {
				t.Errorf("pods for %v, want %v", phases, c.pods)
			}
			if c.err {
				if err == nil || !strings.Contains(err.Error(), "nor does a pod without the hand-in work now") || res.Verdict != nil {
					t.Fatalf("%+v %v", res.Verdict, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			v := res.Verdict
			var gates []string
			for _, g := range v.Gates {
				gates = append(gates, g.Name+": "+map[bool]string{true: "true", false: "false"}[g.Passed])
			}
			last, hidden := v.Gates[len(v.Gates)-1], v.Gates[len(v.Gates)-1].Name == problems.GateHoldout
			if !slices.Equal(gates, c.outcome) || v.Passed != last.Passed || v.Unfinished != (!v.Passed && !hidden) {
				t.Errorf("gates %v, passed %v, unfinished %v, want %v", gates, v.Passed, v.Unfinished, c.outcome)
			}
			says := last.Detail
			if hidden { // whoever made the hand-in learns no more than that it failed them
				if (says == "") != v.Passed || strings.Contains(says, "machine") {
					t.Errorf("of the hidden tests the verdict says %q", says)
				}
				says = res.Hidden.Detail
			}
			if want := map[bool]string{false: endless}[v.Passed]; says != want {
				t.Errorf("it says %q", says)
			}
			if v.Task != "t1" || v.Problem != "p1" || v.Spec.SHA256 != j.Spec.SHA256 || len(v.Spec.Tests) != 1 || v.Head == "" || v.Base == "" ||
				v.Patch.SHA256 == "" || v.Runner.Kind != "sandbox" || v.Holdout == nil || v.Holdout.Ran != hidden || v.Holdout.Passed != v.Passed || (res.Hidden != nil) != hidden {
				t.Errorf("the verdict is %+v", v)
			}
		})
	}
}
