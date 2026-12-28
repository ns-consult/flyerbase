package checker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// pod is one claimed check executor and what it was sent.
type pod struct {
	lifetime time.Duration
	phase    string
	job      request
	entries  []string
	released bool
}

// pods hands out a fresh in-process check executor for each claim, and
// keeps what each was sent. answer, when set, changes what an executor
// answers, as a pod the hand-in's code took over could.
type pods struct {
	t      *testing.T
	mu     sync.Mutex
	got    []*pod
	answer func(phase string, status *int, res *response)
	exec   func() *Exec                            // each one's executor, instead of one in a new directory
	ends   func(*pod) bool                         // whether one goes away with the check that it has
	gone   func(*pod)                              // called once one is released
	holds  func(ctx context.Context, phase string) // called before one begins with its check, whose caller's ctx is
	built  []byte                                  // what one that compiles a base answers, instead of doing it
	said   map[string]response                     // what one answers in a phase, instead of checking anything
}

func (p *pods) Claim(_ context.Context, lifetime time.Duration) (string, func(), error) {
	e := &Exec{Dir: p.t.TempDir()}
	if p.exec != nil {
		e = p.exec()
	}
	pd := &pod{lifetime: lifetime}
	p.mu.Lock()
	p.got = append(p.got, pd)
	answer := p.answer
	p.mu.Unlock()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pd.entries, pd.job = tarEntries(p.t, body)
		pd.phase = pd.job.Phase
		if p.ends != nil && p.ends(pd) {
			panic(http.ErrAbortHandler)
		}
		if p.holds != nil {
			p.holds(r.Context(), pd.phase)
		}
		if pd.phase == PhaseBuild && p.built != nil {
			_, _ = w.Write(p.built)
			return
		}
		if res, ok := p.said[pd.phase]; ok {
			writeJSON(w, http.StatusOK, res)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		e.Handler().ServeHTTP(rec, r)
		if answer == nil {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		var res response
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			p.t.Errorf("the executor's answer: %v", err)
		}
		status := rec.Code
		answer(pd.phase, &status, &res)
		writeJSON(w, status, res)
	}))
	// With a trailing slash, as another Pods may give it.
	return srv.URL + "/", func() {
		pd.released = true
		srv.Close()
		if p.gone != nil {
			p.gone(pd)
		}
	}, nil
}

func (p *pods) claimed() []*pod {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// jobTar is a check's whole tar stream, as a pod gets it.
func jobTar(req request, pack, patch []byte, files map[string][]byte) ([]byte, error) {
	job, size, err := tarJob(req, pack, patch, files)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(job)
	if err == nil && int64(len(b)) != size {
		err = fmt.Errorf("it says that it has %d bytes, and has %d", size, len(b))
	}
	return append(b, make([]byte, tarEnd)...), err
}

// tarEntries lists a check's tar entries, and its job.json.
func tarEntries(t *testing.T, body []byte) ([]string, request) {
	t.Helper()
	var names []string
	var job request
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, job
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, hdr.Name)
		if hdr.Name == entryJob {
			if err := json.NewDecoder(tr).Decode(&job); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// sandboxJob is a check of pull request 1, which changes calc/double.go to
// pull, against the spec of the checker's tests, pinning their holdout
// when holdout is set.
func sandboxJob(t *testing.T, pull string, holdout bool) Job {
	t.Helper()
	remote := newRemote(t, map[int]string{1: pull})
	dir := t.TempDir()
	pin := ""
	if holdout {
		pin = sha(holdoutBody("t1"))
	}
	file, err := writeFiles(filepath.Join(dir, "spec"), desk.SpecFile, specBody("t1", pin),
		map[string]any{"tests/double_test.go": lockedTest})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := problems.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	j := Job{Spec: spec, Repo: remote, Base: "main", Head: "refs/pull/1/head", Protected: []string{"problems/**"}}
	if holdout {
		file, err := writeFiles(filepath.Join(dir, "holdout"), HoldoutFile, holdoutBody("t1"),
			map[string]any{"hidden/hidden_test.go": hiddenTest})
		if err != nil {
			t.Fatal(err)
		}
		h, err := problems.LoadHoldout(file)
		if err != nil {
			t.Fatal(err)
		}
		j.Holdout = &h
	}
	return j
}

// timings are the durations go test prints, such as "(0.01s)", which
// differ from run to run.
var timings = regexp.MustCompile(`\(\d+\.\d+s\)`)

// untimed is tests without their timings.
func untimed(tests []problems.TestResult) []problems.TestResult {
	out := slices.Clone(tests)
	for i := range out {
		out[i].Elapsed, out[i].Output = 0, timings.ReplaceAllString(out[i].Output, "(…s)")
	}
	return out
}

// same reports whether two verdicts say the same, wherever and whenever
// they ran, however long their tests took.
func same(t *testing.T, a, b *problems.Verdict) bool {
	t.Helper()
	var js [2]string
	for i, v := range []*problems.Verdict{a, b} {
		w := *v
		w.Started, w.Finished, w.Runner.Kind = time.Time{}, time.Time{}, ""
		w.Tests, w.Others, w.Rerun = untimed(v.Tests), untimed(v.Others), untimed(v.Rerun)
		j, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		js[i] = string(j)
	}
	if js[0] != js[1] {
		t.Logf("%s\n%s", js[0], js[1])
	}
	return js[0] == js[1]
}

func sameReport(t *testing.T, a, b *problems.HoldoutReport) bool {
	t.Helper()
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.Tests, y.Tests = untimed(a.Tests), untimed(b.Tests)
	jx, _ := json.Marshal(x)
	jy, _ := json.Marshal(y)
	if string(jx) != string(jy) {
		t.Logf("%s\n%s", jx, jy)
	}
	return string(jx) == string(jy)
}

func TestSandboxChecksAsLocalDoes(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		pull           string
		holdout        bool
		passed, hidden bool     // the verdict, and whether hidden tests ran
		last           string   // the last gate it got to
		protected      []string // paths no hand-in may change
		alone          bool     // whether it leaves out the locked test
	}{
		"a fix":                        {rightDouble, true, true, true, problems.GateHoldout, nil, false},
		"a fix with a special case":    {knownDouble, true, true, true, problems.GateHoldout, nil, false},
		"a fake":                       {fakeDouble, true, false, true, problems.GateHoldout, nil, false},
		"a wrong hand-in":              {wrongDouble, true, false, false, problems.GateKeepPassing, nil, false},
		"one that writes its own pass": {forgedDouble, true, false, false, problems.GateRerun, nil, false},
		"a fix with no holdout":        {rightDouble, false, true, false, problems.GateRerun, nil, false},
		"a wrong one with no holdout":  {wrongDouble, false, false, false, problems.GateKeepPassing, nil, false},
		"a fix to a protected path":    {rightDouble, true, false, false, problems.GateScope, []string{"calc/**"}, false},
		"a fix without the tests":      {rightDouble, true, false, false, problems.GateScope, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := sandboxJob(t, c.pull, c.holdout)
			j.Protected = c.protected
			if c.alone {
				onPull(t, j.Repo, 1, "calc/double_test.go", "")
			}
			local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.Run(ctx, j)
			if err != nil {
				t.Fatal(err)
			}
			p := &pods{t: t}
			res, err := (&Sandbox{Pods: p}).Run(ctx, j)
			if err != nil {
				t.Fatal(err)
			}
			v := res.Verdict
			head := git(t, j.Repo, "rev-parse", j.Head)
			if v.Passed != c.passed || v.Gates[len(v.Gates)-1].Name != c.last || v.Runner.Kind != "sandbox" || v.Head != head || !same(t, v, local.Verdict) {
				t.Fatalf("verdict %+v, want %+v", v, local.Verdict)
			}
			// What a reviewer reads first is from the first pod, and what no
			// test runs from the last.
			if (v.Coverage != nil) != c.passed {
				t.Errorf("coverage: %+v", v.Coverage)
			}
			if c.pull == knownDouble {
				var places []string
				for _, p := range v.ReadFirst {
					places = append(places, p.Where()+" "+p.Why)
				}
				if v.CoverageText() != "The tests run 2 of its 3 new statements." || !slices.Equal(places, []string{"calc/double.go:5 compares with 1200", "calc/double.go:6 no test runs it"}) {
					t.Errorf("%s, to read first: %q", v.CoverageText(), places)
				}
			}
			if (res.Hidden != nil) != c.hidden || !sameReport(t, res.Hidden, local.Hidden) || res.Hidden != v.HoldoutReport() {
				t.Fatalf("report %+v, want %+v", res.Hidden, local.Hidden)
			}

			// The gates ran in a pod of their own. The second run of the
			// tests had a fresh one, and so had the hidden tests and the run
			// with coverage, each only for a hand-in that had passed until
			// then. Only the hidden tests' pod got the holdout.
			got := p.claimed()
			want := []string{PhaseGates}
			if c.last == problems.GateRerun || c.hidden {
				want = append(want, PhaseRerun)
			}
			if c.hidden {
				want = append(want, PhaseHoldout)
			}
			if c.passed {
				want = append(want, PhaseCoverage)
			}
			if len(got) != len(want) {
				t.Fatalf("%d pods, want %d", len(got), len(want))
			}
			for i, pd := range got {
				hidden := slices.ContainsFunc(pd.entries, func(e string) bool { return strings.HasPrefix(e, dirHoldout+"/") })
				lifetime := 2*time.Minute + checkAllowance
				if pd.phase == PhaseGates { // the must-pass tests by themselves, and all tests
					lifetime += 2 * time.Minute
				}
				if pd.phase != want[i] || hidden != (pd.phase == PhaseHoldout) || !pd.released || pd.lifetime != lifetime ||
					pd.job.PullRequest != (pd.phase == PhaseGates) {
					t.Errorf("pod %d: %+v", i, pd)
				}
				if !slices.Contains(pd.entries, "spec/tests/double_test.go") || !slices.Contains(pd.entries, "spec/task.yaml") ||
					!slices.Equal(pd.entries[:3], []string{entryJob, entryPack, entryPatch}) || !slices.IsSorted(pd.entries[3:]) {
					t.Errorf("pod %d got %v", i, pd.entries)
				}
			}
		})
	}
}

// The second run gets to know which tests skipped in the first, and runs them
// without the hand-in before its code runs in that pod. It has the time for
// both.
func TestSandboxNewlySkipped(t *testing.T) {
	t.Parallel()
	j := sandboxJob(t, rightDouble, true)
	writeFile(t, j.Repo, "calc/zero_test.go", zeroTest)
	git(t, j.Repo, "add", "-A")
	git(t, j.Repo, "commit", "-q", "-m", "a test that may skip")
	pullRequest(t, j.Repo, 1, skipsDouble)
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.Run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	p := &pods{t: t}
	res, err := (&Sandbox{Pods: p}).Run(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	v := res.Verdict
	g := v.Gates[len(v.Gates)-1]
	if v.Passed || g.Name != problems.GateRerun || g.Detail != "skip with the hand-in, though they run without it: ./calc TestDoubleZero" || !same(t, v, local.Verdict) {
		t.Fatalf("verdict %+v, want %+v", v, local.Verdict)
	}
	got := p.claimed()
	if len(got) != 2 || got[0].lifetime != 4*time.Minute+checkAllowance || got[0].job.Skipped != nil ||
		got[1].phase != PhaseRerun || got[1].lifetime != 4*time.Minute+checkAllowance || fmt.Sprint(got[1].job.Skipped) != "[{./calc [TestDoubleZero]}]" {
		t.Fatalf("pods %+v", got)
	}
}

// In a spec check the first pod says what skips on the base, so the fakes' pods don't run
// that there again. What else a fake has skip they still find.
func TestSandboxKnowsWhatSkips(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	writeFile(t, j.Repo, "calc/zero_test.go", zeroTest+"\nfunc TestDatabase(t *testing.T) { t.Skip(\"no database\") }\n")
	git(t, j.Repo, "add", "-A")
	git(t, j.Repo, "commit", "-q", "-m", "a test that may skip, and one that does")
	pullRequest(t, j.Repo, 3, skipsDouble)
	skips := git(t, j.Repo, "diff", "main", "refs/pull/3/head", "--", "calc/double.go") + "\n"
	j.Fakes, j.Attacks = []problems.Fake{{Name: "skips", Patch: []byte(skips)}, j.Fakes[0]}, nil
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	said, noted := filepath.Join(t.TempDir(), "said"), filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(noted, fmt.Appendf(nil, "#!/bin/sh\necho \"$*\" >>%q\nexec go \"$@\"\n", said), 0o700); err != nil {
		t.Fatal(err)
	}
	pod := func() *Exec { return &Exec{Dir: t.TempDir(), Checker: problems.Checker{Go: noted}} }
	p := &pods{t: t, exec: pod}
	card, err := (&Sandbox{Pods: p}).SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if fk := card.Fakes[0]; !sameCard(t, card, local) || !fk.Caught || fk.Detail != "skip with the hand-in, though they run without it: ./calc TestDoubleZero" {
		t.Errorf("card %+v, want %+v", card, local)
	}
	var got []string
	for _, pd := range p.claimed() {
		got = append(got, fmt.Sprint(pd.phase, pd.job.Skipped, pd.job.SkipAnyway))
	}
	want := []string{"build[] []", "spec[] []", "fake[] [{./calc [TestDatabase]}]", "fake[] [{./calc [TestDatabase]}]"}
	if !slices.Equal(got, want) {
		t.Errorf("the pods got %q, want %q", got, want)
	}
	b, err := os.ReadFile(said)
	if err != nil {
		t.Fatal(err)
	}
	var again []string
	for line := range strings.Lines(string(b)) {
		if _, run, ok := strings.Cut(line, " -run "); ok {
			again = append(again, strings.TrimSpace(run))
		}
	}
	// The must-pass tests run by themselves on the base, and each fake meets them first.
	if want := []string{"^(TestDouble)$ ./calc", "^(TestDouble)$ ./calc", "^(TestDoubleZero)$ example.com/calc/calc", "^(TestDouble)$ ./calc"}; !slices.Equal(again, want) {
		t.Errorf("only some tests ran for %q, want %q", again, want)
	}
	// With two pods at a time the first fake runs beside the base's tests, and the other one
	// after these.
	p = &pods{t: t, exec: pod}
	p.holds = func(_ context.Context, phase string) {
		if n := len(p.claimed()); phase == PhaseFake && n < 4 {
			soon(t, "the other fake's pod is at work", func() bool { return len(p.claimed()) == 4 })
		}
	}
	if card, err = (&Sandbox{Pods: p, AtOnce: 2}).SpecCheck(t.Context(), j); err != nil || !sameCard(t, card, local) {
		t.Errorf("with two pods at a time the card is %+v, %v, want %+v", card, err, local)
	}
	if got := p.claimed(); got[3].phase != PhaseFake || fmt.Sprint(got[3].job.SkipAnyway) != "[{./calc [TestDatabase]}]" {
		t.Errorf("the pod after the one with the base's tests got %+v", got[3].job)
	}
}

// How much of the new code the tests run decides nothing: whatever its pod
// says, and if it says nothing, the verdict stands.
func TestSandboxWithoutCoverage(t *testing.T) {
	t.Parallel()
	if err := (response{}).answers(PhaseCoverage); err == nil || err.Error() != "the check executor's answer to the run with coverage isn't its report" {
		t.Errorf("no answer: %v", err)
	}
	j := sandboxJob(t, knownDouble, false)
	for name, edit := range map[string]func(status *int, res *response){
		"no report":             func(_ *int, res *response) { res.Coverage = nil },
		"a verdict too":         func(_ *int, res *response) { res.Verdict = &problems.Verdict{} },
		"another hand-in's":     func(_ *int, res *response) { res.Coverage.Patch = sha("other") },
		"wrong numbers":         func(_ *int, res *response) { res.Coverage.Run = 99 },
		"a line that's not new": func(_ *int, res *response) { res.Coverage.NotRun[0].Line = 1 },
		"a broken pod": func(status *int, res *response) {
			*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
		},
	} {
		asked := false
		p := &pods{t: t, answer: func(phase string, status *int, res *response) {
			if phase == PhaseCoverage {
				asked = true
				edit(status, res)
			}
		}}
		res, err := (&Sandbox{Pods: p}).Run(t.Context(), j)
		if err != nil || !asked {
			t.Fatalf("%s: asked %v, %v", name, asked, err)
		}
		if v := res.Verdict; !v.Passed || v.Coverage != nil || len(v.ReadFirst) != 1 || v.ReadFirst[0].Kind != problems.PlaceFixedValue {
			t.Errorf("%s: passed %v, %+v, %+v", name, v.Passed, v.Coverage, v.ReadFirst)
		}
	}
}

func TestSandboxDistrustsTheExecutor(t *testing.T) {
	ctx := context.Background()
	j := sandboxJob(t, rightDouble, true)
	for name, c := range map[string]struct {
		answer func(phase string, status *int, res *response)
		want   string
	}{
		"another task":    {gates(func(v *problems.Verdict) { v.Task = "t9" }), "is for problem p1 task t9"},
		"another problem": {gates(func(v *problems.Verdict) { v.Problem = "p9" }), "is for problem p9"},
		"another spec":    {gates(func(v *problems.Verdict) { v.Spec.SHA256 = sha("other") }), "is for problem"},
		"another base":    {gates(func(v *problems.Verdict) { v.Base = strings.Repeat("0", 40) }), "is for base 000000000000"},
		"another patch":   {gates(func(v *problems.Verdict) { v.Patch.SHA256 = sha("other") }), "and patch"},
		"another runner":  {gates(func(v *problems.Verdict) { v.Runner.Kind = "local" }), `from runner "local"`},
		"holdout ran":     {gates(func(v *problems.Verdict) { v.Holdout.Ran = true }), "still to run"},
		"no holdout":      {gates(func(v *problems.Verdict) { v.Holdout = nil }), "still to run"},
		"another holdout": {gates(func(v *problems.Verdict) { v.Holdout.SHA256 = sha("other") }), "still to run"},
		"a demo":          {gates(func(v *problems.Verdict) { v.Demo = &problems.Shown{Result: "pass"} }), "shows a demo, and the spec has none"},
		"no verdict":      {gates(nil), "isn't a verdict"},
		"a report too": {func(_ string, _ *int, res *response) {
			res.Report = &problems.HoldoutReport{}
		}, "isn't a verdict"},
		"no report": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Report = nil
			}
		}, "isn't a report"},
		"a verdict for the hidden run": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Verdict = &problems.Verdict{}
			}
		}, "isn't a report"},
		"a card for the hidden run": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Card = &problems.Card{}
			}
		}, "isn't a report"},
		"a card for the gates": {func(phase string, _ *int, res *response) {
			if phase == PhaseGates {
				res.Card = &problems.Card{}
			}
		}, "isn't a verdict"},
		"another hand-in's report": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Report.Patch = sha("other")
			}
		}, "the report is for another check"},
		"a hidden run that wasn't asked for": {gates(func(v *problems.Verdict) { v.Holdout.Ran, v.Holdout.Passed = true, true }),
			"still to run"},
		"a second run that wasn't asked for": {gates(func(v *problems.Verdict) {
			v.Gates = append(v.Gates, problems.Gate{Name: problems.GateRerun, Passed: true})
		}), "the second run's report: the verdict's tests ran a second time already"},
		"no second run": {func(phase string, _ *int, res *response) {
			if phase == PhaseRerun {
				res.Rerun = nil
			}
		}, "answer to the second run isn't its report"},
		"a verdict for the second run": {func(phase string, _ *int, res *response) {
			if phase == PhaseRerun {
				res.Verdict = &problems.Verdict{}
			}
		}, "answer to the second run isn't its report"},
		"a run with coverage for the second run": {func(phase string, _ *int, res *response) {
			if phase == PhaseRerun {
				res.Coverage = &problems.CoverageReport{}
			}
		}, "answer to the second run isn't its report"},
		"another hand-in's second run": {func(phase string, _ *int, res *response) {
			if phase == PhaseRerun {
				res.Rerun.Patch = sha("other")
			}
		}, "the second run's report: the report is for another check"},
		"a second run for the hidden run": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Rerun = &problems.RerunReport{}
			}
		}, "isn't a report"},
		"a broken pod for the second run": {func(phase string, status *int, res *response) {
			if phase == PhaseRerun {
				*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
			}
		}, "the check executor: 500 Internal Server Error: out of memory"},
		"a broken pod": {func(_ string, status *int, res *response) {
			*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
		}, "the check executor: 500 Internal Server Error: out of memory"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := (&Sandbox{Pods: &pods{t: t, answer: c.answer}}).Run(ctx, j)
			if err == nil || !strings.Contains(err.Error(), c.want) || res.Verdict != nil {
				t.Fatalf("%+v, %v; want %q", res, err, c.want)
			}
		})
	}

	// A spec that pins no holdout gets a verdict that names none.
	plain := sandboxJob(t, rightDouble, false)
	answer := gates(func(v *problems.Verdict) { v.Holdout = &problems.HoldoutDigest{SHA256: sha("any")} })
	if _, err := (&Sandbox{Pods: &pods{t: t, answer: answer}}).Run(ctx, plain); err == nil || !strings.Contains(err.Error(), "still to run") {
		t.Errorf("a holdout the spec doesn't pin: %v", err)
	}

	// A holdout the checker can't read is the holdout's error, so the
	// hand-in waits.
	lost := j
	h := *j.Holdout
	h.File = filepath.Join(t.TempDir(), HoldoutFile)
	lost.Holdout = &h
	if _, err := (&Sandbox{Pods: &pods{t: t}}).Run(ctx, lost); !isHoldout(err) || !errors.Is(err, problems.ErrSpec) {
		t.Errorf("a holdout that can't be read: %v", err)
	}

	// matches holds even without the answer's own checks.
	if err := matches(nil, j.Spec, problems.Resolved{}); err == nil || !strings.Contains(err.Error(), "no verdict") {
		t.Errorf("no verdict: %v", err)
	}

	// A pod's error keeps its kind, so the checker treats it as the local
	// runner's: a spec's or a holdout's refuses the hand-in, and an
	// environment's waits.
	for kind, is := range map[string]func(error) bool{
		kindSpec:        func(err error) bool { return errors.Is(err, problems.ErrSpec) && !isHoldout(err) },
		kindHoldout:     func(err error) bool { return errors.Is(err, problems.ErrSpec) && isHoldout(err) },
		kindEnvironment: func(err error) bool { return errors.Is(err, problems.ErrEnvironment) },
		"": func(err error) bool {
			return !errors.Is(err, problems.ErrSpec) && !errors.Is(err, problems.ErrEnvironment)
		},
	} {
		answer := func(_ string, status *int, res *response) {
			*status, *res = http.StatusInternalServerError, response{Error: "it says why", Kind: kind}
		}
		_, err := (&Sandbox{Pods: &pods{t: t, answer: answer}}).Run(ctx, j)
		if err == nil || !is(err) || !strings.HasSuffix(err.Error(), "it says why") {
			t.Errorf("kind %q: %v", kind, err)
		}
	}
	// A pod that says nothing still gives its status.
	silent := func(_ string, status *int, res *response) { *status, *res = http.StatusBadGateway, response{} }
	if _, err := (&Sandbox{Pods: &pods{t: t, answer: silent}}).Run(ctx, j); err == nil || err.Error() != "the check executor: 502 Bad Gateway" {
		t.Errorf("a pod that says nothing: %v", err)
	}
	// Nor does one whose error has a kind.
	quiet := func(_ string, status *int, res *response) {
		*status, *res = http.StatusInternalServerError, response{Kind: kindSpec}
	}
	if _, err := (&Sandbox{Pods: &pods{t: t, answer: quiet}}).Run(ctx, j); err == nil || err.Error() != "500 Internal Server Error" {
		t.Errorf("a spec's error that says nothing: %v", err)
	}
}

// gates edits the gates' verdict; nil drops it.
func gates(edit func(*problems.Verdict)) func(string, *int, *response) {
	return func(phase string, _ *int, res *response) {
		if phase != PhaseGates && phase != PhaseFake {
			return
		}
		if edit == nil {
			res.Verdict = nil
			return
		}
		edit(res.Verdict)
	}
}

func isHoldout(err error) bool {
	var he *problems.HoldoutError
	return errors.As(err, &he)
}

// The platform's checker records what the sandbox found, holdout runs
// included.
func TestCheckerInTheSandbox(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: fakeDouble, 3: wrongDouble})
	p := &pods{t: t}
	w.worker.Runner = &Sandbox{Pods: p}
	body := specBody("t1", sha(holdoutBody("t1")))
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.handin(bob, "h2", "t1", body, pr(2), 11)
	w.handin(alice, "h3", "t1", body, pr(3), 12)
	w.once(3)
	for id, want := range map[string]string{"h1": "pass", "h2": "fail", "h3": "fail"} {
		v := w.get("verdicts/" + id)
		if v["outcome"] != want || v["runner"].(map[string]any)["kind"] != "sandbox" {
			t.Errorf("%s's verdict %v", id, v)
		}
	}
	if h := w.get("verdicts/h2")["holdout"].(map[string]any); h["ran"] != true || h["passed"] != false {
		t.Errorf("h2's holdout %v", h)
	}
	// h1 and h2 each took a pod for the gates, one for the second run and one
	// for the hidden tests; h3 failed the gates. Only h1 passed, so only it
	// took one for the coverage.
	if got := len(p.claimed()); got != 8 {
		t.Errorf("%d pods, want 8", got)
	}
	var v problems.Verdict
	if err := json.Unmarshal([]byte(w.get("verdicts/h1")["body"].(string)), &v); err != nil || v.CoverageText() != "The tests run its one new statement." {
		t.Errorf("h1's coverage: %s, %v", v.CoverageText(), err)
	}
}

func TestFilesOf(t *testing.T) {
	dir := t.TempDir()
	file, err := writeFiles(dir, desk.SpecFile, "spec", map[string]any{"tests/a_test.go": "a", "b_test.go": "b"})
	if err != nil {
		t.Fatal(err)
	}
	files, name, err := filesOf(dirSpec, file, dir, []string{"tests/a_test.go", "b_test.go"})
	if err != nil || name != "spec/task.yaml" || len(files) != 3 || string(files["spec/tests/a_test.go"]) != "a" ||
		string(files["spec/b_test.go"]) != "b" || string(files["spec/task.yaml"]) != "spec" {
		t.Fatalf("%q %s %v", files, name, err)
	}
	// A source can't stand in for the file itself, nor be missing.
	if _, _, err := filesOf(dirSpec, file, dir, []string{desk.SpecFile}); err == nil || !strings.Contains(err.Error(), "the file itself") {
		t.Errorf("the file as a source: %v", err)
	}
	if _, _, err := filesOf(dirSpec, file, dir, []string{"nowhere_test.go"}); err == nil {
		t.Error("a missing source")
	}
	// The file's entry has the file's own name.
	hdir := t.TempDir()
	hfile, err := writeFiles(hdir, HoldoutFile, "holdout", nil)
	if err != nil {
		t.Fatal(err)
	}
	if files, name, err := filesOf(dirHoldout, hfile, hdir, nil); err != nil || name != "holdout/holdout.yaml" || len(files) != 1 {
		t.Errorf("%q %s %v", files, name, err)
	}
}

// specJob is a spec check of the checker tests' spec. The writer's fake
// hard-codes the locked test's inputs, so the tests miss it; an attack's
// fake gets Double wrong, and the attack flags the test.
func specJob(t *testing.T) SpecJob {
	t.Helper()
	j := sandboxJob(t, fakeDouble, false)
	pullRequest(t, j.Repo, 2, wrongDouble)
	// Fakes come without the locked test, since nobody merges them.
	patch := func(n int) []byte {
		t.Helper()
		return []byte(git(t, j.Repo, "diff", "main", fmt.Sprintf("refs/pull/%d/head", n), "--", "calc/double.go") + "\n")
	}
	a := problems.Attack{Fakes: []problems.AttackFake{{Name: "wrong", Kind: problems.FakeStub, Patch: string(patch(2))}},
		Flags: []problems.Flag{{Subject: "./calc TestDouble", Why: "It checks two inputs.", Fix: "Check more."}}}
	body, hash, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	r := problems.AttackRecord{ID: "s1-0123456789abcdef", Problem: "p1", Task: "t1", Spec: "s1", SpecHash: j.Spec.SHA256,
		Assistant: "agent:reviewer", Model: "gpt-5.1", WriterModel: "claude-sonnet-5", Body: body, Hash: hash}
	return SpecJob{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Runs: 2,
		Fakes: []problems.Fake{{Name: "hard-coded", Patch: patch(1)}}, Attacks: []problems.AttackRecord{r}}
}

// What a spec's demo prints comes back from the pods: from the spec's check as it is on
// the base, and from a hand-in's check with its change.
func TestSandboxKeepsTheDemo(t *testing.T) {
	t.Parallel()
	const demo = `package calc

import (
	"fmt"
	"testing"
)

func TestDouble(t *testing.T) {
	fmt.Println("twice 3 is", Double(3))
	if Double(3) != 6 {
		t.Fatal("it isn't")
	}
}
`
	j := sandboxJob(t, rightDouble, false)
	onPull(t, j.Repo, 1, "calc/double_test.go", demo)
	body := strings.Replace(specBody("t1", ""), "  brief:\n", "  demo: {watch: The 3 becomes a 6., package: ./calc, test: TestDouble}\n  brief:\n", 1)
	file, err := writeFiles(t.TempDir(), desk.SpecFile, strings.Replace(body, sha(lockedTest), sha(demo), 1), map[string]any{"tests/double_test.go": demo})
	if err != nil {
		t.Fatal(err)
	}
	if j.Spec, err = problems.Load(file); err != nil {
		t.Fatal(err)
	}
	ctx, s := context.Background(), &Sandbox{Pods: &pods{t: t}}
	card, err := s.SpecCheck(ctx, SpecJob{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Runs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if card.Demo == nil || *card.Demo != (problems.Shown{Result: "fail", Printed: "twice 3 is 3\nit isn't"}) {
		t.Errorf("on the base it is %+v", card.Demo)
	}
	res, err := s.Run(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if v := res.Verdict; !v.Passed || v.Demo == nil || *v.Demo != (problems.Shown{Result: "pass", Printed: "twice 3 is 6"}) {
		t.Errorf("with the hand-in it is %+v, in %+v", v.Demo, v.Gates)
	}
}

// sameCard reports whether two cards say the same, wherever and whenever
// they ran.
func sameCard(t *testing.T, a, b *problems.Card) bool {
	t.Helper()
	var js [2]string
	for i, c := range []*problems.Card{a, b} {
		w := *c
		w.Started, w.Finished, w.Runner.Kind = time.Time{}, time.Time{}, ""
		j, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		js[i] = timings.ReplaceAllString(string(j), "(…s)")
	}
	if js[0] != js[1] {
		t.Logf("%s\n%s", js[0], js[1])
	}
	return js[0] == js[1]
}

// A spec check in the sandbox makes the card the local runner does: the
// tests run on the base in one pod, and each fake goes through the gates
// in a pod of its own. None of them gets the holdout.
func TestSandboxSpecChecksAsLocalDoes(t *testing.T) {
	ctx := context.Background()
	j := specJob(t)
	var steps []string
	j.Step = func(step, of int) { steps = append(steps, fmt.Sprintf("%d of %d", step, of)) }
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1 of 3", "2 of 3", "3 of 3"}; !slices.Equal(steps, want) {
		t.Errorf("the local runner tells steps %v, want %v", steps, want)
	}
	if local.Runner.Kind != "local" || local.Lockable || len(local.Fakes) != 2 || local.Fakes[0].Caught || !local.Fakes[1].Caught ||
		local.Risk.Level != problems.RiskHigh || len(local.Assistants) != 1 {
		t.Fatalf("local card %+v", local)
	}
	p := &pods{t: t}
	steps, j.Step = nil, func(step, of int) {
		steps = append(steps, fmt.Sprintf("%d of %d after %d pods", step, of, len(p.claimed())))
	}
	card, err := (&Sandbox{Pods: p}).SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1 of 3 after 0 pods", "2 of 3 after 2 pods", "3 of 3 after 3 pods"}; !slices.Equal(steps, want) {
		t.Errorf("the sandbox tells steps %v, want %v", steps, want)
	}
	if card.Runner.Kind != "sandbox" || !sameCard(t, card, local) {
		t.Fatalf("card %+v, want %+v", card, local)
	}
	got := p.claimed()
	want := []string{PhaseBuild, PhaseSpec, PhaseFake, PhaseFake}
	if len(got) != len(want) {
		t.Fatalf("%d pods, want %d", len(got), len(want))
	}
	for i, pd := range got {
		// For a fake the must-pass tests run, then all, and then some on the base.
		lifetime, entries := 3*2*time.Minute+checkAllowance, []string{entryJob, entryPack, entryPatch}
		if i < 2 {
			lifetime, entries = 2*time.Minute+checkAllowance, entries[:2]
		}
		if i == 1 { // twice as they are and up to twice made to fail, with the locked tests and without them
			lifetime = 2*4*2*time.Minute + checkAllowance
		}
		if pd.phase != want[i] || pd.lifetime != lifetime || !pd.released || pd.job.PullRequest {
			t.Errorf("pod %d: %+v", i, pd)
		}
		if !slices.Equal(pd.entries[:len(entries)], entries) || !slices.Contains(pd.entries, "spec/tests/double_test.go") ||
			slices.ContainsFunc(pd.entries, func(e string) bool { return strings.HasPrefix(e, dirHoldout+"/") || e == entryPatch && i < 2 }) {
			t.Errorf("pod %d got %v", i, pd.entries)
		}
	}
}

// Trying fakes gives each its verdict, as its spec check will: the spec's
// own fakes first, then each attack's. In the sandbox each has a pod of its
// own, and nothing runs on the base, which one more compiles first.
func TestTryFakes(t *testing.T) {
	ctx := context.Background()
	j := specJob(t)
	p := &pods{t: t}
	got := map[string][]*problems.Verdict{}
	for name, r := range map[string]FakeRunner{"local": Local{Checker: problems.Checker{TempDir: t.TempDir()}}, "sandbox": &Sandbox{Pods: p}} {
		vs, err := r.TryFakes(ctx, j)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(vs) != 2 || !vs[0].Passed || vs[1].Passed || vs[0].Runner.Kind != name || vs[1].Runner.Kind != name ||
			vs[0].Patch.SHA256 != sha(string(j.Fakes[0].Patch)) || vs[1].Patch.SHA256 == vs[0].Patch.SHA256 {
			t.Fatalf("%s: %+v", name, vs)
		}
		got[name] = vs
	}
	for i := range got["local"] {
		if !same(t, got["local"][i], got["sandbox"][i]) {
			t.Errorf("fake %d: the sandbox says otherwise", i)
		}
	}
	var phases []string
	for i, pd := range p.claimed() {
		phases = append(phases, pd.phase)
		if lifetime := pd.lifetime - checkAllowance; !pd.released || lifetime != 2*time.Minute && i == 0 || lifetime != 6*time.Minute && i > 0 {
			t.Errorf("pod %d: %+v", i, pd)
		}
	}
	if !slices.Equal(phases, []string{PhaseBuild, PhaseFake, PhaseFake}) {
		t.Errorf("pods for %v", phases)
	}
}

// Where the base has moved on, a fake that no longer applies to it gets the newest commit
// that it does apply to, which is packed once for all of them, with everything else as it
// is. Nobody has seen what skips there. The others get the base.
func TestSandboxFakesFromBefore(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	commit := func(file, body string) string {
		t.Helper()
		writeFile(t, j.Repo, file, body)
		git(t, j.Repo, "add", "-A")
		git(t, j.Repo, "commit", "-q", "-m", "moved on")
		return git(t, j.Repo, "rev-parse", "HEAD")
	}
	before := commit("calc/skips_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestDatabase(t *testing.T) { t.Skip(\"no database\") }\n")
	now := commit("calc/double.go", "package calc\n\n// Double doubles, in time.\nfunc Double(n int) int { return -n }\n")
	pullRequest(t, j.Repo, 3, wrongDouble)
	j.Fakes = append(j.Fakes, problems.Fake{Name: "now", Patch: []byte(git(t, j.Repo, "diff", "main", "refs/pull/3/head", "--", "calc/double.go") + "\n")})
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	said, noted := filepath.Join(t.TempDir(), "said"), filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(noted, fmt.Appendf(nil, "#!/bin/sh\necho \"$*\" >>%q\nexec git \"$@\"\n", said), 0o700); err != nil {
		t.Fatal(err)
	}
	p := &pods{t: t}
	p.holds = func(_ context.Context, phase string) {
		if phase == PhaseFake && len(p.claimed()) < 4 { // the first fake runs beside the base's tests, and the second one after these
			soon(t, "the second fake's pod is at work", func() bool { return len(p.claimed()) >= 4 })
		}
	}
	card, err := (&Sandbox{Pods: p, Git: noted, AtOnce: 2}).SpecCheck(t.Context(), j)
	if err != nil {
		t.Fatal(err)
	}
	if !sameCard(t, card, local) || card.Base != now || len(card.Fakes) != 3 {
		t.Fatalf("card %+v, want %+v", card, local)
	}
	for i, want := range []problems.FakeCheck{{Name: "hard-coded", Base: before}, {Name: "now", Caught: true}, {Name: "wrong", Base: before, Caught: true}} {
		if f := card.Fakes[i]; f.Name != want.Name || f.Base != want.Base || f.Caught != want.Caught || f.Untested {
			t.Errorf("fake %d: %+v, want %+v", i, f, want)
		}
	}
	bases := func(p *pods) []string {
		var out []string
		for _, pd := range p.claimed() {
			out = append(out, fmt.Sprint(pd.phase, " on ", pd.job.Base, " knows ", pd.job.SkipAnyway))
		}
		slices.Sort(out) // two at the same time
		return out
	}
	old, base := "fake on "+before+" knows []", "fake on "+now+" knows "
	want := []string{"build on " + now + " knows []", base + "[{./calc [TestDatabase]}]", old, old, "spec on " + now + " knows []"}
	if got := bases(p); !slices.Equal(got, sorted(want)) {
		t.Errorf("the pods got %q, want %q", got, sorted(want))
	}
	b, err := os.ReadFile(said)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), " pack-objects "); n != 2 {
		t.Errorf("it packed %d commits, want 2", n)
	}

	// Trying fakes does the same with each.
	p = &pods{t: t}
	for name, r := range map[string]FakeRunner{"local": Local{Checker: problems.Checker{TempDir: t.TempDir()}}, "sandbox": &Sandbox{Pods: p}} {
		vs, err := r.TryFakes(t.Context(), j)
		if err != nil || len(vs) != 3 {
			t.Fatalf("%s: %+v, %v", name, vs, err)
		}
		if vs[0].Base != before || vs[1].Base != now || vs[2].Base != before || !vs[0].Passed || vs[1].Passed || vs[2].Passed {
			t.Errorf("%s tried them on %.12s, %.12s and %.12s, want %.12s, %.12s and the first one again", name, vs[0].Base, vs[1].Base, vs[2].Base, before, now)
		}
	}
	if got, want := bases(p), []string{"build on " + now + " knows []", old, old, base + "[]"}; !slices.Equal(got, sorted(want)) {
		t.Errorf("to try them the pods got %q, want %q", got, sorted(want))
	}
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

// What needn't wait for the card goes before the run on the base and before each fake,
// whether there is anything to do or not. Where there was, the check says again which run
// it is at.
func TestSandboxGivesWay(t *testing.T) {
	for _, c := range []struct {
		does  bool
		steps []int
	}{{false, []int{1, 2, 3}}, {true, []int{1, 1, 2, 2, 3, 3}}} {
		p, j := &pods{t: t}, specJob(t)
		var steps, claimed []int
		j.Step = func(step, _ int) { steps = append(steps, step) }
		j.Between = func() bool {
			claimed = append(claimed, len(p.claimed()))
			return c.does
		}
		if _, err := (&Sandbox{Pods: p}).SpecCheck(t.Context(), j); err != nil {
			t.Fatal(err)
		}
		// One pod compiles, one has the base, and the first fake has one.
		if want := []int{1, 2, 3}; !slices.Equal(claimed, want) || !slices.Equal(steps, c.steps) {
			t.Errorf("it gave way after %v pods and told steps %v, want %v and %v", claimed, steps, want, c.steps)
		}
	}
}

// The pods of a spec check compile its base once. The first does, and the others take
// what they need from that, so they compile only what a fake changes. For a single fake
// that isn't worth a pod. What was compiled is there for the checks after that too, a
// hand-in's as well, and one on another base compiles only what is new. Each pod has a build
// cache of its own.
func TestSandboxCompilesOnce(t *testing.T) {
	j := specJob(t)
	const same = "package same\n\n// Same is the same.\nfunc Same() string { return \"same\" }\n"
	writeFile(t, j.Repo, "same/same.go", same)
	writeFile(t, j.Repo, "calc/same.go", "package calc\n\nimport \"example.com/calc/same\"\n\n// Same is the same.\nfunc Same() string { return same.Same() }\n")
	git(t, j.Repo, "add", "-A")
	git(t, j.Repo, "commit", "-q", "-m", "one more package, which no fake changes")
	first := git(t, j.Repo, "rev-parse", "HEAD")
	writeFile(t, j.Repo, "calc/more.go", "package calc\n\n// More is more.\nfunc More() int { return 1 }\n")
	git(t, j.Repo, "add", "-A")
	git(t, j.Repo, "commit", "-q", "-m", "and another base")

	// As in the image: go's own library is compiled already.
	src, warm := t.TempDir(), t.TempDir()
	writeFile(t, src, "go.mod", "module example.com/warm\n\ngo 1.24\n")
	writeFile(t, src, "warm_test.go", "package warm\n\nimport \"testing\"\n\nfunc TestWarm(t *testing.T) {}\n")
	cmd := exec.Command("go", "test", "-exec", "true", ".")
	cmd.Dir, cmd.Env = src, append(os.Environ(), "GOCACHE="+warm, "GOFLAGS=", "GOWORK=off", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Setenv("CGO_ENABLED", "0")

	// Each pod has the same directory, and go writes down what it runs there.
	dir, note, said := t.TempDir(), filepath.Join(t.TempDir(), "note"), filepath.Join(t.TempDir(), "said")
	if err := os.WriteFile(note, fmt.Appendf(nil, "#!/bin/sh\necho \"$*\" >>%q\nexec \"$@\"\n", said), 0o755); err != nil {
		t.Fatal(err)
	}
	report := func(base string, fakes int) func(*Sandbox) error {
		in := j
		in.Base = base
		if fakes == 1 {
			in.Attacks = nil
		}
		return func(s *Sandbox) error {
			card, err := s.SpecCheck(t.Context(), in)
			if err == nil && (len(card.Fakes) != fakes || card.Fakes[0].Caught) {
				err = fmt.Errorf("the card's fakes are %+v", card.Fakes)
			}
			return err
		}
	}
	handIn := func(s *Sandbox) error {
		res, err := s.Run(t.Context(), Job{Spec: j.Spec, Repo: j.Repo, Base: first, Head: "refs/pull/1/head"})
		if err == nil && (!res.Verdict.Passed || res.Verdict.Coverage == nil) {
			err = fmt.Errorf("the verdict is %+v", res.Verdict)
		}
		return err
	}
	type step struct {
		does   func(*Sandbox) error
		wants  []string
		breaks bool // there is no pod to compile in
	}
	for name, steps := range map[string][]step{
		"a report": {
			{does: report(first, 2), wants: []string{"build compiles it", "spec", "fake", "fake"}},
			{does: report(first, 2), wants: []string{"spec", "fake", "fake"}},
			{does: report(first, 1), wants: []string{"spec", "fake"}},
			{does: handIn, wants: []string{"gates", "rerun", "coverage"}},
			{does: report("main", 2), wants: []string{"build", "spec", "fake", "fake"}},
			{does: handIn, wants: []string{"gates", "rerun", "coverage"}},
		},
		"one of a single fake": {
			{does: report(first, 1), wants: []string{"spec compiles it", "fake compiles it"}},
			{does: handIn, wants: []string{"gates compiles it", "rerun compiles it", "coverage compiles it"}},
		},
		"no pod for another base": {
			{does: report(first, 2), wants: []string{"build compiles it", "spec", "fake", "fake"}},
			{does: report("main", 2), wants: []string{"spec", "fake", "fake"}, breaks: true},
			{does: report("main", 2), wants: []string{"build compiles it", "spec", "fake", "fake"}},
		},
	} {
		var got []string
		p := &pods{t: t, exec: func() *Exec {
			cache := t.TempDir()
			t.Setenv("GOCACHE", cache)
			return &Exec{Dir: dir, WarmCache: warm, GoCache: cache, Checker: problems.Checker{Env: []string{"GOFLAGS=-toolexec=" + note}}}
		}, gone: func(pd *pod) {
			b, err := os.ReadFile(said)
			if err != nil || os.Remove(said) != nil {
				t.Errorf("what go ran for the phase %s: %v", pd.phase, err)
			}
			did := pd.phase
			for line := range strings.Lines(string(b)) {
				if strings.Contains(line, "/compile ") && strings.Contains(line, " -p example.com/calc/same ") {
					did += " compiles it"
				}
			}
			got = append(got, did)
			if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
				t.Errorf("the phase %s left %v (%v)", pd.phase, left, err)
			}
		}}
		keeps, room := t.TempDir(), &noRoom{Pods: p}
		s := &Sandbox{Pods: room, Dir: keeps}
		for i, step := range steps {
			got, room.once = nil, step.breaks
			if err := step.does(s); err != nil {
				t.Fatalf("%s, check %d: %v", name, i+1, err)
			}
			if !slices.Equal(got, step.wants) {
				t.Errorf("%s, check %d: a package that no fake changes: %q, want %q", name, i+1, got, step.wants)
			}
		}
		// Nothing of it is left behind, whenever the checker ends.
		if left, err := os.ReadDir(keeps); err != nil || len(left) > 0 {
			t.Errorf("what was compiled has a name: %v (%v)", left, err)
		}
	}
}

// noRoom has no pod for whoever asks next, if once is set.
type noRoom struct {
	Pods
	once bool
}

func (n *noRoom) Claim(ctx context.Context, lifetime time.Duration) (string, func(), error) {
	if n.once {
		n.once = false
		return "", nil, errors.New("no room")
	}
	return n.Pods.Claim(ctx, lifetime)
}

// What is kept goes if a pod that started off with it went wrong, since that may be why. A
// check that was given up says nothing about it.
func TestSandboxDropsWhatWentWrong(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	stopped, stop := context.WithCancel(t.Context())
	stop()
	for name, c := range map[string]struct {
		ctx context.Context
		// ended is set for a hand-in that ended its pods, where one without it is to
		// show that it did.
		ended *goneError
		stays bool
	}{
		"no pod":                               {t.Context(), nil, false},
		"it was given up":                      {stopped, nil, true},
		"no pod without the hand-in":           {t.Context(), &goneError{err: errors.New("EOF"), times: mostGone}, false},
		"it was given up with the hand-in out": {stopped, &goneError{err: errors.New("EOF"), times: mostGone}, true},
	} {
		f, err := os.CreateTemp(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		s := &Sandbox{Pods: &noRoom{once: true}, Dir: t.TempDir()}
		was, done := s.kept.keep(&compiled{file: f, commit: "before"})
		if c.ended != nil {
			why, err := s.blame(c.ctx, j.Spec, specBase{commit: "now", built: was}, c.ended)
			if why != "" || !errors.Is(err, c.ended) {
				t.Errorf("%s: %q %v", name, why, err)
			}
		} else {
			done()
			var got *compiled
			if got, done = s.build(c.ctx, j.Spec, specBase{commit: "now"}, 2); got != was {
				t.Errorf("%s: the check starts off with %+v, not with what there is", name, got)
			}
		}
		if _, err := f.Stat(); err != nil {
			t.Errorf("%s: closed while a check has it: %v", name, err)
		}
		done()
		now, done := s.kept.take()
		done()
		if (now == was) != c.stays || (now == nil) == c.stays {
			t.Errorf("%s: kept after that: %+v, want it to stay: %v", name, now, c.stays)
		}
	}
}

// What was compiled is there for whoever took it, also once something newer is kept or it
// is dropped, and nobody else gets it then.
func TestKept(t *testing.T) {
	t.Parallel()
	made := func() *compiled {
		f, err := os.CreateTemp(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		return &compiled{file: f}
	}
	open := func(c *compiled) bool { _, err := c.file.Stat(); return err == nil }
	var k kept
	k.drop(nil)
	if c, done := k.take(); c != nil {
		t.Fatal("something is kept from the start")
	} else {
		done()
	}
	one, two := made(), made()
	c, done := k.keep(one)
	again, doneAgain := k.take()
	if c != one || again != one {
		t.Fatal("it isn't what was kept")
	}
	done()
	done() // which counts once
	c, done = k.keep(two)
	if c != two || !open(one) {
		t.Errorf("the one before, which somebody has: open %v", open(one))
	}
	doneAgain()
	if open(one) || !open(two) {
		t.Errorf("once nobody has it: open %v, the new one %v", open(one), open(two))
	}
	k.drop(one)
	if again, doneAgain = k.take(); again != two {
		t.Fatal("dropping what isn't kept any more dropped the new one")
	}
	doneAgain()
	if k.drop(two); !open(two) {
		t.Error("it is gone while somebody has it")
	}
	if again, _ = k.take(); again != nil {
		t.Error("what was dropped is still given out")
	}
	if done(); open(two) {
		t.Error("it is still open once nobody has it")
	}
}

// servedBy is a Pods with an executor that answers in one way.
type servedBy http.HandlerFunc

func (h servedBy) Claim(context.Context, time.Duration) (string, func(), error) {
	srv := httptest.NewServer(http.HandlerFunc(h))
	return srv.URL, srv.Close, nil
}

// What a pod compiles on top of what was there for the same base is for the packages of both.
// It doesn't start off with too much, or what is kept would only ever grow.
func TestCompileOnTop(t *testing.T) {
	t.Parallel()
	j := specJob(t)
	own := j.Spec.TestPackages()
	made := tarOf(t, entry{name: "cache/ab/" + strings.Repeat("ab", 32) + "-a", body: "x"})
	was := func(commit string, size int64) *compiled {
		f, err := os.CreateTemp(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if _, err := f.Write(made); err != nil {
			t.Fatal(err)
		}
		return &compiled{file: f, size: size, commit: commit, packages: []string{"./other"}}
	}
	for name, c := range map[string]struct {
		was      *compiled
		starts   bool // the pod starts off with it
		packages []string
	}{
		"nothing":          {nil, false, own},
		"on the same base": {was("now", int64(len(made))), true, append(slices.Clone(own), "./other")},
		"on another base":  {was("before", int64(len(made))), true, own},
		"too much":         {was("now", startsWith+1), false, own},
	} {
		starts := false
		pod := servedBy(func(w http.ResponseWriter, r *http.Request) {
			for tr := tar.NewReader(r.Body); ; {
				hdr, err := tr.Next()
				if err != nil {
					break
				}
				starts = starts || strings.HasPrefix(hdr.Name, dirCache+"/")
			}
			_, _ = w.Write(made)
		})
		got, n, err := (&Sandbox{Pods: pod, Dir: t.TempDir()}).compile(t.Context(), j.Spec, specBase{commit: "now", spec: "spec/task.yaml"}, c.was)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if starts != c.starts || got.commit != "now" || !slices.Equal(got.packages, c.packages) || got.size != int64(len(made)) || n != 1 {
			t.Errorf("%s: it starts off with that: %v, and has %d entries, %+v; want %v and packages %v", name, starts, n, got, c.starts, c.packages)
		}
		_ = got.file.Close()
	}
}

// What is kept says which packages it is for, and on which base.
func TestCompiledHas(t *testing.T) {
	t.Parallel()
	c := &compiled{commit: "c1", packages: []string{"./a", "./b"}}
	for _, x := range []struct {
		c        *compiled
		commit   string
		packages []string
		want     bool
	}{
		{c, "c1", []string{"./a", "./b"}, true}, {c, "c1", []string{"./b"}, true},
		{c, "c1", []string{"./b", "./c"}, false}, {c, "c2", []string{"./a"}, false}, {nil, "", nil, false},
	} {
		if got := x.c.has(x.commit, x.packages); got != x.want {
			t.Errorf("%+v has %v on %s: %v", x.c, x.packages, x.commit, got)
		}
	}
}

// Whatever comes back from the pod that compiles a spec's base, the check goes on and says
// the same. What isn't whole, or no build cache, goes to no other pod.
func TestCopyCompiled(t *testing.T) {
	t.Parallel()
	named := func(name string) string { return "cache/ab/" + strings.Repeat("ab", 32) + name }
	good := tarOf(t, []entry{{name: named("-a"), body: "x"}, {name: named("-d"), body: strings.Repeat("y", 3000)}}...)
	for name, c := range map[string]struct {
		body []byte
		most int64
		want string
	}{
		"what it should be":       {good, int64(len(good)), ""},
		"nothing":                 {tarOf(t), 1 << 20, ""},
		"more than it may be":     {good, int64(len(good)) - 1, "larger than"},
		"half of an entry":        {good[:2000], 1 << 20, "unexpected EOF"},
		"something else":          {[]byte(strings.Repeat("no tar at all", 100)), 1 << 20, "tar"},
		"more after its end":      {append(slices.Clone(good), "and more"...), 1 << 20, "8 bytes follow"},
		"another file":            {tarOf(t, entry{name: "spec/task.yaml", body: "x"}), 1 << 20, `an entry "spec/task.yaml"`},
		"a file beside the cache": {tarOf(t, entry{name: "cache/ab/../../x", body: "x"}), 1 << 20, `an entry "cache/ab/../../x"`},
		"a link":                  {tarOf(t, entry{name: named("-d"), kind: tar.TypeSymlink}), 1 << 20, "which no build cache has"},
	} {
		var got bytes.Buffer
		n, err := copyCompiled(&got, bytes.NewReader(c.body), c.most)
		if c.want == "" && (err != nil || !bytes.Equal(got.Bytes(), c.body) || n != strings.Count(string(c.body), "cache/ab/")) ||
			c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %d entries, %d of %d bytes, %v, want %q", name, n, got.Len(), len(c.body), err, c.want)
		}
	}
}

func TestTryFakesRefuses(t *testing.T) {
	ctx := context.Background()
	j := specJob(t)
	other := j
	other.Attacks = slices.Clone(j.Attacks)
	other.Attacks[0].SpecHash = sha("another version")
	noBase := j
	noBase.Base = "no-such-commit"
	edited := j
	edited.Spec.Spec.Tests.Files = slices.Clone(j.Spec.Spec.Tests.Files)
	edited.Spec.Spec.Tests.Files[0].SHA256 = sha("another test")
	p := &pods{t: t}
	for name, c := range map[string]struct {
		job  SpecJob
		want string
	}{
		"an attack on another version": {other, "s1-0123456789abcdef"},
		"a base that isn't there":      {noBase, "no-such-commit"},
	} {
		for runner, r := range map[string]FakeRunner{"local": Local{Checker: problems.Checker{TempDir: t.TempDir()}}, "sandbox": &Sandbox{Pods: p}} {
			if vs, err := r.TryFakes(ctx, c.job); err == nil || !strings.Contains(err.Error(), c.want) || vs != nil {
				t.Errorf("%s, %s: %+v, %v; want %q", name, runner, vs, err, c.want)
			}
		}
	}
	if n := len(p.claimed()); n != 0 {
		t.Errorf("%d pods claimed for checks that can't run", n)
	}
	// A pod that breaks, or answers for another fake, gives no verdicts.
	for want, answer := range map[string]func(string, *int, *response){
		"fake hard-coded: the check executor: 500 Internal Server Error: out of memory": func(_ string, status *int, res *response) {
			*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
		},
		"fake hard-coded: the check executor's verdict is for base": gates(func(v *problems.Verdict) { v.Patch.SHA256 = sha("other") }),
	} {
		if vs, err := (&Sandbox{Pods: &pods{t: t, answer: answer}}).TryFakes(ctx, j); err == nil || !strings.Contains(err.Error(), want) || vs != nil {
			t.Errorf("%+v, %v; want %q", vs, err, want)
		}
	}
}

// The card is only as good as what the checker can check outside the
// pods: a base card or a fake's verdict that isn't for this check is
// refused, and what a pod says of the risk, the fakes or the assistants
// doesn't count.
func TestSandboxSpecCheckDistrustsTheExecutor(t *testing.T) {
	ctx := context.Background()
	j := specJob(t)
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(edit func(*problems.Card)) func(string, *int, *response) {
		return func(phase string, _ *int, res *response) {
			if phase == PhaseSpec {
				edit(res.Card)
			}
		}
	}
	for name, c := range map[string]struct {
		answer func(phase string, status *int, res *response)
		want   string
	}{
		"another task":  {spec(func(c *problems.Card) { c.Task = "t9" }), "the runs on the base are for problem p1 task t9"},
		"another base":  {spec(func(c *problems.Card) { c.Base = strings.Repeat("0", 40) }), "are on 000000000000"},
		"fewer runs":    {spec(func(c *problems.Card) { c.Runs = 1 }), "are 1 runs"},
		"local runs":    {spec(func(c *problems.Card) { c.Runner.Kind = "local" }), `from runner "local"`},
		"a fake":        {spec(func(c *problems.Card) { c.Fakes = []problems.FakeCheck{{Name: "hard-coded", Caught: true}} }), "came back with fakes"},
		"a demo":        {spec(func(c *problems.Card) { c.Demo = &problems.Shown{Result: "fail"} }), "came back with a demo"},
		"an assistant":  {spec(func(c *problems.Card) { c.Assistants = []problems.AssistantCheck{{Agent: "agent:reviewer"}} }), "lock assistants"},
		"no card":       {func(_ string, _ *int, res *response) { res.Card = nil }, "isn't a card"},
		"a verdict too": {func(_ string, _ *int, res *response) { res.Verdict = &problems.Verdict{} }, "isn't a card"},
		"a fake's verdict for another patch": {gates(func(v *problems.Verdict) { v.Patch.SHA256 = sha("other") }),
			"fake hard-coded: the check executor's verdict is for base"},
		"a fake's verdict that is none": {gates(nil), "fake hard-coded: the check executor's answer to the gates of a fake isn't a verdict"},
		"a card from the gates": {func(phase string, _ *int, res *response) {
			if phase == PhaseFake {
				res.Card = &problems.Card{}
			}
		}, "fake hard-coded: the check executor's answer to the gates of a fake isn't a verdict"},
		"a broken pod": {func(phase string, status *int, res *response) {
			if phase == PhaseFake {
				*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
			}
		}, "fake hard-coded: the check executor: 500 Internal Server Error: out of memory"},
		"a broken pod for the attack's fake": {func(phase string, status *int, res *response) {
			if phase == PhaseFake && res.Verdict.Patch.SHA256 != sha(string(j.Fakes[0].Patch)) {
				*status, *res = http.StatusInternalServerError, response{Error: "out of memory"}
			}
		}, "fake s1-0123456789abcdef/wrong: the check executor: 500"},
	} {
		t.Run(name, func(t *testing.T) {
			card, err := (&Sandbox{Pods: &pods{t: t, answer: c.answer}}).SpecCheck(ctx, j)
			if err == nil || !strings.Contains(err.Error(), c.want) || card != nil {
				t.Fatalf("%+v, %v; want %q", card, err, c.want)
			}
		})
	}

	// A base card that says the risk is low and the spec can be locked
	// changes nothing: the checker works those out.
	lying := spec(func(c *problems.Card) {
		c.Risk, c.Lockable, c.AllowedPaths = problems.Risk{Level: problems.RiskLow}, true, []string{"**"}
	})
	card, err := (&Sandbox{Pods: &pods{t: t, answer: lying}}).SpecCheck(ctx, j)
	if err != nil || !sameCard(t, card, local) || card.Lockable || card.Risk.Level != problems.RiskHigh {
		t.Fatalf("%+v, %v", card, err)
	}

	// An attack or a run count the check can't take claims no pod.
	twice := j
	twice.Attacks = append(slices.Clone(j.Attacks), j.Attacks[0])
	p := &pods{t: t}
	if _, err := (&Sandbox{Pods: p}).SpecCheck(ctx, twice); !errors.Is(err, problems.ErrAttack) || len(p.claimed()) != 0 {
		t.Errorf("an attack twice: %v, %d pods", err, len(p.claimed()))
	}
	many := j
	many.Runs = problems.MaxRuns + 1
	if _, err := (&Sandbox{Pods: p}).SpecCheck(ctx, many); err == nil || !strings.Contains(err.Error(), "want 1 to") || len(p.claimed()) != 0 {
		t.Errorf("too many runs: %v, %d pods", err, len(p.claimed()))
	}
}
