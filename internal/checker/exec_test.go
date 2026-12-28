package checker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// entry is one tar entry of a hand-made check request.
type entry struct {
	name string
	body string
	kind byte // tar.TypeReg when 0
}

func tarOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.body)), Typeflag: e.kind}
		if e.kind == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if e.kind == tar.TypeSymlink {
			hdr.Size, hdr.Linkname = 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jobJSON(t *testing.T, r request) string {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func post(t *testing.T, e *Exec, body []byte) (int, response) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, CheckPath, bytes.NewReader(body)))
	var res response
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
	}
	return rec.Code, res
}

func TestExecRefusesBadRequests(t *testing.T) {
	base := strings.Repeat("a", 40)
	gatesJob := jobJSON(t, request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml"})
	holdoutJob := jobJSON(t, request{Phase: PhaseHoldout, Base: base, Spec: "spec/task.yaml", Holdout: "holdout/holdout.yaml"})
	specJob := jobJSON(t, request{Phase: PhaseSpec, Base: base, Spec: "spec/task.yaml", Runs: 2})
	ok := []entry{{name: entryJob, body: gatesJob}, {name: entryPack}, {name: entryPatch}, {name: "spec/task.yaml"}}
	specOK := func() []entry { return []entry{{name: entryJob, body: specJob}, ok[1], ok[3]} }
	with := func(extra ...entry) []entry { return append(append([]entry(nil), ok...), extra...) }
	job := func(r request) []entry {
		return append([]entry{{name: entryJob, body: jobJSON(t, r)}}, ok[1:]...)
	}
	for name, c := range map[string]struct {
		entries []entry
		want    string
	}{
		"a path outside":      {with(entry{name: "spec/../../x"}), `entry "spec/../../x"`},
		"an absolute path":    {with(entry{name: "/etc/x"}), `entry "/etc/x"`},
		"an unclean path":     {with(entry{name: "spec//x"}), `entry "spec//x"`},
		"a symlink":           {with(entry{name: "spec/x", kind: tar.TypeSymlink}), "not a regular file"},
		"a directory":         {with(entry{name: "spec/d/", kind: tar.TypeDir}), "not a regular file"},
		"an unknown entry":    {with(entry{name: "secrets.env"}), "no entry secrets.env"},
		"a bare spec":         {with(entry{name: "spec"}), "no entry spec"},
		"an entry twice":      {with(entry{name: "spec/task.yaml"}), "comes twice"},
		"no job":              {ok[1:], "a check needs job.json"},
		"no pack":             {[]entry{ok[0], ok[2], ok[3]}, "a check needs"},
		"no patch":            {[]entry{ok[0], ok[1], ok[3]}, "the gates phase needs hand-in.patch"},
		"an unknown field":    {append([]entry{{name: entryJob, body: `{"phase":"gates","token":"x"}`}}, ok[1:]...), "unknown field"},
		"a short base":        {job(request{Phase: PhaseGates, Base: "abc", Spec: "spec/task.yaml"}), `base "abc"`},
		"a branch as base":    {job(request{Phase: PhaseGates, Base: "main", Spec: "spec/task.yaml"}), `base "main"`},
		"a long base":         {job(request{Phase: PhaseGates, Base: base + "a", Spec: "spec/task.yaml"}), `base "` + base + `a"`},
		"no spec":             {job(request{Phase: PhaseGates, Base: base, Spec: "spec/none.yaml"}), `spec "spec/none.yaml"`},
		"a spec outside spec": {job(request{Phase: PhaseGates, Base: base, Spec: entryPatch}), `spec "hand-in.patch"`},
		"gates with a holdout": {with(entry{name: "holdout/holdout.yaml"}),
			"the gates phase runs without the holdout"},
		"gates naming a holdout": {job(request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml", Holdout: "holdout/h.yaml"}),
			"the gates phase runs without the holdout"},
		"a second run without a hand-in": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseRerun, Base: base, Spec: "spec/task.yaml"})}, ok[1], ok[3]},
			"the rerun phase needs hand-in.patch"},
		"a second run with a holdout": {append(job(request{Phase: PhaseRerun, Base: base, Spec: "spec/task.yaml"}), entry{name: "holdout/holdout.yaml"}),
			"the rerun phase runs without the holdout"},
		"a second run that is left out": {job(request{Phase: PhaseRerun, Base: base, Spec: "spec/task.yaml", RerunApart: true}),
			"only the gates phase leaves the second run out"},
		"a second run of a pull request": {job(request{Phase: PhaseRerun, Base: base, Spec: "spec/task.yaml", PullRequest: true}),
			"only the gates phase takes a pull request"},
		"a run with coverage and no hand-in": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseCoverage, Base: base, Spec: "spec/task.yaml"})}, ok[1], ok[3]},
			"the coverage phase needs hand-in.patch"},
		"a run with coverage and a holdout": {append(job(request{Phase: PhaseCoverage, Base: base, Spec: "spec/task.yaml"}), entry{name: "holdout/holdout.yaml"}),
			"the coverage phase runs without the holdout"},
		"gates with skipped tests": {job(request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml", Skipped: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDoubleZero"}}}}),
			"only the rerun phase takes skipped tests"},
		"gates that know what skips": {job(request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml", SkipAnyway: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDoubleZero"}}}}),
			"only the fake and the rerun phase take tests that skip anyway"},
		"gates with the must-pass tests only": {job(request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml", MustsOnly: true}),
			"only the fake phase leaves out all but the must-pass tests"},
		"a second run with the must-pass tests only": {job(request{Phase: PhaseRerun, Base: base, Spec: "spec/task.yaml", MustsOnly: true}),
			"only the fake phase leaves out all but the must-pass tests"},
		"a fake without its patch": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml"})}, ok[1], ok[3]},
			"the fake phase needs hand-in.patch"},
		"a fake with a holdout": {append(job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml"}), entry{name: "holdout/holdout.yaml"}),
			"the fake phase runs without the holdout"},
		"a fake without its second run": {job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml", RerunApart: true}),
			"only the gates phase leaves the second run out"},
		"a fake's pull request": {job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml", PullRequest: true}),
			"only the gates phase takes a pull request"},
		"a fake with skipped tests": {job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml", Skipped: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDoubleZero"}}}}),
			"only the rerun phase takes skipped tests"},
		"a fake with runs": {job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml", Runs: 3}), "only the spec phase takes runs"},
		"gates with runs":  {job(request{Phase: PhaseGates, Base: base, Spec: "spec/task.yaml", Runs: 3}), "only the spec phase takes runs"},
		"a fake with the other tests": {job(request{Phase: PhaseFake, Base: base, Spec: "spec/task.yaml", Others: problems.OthersNever}),
			"only the spec phase takes runs, and what the other tests do in them"},
		"a hidden run without a hand-in": {[]entry{{name: entryJob, body: holdoutJob}, ok[1], ok[3], {name: "holdout/holdout.yaml"}},
			"the holdout phase needs hand-in.patch"},
		"a spec check with a hand-in": {append([]entry{{name: entryJob, body: specJob}}, ok[1:]...), "the spec phase checks no hand-in"},
		"a build with a hand-in":      {job(request{Phase: PhaseBuild, Base: base, Spec: "spec/task.yaml"}), "the build phase checks no hand-in"},
		"a build with runs": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseBuild, Base: base, Spec: "spec/task.yaml", Runs: 2})}, ok[1], ok[3]},
			"only the spec phase takes runs"},
		"what was compiled, and no place for it": {with(entry{name: "cache/ab/" + strings.Repeat("ab", 32) + "-d"}), "no entry cache/ab/"},
		"a spec check with a holdout": {append(specOK(), entry{name: "holdout/holdout.yaml"}),
			"the spec phase runs without the holdout"},
		"a spec check naming a holdout": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseSpec, Base: base,
			Spec: "spec/task.yaml", Holdout: "holdout/h.yaml"})}, ok[1], ok[3]}, "the spec phase runs without the holdout"},
		"a spec check of no spec": {[]entry{{name: entryJob, body: jobJSON(t, request{Phase: PhaseSpec, Base: base, Spec: "spec/none.yaml"})},
			ok[1], ok[3]}, `spec "spec/none.yaml"`},
		"a spec check with no pack": {[]entry{{name: entryJob, body: specJob}, ok[3]}, "a check needs job.json and base.pack"},
		"a hidden run without its holdout": {append([]entry{{name: entryJob, body: holdoutJob}}, ok[1:]...),
			`holdout "holdout/holdout.yaml"`},
		"a holdout outside holdout": {job(request{Phase: PhaseHoldout, Base: base, Spec: "spec/task.yaml", Holdout: "spec/task.yaml"}),
			`holdout "spec/task.yaml"`},
		"another phase": {job(request{Phase: "deploy", Base: base, Spec: "spec/task.yaml"}), `phase "deploy"`},
		"not a tar":     {nil, "bad check request"},
	} {
		body := tarOf(t, c.entries...)
		if c.entries == nil {
			body = []byte("not a tar stream, but long enough to be read as one header block or so" + strings.Repeat("x", 600))
		}
		e := &Exec{Dir: t.TempDir()}
		status, res := post(t, e, body)
		if status != http.StatusBadRequest || !strings.Contains(res.Error, c.want) {
			t.Errorf("%s: %d %q, want %q", name, status, res.Error, c.want)
		}
		if left, _ := os.ReadDir(e.Dir); len(left) != 0 {
			t.Errorf("%s: left %d files behind", name, len(left))
		}
	}

	// One check at a time.
	e := &Exec{Dir: t.TempDir(), MaxJob: 1024}
	e.mu.Lock()
	if status, res := post(t, e, tarOf(t, ok...)); status != http.StatusConflict || !strings.Contains(res.Error, "already running") {
		t.Errorf("busy: %d %q", status, res.Error)
	}
	e.mu.Unlock()
	// A request bigger than MaxJob, twice: the first is done before the
	// second comes.
	for range 2 {
		if status, res := post(t, e, tarOf(t, with(entry{name: "spec/big", body: strings.Repeat("x", 4096)})...)); status != http.StatusBadRequest ||
			!strings.Contains(res.Error, "too large") {
			t.Errorf("too big: %d %q", status, res.Error)
		}
	}
}

func TestExecErrors(t *testing.T) {
	t.Setenv("GOTOOLCHAIN", "local") // as in the checker's image
	j := sandboxJob(t, rightDouble, true)
	ctx := context.Background()
	r, err := problems.Checker{}.Resolve(ctx, problems.Input{Spec: j.Spec, Repo: j.Repo, Base: j.Base, Head: j.Head})
	if err != nil {
		t.Fatal(err)
	}
	pack, err := packCommit(ctx, "git", j.Repo, r.Base)
	if err != nil {
		t.Fatal(err)
	}
	files, specFile, err := filesOf(dirSpec, j.Spec.File, j.Spec.Dir, lockedSources(j.Spec.Spec.Tests.Files))
	if err != nil {
		t.Fatal(err)
	}
	hidden, holdoutFile, err := filesOf(dirHoldout, j.Holdout.File, j.Holdout.Dir, lockedSources(j.Holdout.Spec.Files))
	if err != nil {
		t.Fatal(err)
	}
	gates := request{Phase: PhaseGates, Base: r.Base, Spec: specFile}
	run := func(req request, pack []byte, files map[string][]byte) (int, response) {
		t.Helper()
		body, err := jobTar(req, pack, r.Patch, files)
		if err != nil {
			t.Fatal(err)
		}
		return post(t, &Exec{Dir: t.TempDir()}, body)
	}
	merged := func(edit func(map[string][]byte)) map[string][]byte {
		m := map[string][]byte{}
		for k, v := range files {
			m[k] = v
		}
		edit(m)
		return m
	}

	// The real thing passes. A checker that doesn't run the tests a second
	// time in another pod gets both runs from this one.
	last := func(v *problems.Verdict) string { return v.Gates[len(v.Gates)-1].Name }
	if status, res := run(gates, pack, files); status != http.StatusOK || res.Verdict == nil || !res.Verdict.Passed || last(res.Verdict) != problems.GateRerun {
		t.Fatalf("the gates: %d %+v", status, res)
	}
	first, second := gates, gates
	first.RerunApart, second.Phase = true, PhaseRerun
	if status, res := run(first, pack, files); status != http.StatusOK || res.Verdict == nil || !res.Verdict.Passed || last(res.Verdict) != problems.GateKeepPassing || res.Rerun != nil {
		t.Fatalf("the gates without the second run: %d %+v", status, res)
	}
	if status, res := run(second, pack, files); status != http.StatusOK || res.Rerun == nil || !res.Rerun.Passed || res.Rerun.Base != r.Base || res.Verdict != nil {
		t.Fatalf("the second run: %d %+v", status, res)
	}
	// A fake gets all of it from one pod. A checker from before that phase checks it in the
	// two above, and says in the second one too what skips on the base.
	fake := gates
	fake.Phase, fake.SkipAnyway = PhaseFake, []problems.PackageTests{{Package: "./calc", Tests: []string{"TestDatabase"}}}
	if status, res := run(fake, pack, files); status != http.StatusOK || res.Verdict == nil || !res.Verdict.Passed || last(res.Verdict) != problems.GateRerun || res.Rerun != nil {
		t.Fatalf("a fake: %d %+v", status, res)
	}
	second.SkipAnyway = fake.SkipAnyway
	if status, res := run(second, pack, files); status != http.StatusOK || res.Rerun == nil || !res.Rerun.Passed {
		t.Fatalf("a fake's second run: %d %+v", status, res)
	}
	third := gates
	third.Phase = PhaseCoverage
	if status, res := run(third, pack, files); status != http.StatusOK || res.Coverage == nil || res.Coverage.Coverage != (problems.Coverage{Statements: 1, Run: 1}) ||
		res.Coverage.NotRun != nil || res.Verdict != nil || res.Rerun != nil {
		t.Fatalf("the run with coverage: %d %+v", status, res)
	}
	// The spec phase runs the tests on the base, with no hand-in and no
	// holdout, as many times as asked, and answers with their card.
	specReq := request{Phase: PhaseSpec, Base: r.Base, Spec: specFile, Runs: 2}
	body, err := jobTar(specReq, pack, nil, files)
	if err != nil {
		t.Fatal(err)
	}
	if names, _ := tarEntries(t, body); slices.Contains(names, entryPatch) {
		t.Fatalf("the spec phase's entries %v", names)
	}
	status, res := post(t, &Exec{Dir: t.TempDir()}, body)
	if c := res.Card; status != http.StatusOK || c == nil || res.Verdict != nil || c.Base != r.Base || c.Runs != 2 || c.Runner.Kind != "sandbox" ||
		len(c.Tests) != 1 || !slices.Equal(c.Tests[0].Results, []string{"fail", "fail"}) || len(c.Fakes) != 0 || c.Risk.Level != "" {
		t.Fatalf("the spec phase: %d %+v", status, res)
	}
	// A spec phase that runs too often is the spec check's own error.
	specReq.Runs = problems.MaxRuns + 1
	if body, err = jobTar(specReq, pack, nil, files); err != nil {
		t.Fatal(err)
	}
	if status, res := post(t, &Exec{Dir: t.TempDir()}, body); status != http.StatusInternalServerError || !strings.Contains(res.Error, "want 1 to") {
		t.Errorf("too many runs: %d %+v", status, res)
	}
	// The build phase answers with what is in go's build cache, so it has to know where that is.
	if body, err = jobTar(request{Phase: PhaseBuild, Base: r.Base, Spec: specFile}, pack, nil, files); err != nil {
		t.Fatal(err)
	}
	if status, res := post(t, &Exec{Dir: t.TempDir()}, body); status != http.StatusInternalServerError || !strings.Contains(res.Error, "doesn't know where go's build cache is") {
		t.Errorf("a build without a cache: %d %+v", status, res)
	}
	// With the paths no hand-in may change.
	protected := gates
	protected.Protected = []string{"calc/double.go"}
	if status, res := run(protected, pack, files); status != http.StatusOK || res.Verdict.Passed {
		t.Errorf("a protected path: %d %+v", status, res.Verdict)
	}
	// A base this Go can't load is the environment's problem.
	writeFile(t, j.Repo, "go.mod", "module example.com/calc\n\ngo 1.99\n")
	git(t, j.Repo, "commit", "-q", "-am", "a newer go")
	newer := git(t, j.Repo, "rev-parse", "main")
	newerPack, err := packCommit(ctx, "git", j.Repo, newer)
	if err != nil {
		t.Fatal(err)
	}
	newerGates := gates
	newerGates.Base = newer
	if status, res := run(newerGates, newerPack, files); status != http.StatusInternalServerError || res.Kind != kindEnvironment ||
		!strings.Contains(res.Error, "requires go >= 1.99") {
		t.Errorf("a newer go line: %d %+v", status, res)
	}
	if body, err = jobTar(request{Phase: PhaseSpec, Base: newer, Spec: specFile, Runs: 1}, newerPack, nil, files); err != nil {
		t.Fatal(err)
	}
	if status, res := post(t, &Exec{Dir: t.TempDir()}, body); status != http.StatusInternalServerError || res.Kind != kindEnvironment || res.Card != nil ||
		!strings.Contains(res.Error, "requires go >= 1.99") {
		t.Errorf("a spec whose base has a newer go line: %d %+v", status, res)
	}
	// A pack that doesn't hold the base.
	other := gates
	other.Base = strings.Repeat("b", 40)
	if status, res := run(other, pack, files); status != http.StatusInternalServerError ||
		!strings.Contains(res.Error, "doesn't hold commit") || res.Kind != "" {
		t.Errorf("another base: %d %+v", status, res)
	}
	if status, res := run(gates, []byte("PACK"), files); status != http.StatusInternalServerError ||
		!strings.Contains(res.Error, "the base's pack: git index-pack") {
		t.Errorf("a broken pack: %d %+v", status, res)
	}
	// A locked test that isn't what the spec pins is the spec's error, and
	// names the file as the spec does.
	edited := merged(func(m map[string][]byte) { m["spec/tests/double_test.go"] = []byte("package calc\n") })
	if status, res := run(gates, pack, edited); status != http.StatusInternalServerError || res.Kind != kindSpec ||
		!strings.Contains(res.Error, "spec/task.yaml: locked test tests/double_test.go") || strings.Contains(res.Error, os.TempDir()) {
		t.Errorf("an edited locked test: %d %+v", status, res)
	}
	// So is one that doesn't load.
	broken := merged(func(m map[string][]byte) { m["spec/task.yaml"] = []byte("kind: nothing\n") })
	if status, res := run(gates, pack, broken); status != http.StatusInternalServerError || res.Kind != kindSpec {
		t.Errorf("a spec that doesn't load: %d %+v", status, res)
	}
	// A hidden test that isn't what the holdout pins is the holdout's.
	req := request{Phase: PhaseHoldout, Base: r.Base, Spec: specFile, Holdout: holdoutFile}
	withHidden := merged(func(m map[string][]byte) {
		for k, v := range hidden {
			m[k] = v
		}
	})
	if status, res := run(req, pack, withHidden); status != http.StatusOK || res.Report == nil || !res.Report.Passed {
		t.Fatalf("the hidden run: %d %+v", status, res)
	}
	withHidden["holdout/hidden/hidden_test.go"] = []byte("package calc\n")
	if status, res := run(req, pack, withHidden); status != http.StatusInternalServerError || res.Kind != kindHoldout {
		t.Errorf("an edited hidden test: %d %+v", status, res)
	}

	// A check writes only under the executor's Dir, so a pod whose one
	// writable place is Dir can check.
	dir := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(dir, "nowhere"))
	body, err = jobTar(gates, pack, r.Patch, files)
	if err != nil {
		t.Fatal(err)
	}
	if status, res := post(t, &Exec{Dir: dir}, body); status != http.StatusOK || res.Verdict == nil || !res.Verdict.Passed {
		t.Errorf("with no TMPDIR: %d %+v", status, res)
	}
}

// Checks on the same base share its pack, also those that begin at the same time. One that
// can't be made takes nothing away.
func TestPacksShared(t *testing.T) {
	ctx, remote := t.Context(), newRemote(t, map[int]string{1: rightDouble})
	base, other := git(t, remote, "rev-parse", "main"), git(t, remote, "rev-parse", "refs/pull/1/head")
	var p packs
	got := make([][]byte, 4)
	var all sync.WaitGroup
	for i := range got {
		all.Go(func() {
			var err error
			if got[i], err = p.of(ctx, "git", remote, base); err != nil || len(got[i]) == 0 {
				t.Errorf("a pack of %d bytes, %v", len(got[i]), err)
			}
		})
	}
	all.Wait()
	if t.Failed() {
		return
	}
	if _, err := p.of(ctx, "git", remote, strings.Repeat("d", 40)); err == nil {
		t.Error("a commit that isn't there packed")
	}
	last, err := p.of(ctx, "git", remote, base)
	if err != nil {
		t.Fatal(err)
	}
	for _, pack := range got {
		if &pack[0] != &last[0] {
			t.Error("the same base was packed twice")
		}
	}
	for i, commit := range []string{other, base} {
		pack, err := p.of(ctx, "git", remote, commit)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "base.pack"), pack, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := unpackBase(ctx, "git", filepath.Join(dir, "repo"), filepath.Join(dir, "base.pack"), commit); err != nil {
			t.Errorf("pack %d isn't of its commit: %v", i, err)
		}
	}
}

func TestPackCommit(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, map[int]string{1: rightDouble})
	// A submodule in the tree: its commit isn't in the repository.
	git(t, remote, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("c", 40)+",vendor/lib")
	git(t, remote, "commit", "-q", "-m", "a submodule")
	base := git(t, remote, "rev-parse", "main")
	pack, err := packCommit(ctx, "git", remote, base)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "base.pack"), pack, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := unpackBase(ctx, "git", filepath.Join(dir, "repo"), filepath.Join(dir, "base.pack"), base)
	if err != nil {
		t.Fatal(err)
	}
	// The same tree, and none of its history.
	if got, want := git(t, repo, "rev-parse", base+"^{tree}"), git(t, remote, "rev-parse", base+"^{tree}"); got != want {
		t.Errorf("tree %s, want %s", got, want)
	}
	if n := git(t, repo, "rev-list", "--count", base); n != "1" {
		t.Errorf("%s commits, want 1", n)
	}
	if out := git(t, repo, "cat-file", "-p", base+":calc/double.go"); out+"\n" != baseDouble {
		t.Errorf("calc/double.go %q", out)
	}
	if _, err := packCommit(ctx, "git", remote, strings.Repeat("d", 40)); err == nil {
		t.Error("a commit that isn't there packed")
	}

	// A repository with SHA-256 object names.
	sha256Repo := t.TempDir()
	git(t, sha256Repo, "init", "-q", "--object-format=sha256", "-b", "main")
	writeFile(t, sha256Repo, "calc/double.go", baseDouble)
	git(t, sha256Repo, "add", ".")
	git(t, sha256Repo, "commit", "-q", "-m", "base")
	base256 := git(t, sha256Repo, "rev-parse", "main")
	pack, err = packCommit(ctx, "git", sha256Repo, base256)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "base256.pack"), pack, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err = unpackBase(ctx, "git", filepath.Join(dir, "repo256"), filepath.Join(dir, "base256.pack"), base256)
	if err != nil || len(base256) != 64 {
		t.Fatal(base256, err)
	}
	if out := git(t, repo, "cat-file", "-p", base256+":calc/double.go"); out+"\n" != baseDouble {
		t.Errorf("sha256: calc/double.go %q", out)
	}
}
