package checker

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// luck has j's repository get a test that isn't the task's, TestLuck, and pull request 1
// change calc/double.go to pull on top of that. What comes back says how the test's next runs
// come out: "pass" or "fail" each, and pass after the last. The hand-in has no part in that,
// as with a machine that stalls.
func luck(t *testing.T, j Job, pull string) func(runs ...string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "runs")
	writeFile(t, j.Repo, "calc/luck_test.go", fmt.Sprintf(`package calc

import (
	"os"
	"strings"
	"testing"
)

func TestLuck(t *testing.T) {
	b, err := os.ReadFile(%q)
	if err != nil {
		t.Fatal(err)
	}
	now, next, _ := strings.Cut(string(b), " ")
	if err := os.WriteFile(%q, []byte(next), 0o644); err != nil {
		t.Fatal(err)
	}
	if now == "fail" {
		t.Fatal("the machine stalled")
	}
}
`, file, file))
	git(t, j.Repo, "add", "-A")
	git(t, j.Repo, "commit", "-q", "-m", "a test that fails now and then")
	pullRequest(t, j.Repo, 1, pull)
	return func(runs ...string) {
		if err := os.WriteFile(file, []byte(strings.Join(runs, " ")), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// If tests that aren't the task's are all that a hand-in fails, they may have failed by luck.
// So all tests run once more, in a fresh pod, and what they do then counts. That goes for the
// gates and for the second run of the tests.
func TestSandboxSecondLook(t *testing.T) {
	t.Parallel()
	const lucky = "failed in a first run, and passed in the next: ./calc TestLuck"
	for name, c := range map[string]struct {
		pull   string
		runs   string   // how TestLuck comes out, one after the other
		pods   []string // the pods' phases
		failed string   // the gate that it fails
		detail map[string]string
		others int
	}{
		"nothing fails": {rightDouble, "", []string{PhaseGates, PhaseRerun, PhaseCoverage}, "", nil, 0},
		"it fails once": {rightDouble, "fail", []string{PhaseGates, PhaseGates, PhaseRerun, PhaseCoverage}, "",
			map[string]string{problems.GateKeepPassing: lucky, problems.GateRerun: ""}, 1},
		"it fails twice": {rightDouble, "fail fail", []string{PhaseGates, PhaseGates}, problems.GateKeepPassing,
			map[string]string{problems.GateKeepPassing: "./calc: TestLuck failed"}, 1},
		"it fails when the tests run again": {rightDouble, "pass fail", []string{PhaseGates, PhaseRerun, PhaseRerun, PhaseCoverage}, "",
			map[string]string{problems.GateKeepPassing: "", problems.GateRerun: lucky}, 1},
		"it fails twice when the tests run again": {rightDouble, "pass fail fail", []string{PhaseGates, PhaseRerun, PhaseRerun}, problems.GateRerun, nil, 0},
		"it fails once in each":                   {rightDouble, "fail pass fail", []string{PhaseGates, PhaseGates, PhaseRerun, PhaseRerun, PhaseCoverage}, "", map[string]string{problems.GateKeepPassing: lucky, problems.GateRerun: lucky}, 2},
		"the task's test fails too":               {wrongDouble, "fail", []string{PhaseGates}, problems.GateMustPass, nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := sandboxJob(t, c.pull, false)
			next := luck(t, j, c.pull)
			next(strings.Fields(c.runs)...)
			p := &pods{t: t}
			res, err := (&Sandbox{Pods: p}).Run(t.Context(), j)
			if err != nil {
				t.Fatal(err)
			}
			v := res.Verdict
			var phases []string
			for _, pd := range p.claimed() {
				phases = append(phases, pd.phase)
				if !pd.released || pd.phase == PhaseGates && !pd.job.PullRequest {
					t.Errorf("a pod %+v", pd)
				}
			}
			if !slices.Equal(phases, c.pods) {
				t.Errorf("the pods did %q, want %q", phases, c.pods)
			}
			failed := ""
			for _, g := range v.Gates {
				if !g.Passed && failed == "" {
					failed = g.Name
				}
				if want, ok := c.detail[g.Name]; ok && g.Detail != want {
					t.Errorf("gate %s says %q, want %q", g.Name, g.Detail, want)
				}
			}
			if v.Passed != (c.failed == "") || failed != c.failed || len(v.Others) != c.others || v.Head != git(t, j.Repo, "rev-parse", j.Head) || (v.Coverage != nil) != v.Passed {
				t.Errorf("the verdict is %+v", v)
			}
			for _, o := range v.Others {
				if o.Package != "./calc" || o.Test != "TestLuck" || o.Result != "fail" || !strings.Contains(o.Output, "the machine stalled") {
					t.Errorf("it says %+v of the test that failed", o)
				}
			}
		})
	}
}

// With several pods at a time the run with coverage goes on beside each run of the tests.
func TestSandboxSecondLookBeside(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, false)
	next := luck(t, j, rightDouble)
	next("pass", "fail")
	reruns := make(chan string, 2)
	p := &pods{t: t, answer: func(phase string, _ *int, _ *response) {
		if phase == PhaseRerun {
			reruns <- phase
		}
	}}
	p.holds = func(ctx context.Context, phase string) {
		for range cap(reruns) {
			if phase != PhaseCoverage {
				return
			}
			select {
			case <-reruns:
			case <-ctx.Done():
				t.Error("the run with coverage was called off")
			}
		}
	}
	res, err := (&Sandbox{Pods: p, AtOnce: 2}).Run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	var phases []string
	for _, pd := range p.claimed() {
		phases = append(phases, pd.phase)
	}
	slices.Sort(phases)
	if v := res.Verdict; !v.Passed || v.Coverage == nil || len(v.Others) != 1 || !slices.Equal(phases, []string{PhaseCoverage, PhaseGates, PhaseRerun, PhaseRerun}) {
		t.Errorf("after the pods %q the verdict is %+v", phases, v)
	}
}
