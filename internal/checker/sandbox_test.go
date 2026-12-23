package checker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
}

func (p *pods) Claim(_ context.Context, lifetime time.Duration) (string, func(), error) {
	e := &Exec{Dir: p.t.TempDir()}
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
		pd.entries, pd.phase = tarEntries(p.t, body)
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
	return srv.URL + "/", func() { pd.released = true; srv.Close() }, nil
}

func (p *pods) claimed() []*pod {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// tarEntries lists a check's tar entries, and its phase.
func tarEntries(t *testing.T, body []byte) ([]string, string) {
	t.Helper()
	var names []string
	var job request
	tr := tar.NewReader(bytes.NewReader(body))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, job.Phase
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
		w.Tests = untimed(v.Tests)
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
		protected      []string // paths no hand-in may change
	}{
		"a fix":                       {rightDouble, true, true, true, nil},
		"a fake":                      {fakeDouble, true, false, true, nil},
		"a wrong hand-in":             {wrongDouble, true, false, false, nil},
		"a fix with no holdout":       {rightDouble, false, true, false, nil},
		"a wrong one with no holdout": {wrongDouble, false, false, false, nil},
		"a fix to a protected path":   {rightDouble, true, false, false, []string{"calc/**"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			j := sandboxJob(t, c.pull, c.holdout)
			j.Protected = c.protected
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
			if v.Passed != c.passed || v.Runner.Kind != "sandbox" || v.Head != head || !same(t, v, local.Verdict) {
				t.Fatalf("verdict %+v, want %+v", v, local.Verdict)
			}
			if (res.Hidden != nil) != c.hidden || !sameReport(t, res.Hidden, local.Hidden) || res.Hidden != v.HoldoutReport() {
				t.Fatalf("report %+v, want %+v", res.Hidden, local.Hidden)
			}

			// The gates ran in a pod that never got the holdout, and the
			// hidden tests in a fresh one, only for a hand-in that passed.
			got := p.claimed()
			want := []string{PhaseGates}
			if c.hidden {
				want = append(want, PhaseHoldout)
			}
			if len(got) != len(want) {
				t.Fatalf("%d pods, want %d", len(got), len(want))
			}
			for i, pd := range got {
				hidden := slices.ContainsFunc(pd.entries, func(e string) bool { return strings.HasPrefix(e, dirHoldout+"/") })
				if pd.phase != want[i] || hidden != (pd.phase == PhaseHoldout) || !pd.released || pd.lifetime != 2*time.Minute+checkAllowance {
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
		"another hand-in's report": {func(phase string, _ *int, res *response) {
			if phase == PhaseHoldout {
				res.Report.Patch = sha("other")
			}
		}, "the report is for another check"},
		"a hidden run that wasn't asked for": {gates(func(v *problems.Verdict) { v.Holdout.Ran, v.Holdout.Passed = true, true }),
			"still to run"},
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
		if phase != PhaseGates {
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
	// h1 and h2 each took a pod for the gates and one for the hidden tests;
	// h3 failed the gates.
	if got := len(p.claimed()); got != 5 {
		t.Errorf("%d pods, want 5", got)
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
