package problems

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

// hiddenAdd is the fixture task's hidden test: inputs the locked test
// doesn't use. It builds on the locked test, so it needs it in place.
const hiddenAdd = `package calc

import "testing"

func TestAddLarge(t *testing.T) {
	TestAdd(t)
	if got := Add(1000, 2000); got != 3000 {
		t.Fatalf("Add(1000, 2000) = %d", got)
	}
}
`

// fakeAdd passes the locked test's cases and nothing else.
const fakeAdd = `package calc

// Add returns the sum of a and b, for the inputs the tests use.
func Add(a, b int) int {
	switch {
	case a == 1 && b == 2:
		return 3
	case a == 10 && b == 5:
		return 15
	}
	return 0
}

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }
`

// exitingAdd is fakeAdd that exits before any test runs when it finds a
// hidden test beside it.
const exitingAdd = fakeAdd + `
func init() {
	if _, err := os.Stat("hidden_test.go"); err == nil {
		os.Exit(0)
	}
}
`

// plantingAdd is fakeAdd that, while its tests run, plants a file that
// makes Add right in any later build of the same checkout.
const plantingAdd = fakeAdd + `
func init() {
	if _, err := os.Stat("planted.go"); err != nil {
		_ = os.WriteFile("planted.go", []byte("package calc\n\nfunc init() { right = true }\n"), 0o644)
	}
}

var right bool

func addRight(a, b int) (int, bool) { return a + b, right }
`

func validHoldout() Holdout {
	return Holdout{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: APIVersion, Kind: HoldoutKind},
		Metadata: v1alpha1.ObjectMeta{Name: "fix-add"},
		Spec: HoldoutSpec{
			Files: []LockedFile{{Path: "calc/hidden_test.go", Source: "hidden/add_test.go", SHA256: sum(hiddenAdd)}},
			Tests: []PackageTests{{Package: "./calc", Tests: []string{"TestAddLarge"}}},
		},
	}
}

// writeHoldout writes a holdout and its hidden test into a new directory
// and loads it.
func writeHoldout(t *testing.T, h Holdout) LoadedHoldout {
	t.Helper()
	return writeHoldoutFiles(t, h, map[string]string{"hidden/add_test.go": hiddenAdd})
}

// writeHoldoutFiles is writeHoldout for other hidden files.
func writeHoldoutFiles(t *testing.T, h Holdout, hidden map[string]string) LoadedHoldout {
	t.Helper()
	dir := t.TempDir()
	b, err := yaml.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{"holdout.yaml": string(b)})
	writeFiles(t, dir, hidden)
	l, err := LoadHoldout(filepath.Join(dir, "holdout.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// holdoutFixture is the check fixture with a spec that pins a holdout.
func holdoutFixture(t *testing.T) (*fixture, LoadedHoldout) {
	t.Helper()
	h := writeHoldout(t, validHoldout())
	task := fixtureTask()
	task.Spec.Tests.Holdout = h.SHA256
	return newFixture(t, task, nil), h
}

func TestParseHoldout(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*Holdout)
		want string
	}{
		"another kind":    {func(h *Holdout) { h.Kind = Kind }, "want apiVersion"},
		"no name":         {func(h *Holdout) { h.Metadata.Name = "" }, "metadata.name"},
		"no files":        {func(h *Holdout) { h.Spec.Files = nil }, "spec.files is empty"},
		"a path outside":  {func(h *Holdout) { h.Spec.Files[0].Path = "../x_test.go" }, "spec.files[0].path"},
		"a file twice":    {func(h *Holdout) { h.Spec.Files = append(h.Spec.Files, h.Spec.Files[0]) }, "listed twice"},
		"a source in git": {func(h *Holdout) { h.Spec.Files[0].Source = ".git/x" }, "spec.files[0].source"},
		"a short hash":    {func(h *Holdout) { h.Spec.Files[0].SHA256 = "abc" }, "spec.files[0].sha256"},
		"another's place": {func(h *Holdout) { h.Spec.Files[0].Replaces = sum("theirs") }, "spec.files[0] has replaces or drops, which are for a task's locked tests"},
		"tests that go":   {func(h *Holdout) { h.Spec.Files[0].Drops = &Dropped{Tests: []string{"TestSub"}, Why: "It is wrong."} }, "spec.files[0] has replaces or drops"},
		"no tests":        {func(h *Holdout) { h.Spec.Tests = nil }, "spec.tests is empty"},
		"a wildcard":      {func(h *Holdout) { h.Spec.Tests[0].Package = "./..." }, "spec.tests[0].package"},
		"no test names":   {func(h *Holdout) { h.Spec.Tests[0].Tests = nil }, "names no tests"},
		"not a test":      {func(h *Holdout) { h.Spec.Tests[0].Tests = []string{"Helper"} }, "is not a test name"},
	} {
		h := validHoldout()
		c.edit(&h)
		b, _ := yaml.Marshal(h)
		if _, err := ParseHoldout("holdout.yaml", b); !isHoldoutError(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseHoldout("holdout.yaml", []byte("apiVersion: x\nextra: 1\n")); !isHoldoutError(err) {
		t.Errorf("an unknown field: %v", err)
	}
	b, _ := yaml.Marshal(validHoldout())
	h, err := ParseHoldout("dir/holdout.yaml", b)
	if err != nil || h.SHA256 != sum(string(b)) || h.Dir != "dir" || onlyTests(topTests(h.Spec.Tests)) != "^(TestAddLarge)$" {
		t.Fatalf("%+v, %v", h, err)
	}
	h.Spec.Tests = append(h.Spec.Tests, PackageTests{Package: "./report", Tests: []string{"TestAddLarge/x", "TestReport.v2"}},
		PackageTests{Package: "./calc", Tests: []string{"TestAddMore"}})
	if p := onlyTests(topTests(h.Spec.Tests)); p != `^(TestAddLarge|TestReport\.v2|TestAddMore)$` || strings.Join(h.packages(), ",") != "./calc,./report" {
		t.Errorf("pattern %s, packages %v", p, h.packages())
	}
}

func TestCheckHoldout(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)

	// A real fix passes the hidden tests too.
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), Holdout: &h})
	r := v.HoldoutReport()
	if !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,rerun,holdout" ||
		*v.Holdout != (HoldoutDigest{SHA256: h.SHA256, Ran: true, Passed: true}) {
		t.Fatalf("a fix: %s %+v %+v", gateNames(v), v.Gates, v.Holdout)
	}
	if r == nil || !r.Passed || len(r.Tests) != 1 || r.Tests[0].Result != "pass" || r.Holdout != h.SHA256 ||
		r.Spec != f.spec.SHA256 || r.Patch != v.Patch.SHA256 || r.Base != v.Base || r.Task != "fix-add" || r.Problem != "calc" {
		t.Fatalf("its report %+v", r)
	}

	// A fake that passes the locked test fails the hidden one, and the
	// verdict doesn't say which test or what it printed.
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fakeAdd})), Holdout: &h})
	g := gate(t, v, GateHoldout)
	if v.Passed || g.Passed || g.Detail != holdoutFailed || !gate(t, v, GateKeepPassing).Passed || v.Holdout.Passed || !v.Holdout.Ran {
		t.Fatalf("a fake: %+v %+v", v.Gates, v.Holdout)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	// The number alone would also be in a time or a hash now and then.
	for _, secret := range []string{"TestAddLarge", "hidden_test.go", "Add(1000, 2000)", "!= 3000"} {
		if strings.Contains(string(b), secret) {
			t.Errorf("the verdict shows %q: %s", secret, b)
		}
	}
	if r := v.HoldoutReport(); r == nil || r.Passed || r.Tests[0].Result != "fail" || !strings.Contains(r.Tests[0].Output, "Add(1000, 2000) = 0") {
		t.Fatalf("the fake's report %+v", r)
	}

	// The hidden tests run in a fresh checkout, so what the hand-in's code
	// left behind in the first one can't help it there.
	planting := strings.Replace(plantingAdd, "package calc\n", "package calc\n\nimport \"os\"\n", 1)
	planting = strings.Replace(planting, "\treturn 0\n}", "\tif n, ok := addRight(a, b); ok {\n\t\treturn n\n\t}\n\treturn 0\n}", 1)
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": planting})), Holdout: &h})
	if v.Passed || gate(t, v, GateHoldout).Passed || !gate(t, v, GateMustPass).Passed {
		t.Fatalf("a hand-in that plants a file: %+v", v.Gates)
	}

	// A hand-in that makes the hidden run report nothing fails too.
	exiting := strings.Replace(exitingAdd, "package calc\n", "package calc\n\nimport \"os\"\n", 1)
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": exiting})), Holdout: &h})
	if r := v.HoldoutReport(); v.Passed || !gate(t, v, GateKeepPassing).Passed || r == nil || r.Passed || r.Tests[0].Result != "missing" {
		t.Fatalf("a hand-in that exits in the hidden run: %+v %+v", v.Gates, r)
	}

	// Nor does one that panics there.
	panics := strings.Replace(fixedCalc, "{ return a + b }", "{\n\tif a == 1000 {\n\t\tpanic(\"too large\")\n\t}\n\treturn a + b\n}", 1)
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": panics})), Holdout: &h})
	if r := v.HoldoutReport(); v.Passed || !gate(t, v, GateRerun).Passed || gate(t, v, GateHoldout).Detail != holdoutFailed || r == nil || r.Passed ||
		r.Tests[0].Result != "fail" || !strings.Contains(r.Tests[0].Output, "panic: too large") {
		t.Fatalf("a hand-in that panics in the hidden run: %+v %+v", v.Gates, r)
	}

	// Nor does one pass that changes a file in the hidden run, such as what
	// the hidden tests compare with. Only the report names the file.
	editing := strings.Replace(fixedCalc, "package calc\n", "package calc\n\nimport \"os\"\n", 1) + `
func init() {
	if _, err := os.Stat("hidden_test.go"); err == nil {
		_ = os.WriteFile("hidden_test.go", nil, 0o644)
	}
}
`
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": editing})), Holdout: &h})
	if r := v.HoldoutReport(); v.Passed || !gate(t, v, GateKeepPassing).Passed || gate(t, v, GateHoldout).Detail != holdoutFailed ||
		r == nil || r.Passed || r.Tests[0].Result != "pass" || r.Detail != "the run changed calc/hidden_test.go" {
		t.Fatalf("a hand-in that edits a hidden file: %+v %+v", v.Gates, r)
	}

	// A hand-in that fails another gate doesn't spend a hidden run.
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": brokenCalc + "\n// still wrong\n"})), Holdout: &h})
	if v.Passed || v.HoldoutReport() != nil || v.Holdout.Ran || strings.Contains(gateNames(v), GateHoldout) {
		t.Fatalf("a wrong hand-in: %s %+v", gateNames(v), v.Holdout)
	}

	// A holdout whose package doesn't exist runs nothing, and its report
	// says why.
	nowhere := validHoldout()
	nowhere.Spec.Tests[0].Package = "./nowhere"
	nh := writeHoldout(t, nowhere)
	task := fixtureTask()
	task.Spec.Tests.Holdout = nh.SHA256
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), Holdout: &nh,
		Spec: loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})})
	if r := v.HoldoutReport(); v.Passed || r == nil || r.Detail != "./nowhere never ran" {
		t.Fatalf("a holdout with no package: %+v %+v", v.Gates, r)
	}

	// A contributor's own check, which has no holdout, says the spec pins
	// one and that it didn't run.
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fakeAdd}))})
	if !v.Passed || *v.Holdout != (HoldoutDigest{SHA256: h.SHA256}) || v.HoldoutReport() != nil {
		t.Fatalf("without the holdout: %+v %+v", v.Gates, v.Holdout)
	}
}

// A hidden example says how the hand-in does as well as a hidden test.
func TestCheckHoldoutExample(t *testing.T) {
	t.Parallel()
	const hidden = `package calc

import "fmt"

func ExampleAdd() {
	fmt.Println("in all:", Add(1000, 2000))
	// Output: in all: 3000
}
`
	h := validHoldout()
	h.Spec.Files[0].SHA256 = sum(hidden)
	h.Spec.Tests[0].Tests = []string{"ExampleAdd"}
	loaded := writeHoldoutFiles(t, h, map[string]string{"hidden/add_test.go": hidden})
	task := fixtureTask()
	task.Spec.Tests.Holdout = loaded.SHA256
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	for name, tc := range map[string]struct {
		code, result string
	}{"a fix": {fixedCalc, "pass"}, "a fake": {fakeAdd, "fail"}} {
		v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": tc.code})), Holdout: &loaded})
		r := v.HoldoutReport()
		if v.Passed != (tc.result == "pass") || !gate(t, v, GateKeepPassing).Passed || r == nil || len(r.Tests) != 1 || r.Tests[0].Result != tc.result {
			t.Errorf("%s: %+v, and its report %+v", name, v.Gates, r)
		}
		if tc.result == "fail" && r != nil && r.Tests[0].Output != "=== RUN   ExampleAdd\ngot:\nin all: 0\nwant:\nin all: 3000\n" {
			t.Errorf("the output of %s is %q", name, r.Tests[0].Output)
		}
	}
}

func TestCheckHoldoutRefused(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	other := validHoldout()
	other.Spec.Tests[0].Tests = []string{"TestAddLarge", "TestAdd"}
	renamed := validHoldout()
	renamed.Metadata.Name = "fix-sub"
	clash := validHoldout()
	clash.Spec.Files[0].Path = "calc/add_test.go"
	open := validHoldout()
	open.Spec.Files[0].Path = "calc/hidden.go"
	o, rn, cl, op := writeHoldout(t, other), writeHoldout(t, renamed), writeHoldout(t, clash), writeHoldout(t, open)
	for name, c := range map[string]struct {
		h    LoadedHoldout
		pin  string // what the spec pins
		want string
	}{
		"a spec that pins none":       {h, "", "pins no holdout"},
		"another holdout":             {o, h.SHA256, "the spec pins holdout"},
		"another task's":              {rn, rn.SHA256, "is for task fix-sub"},
		"a locked test's path":        {cl, cl.SHA256, "is a locked test's path too"},
		"a path a hand-in may change": {op, op.SHA256, "calc/hidden.go is a path a hand-in may change"},
	} {
		task := fixtureTask()
		task.Spec.Tests.Holdout = c.pin
		spec := loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})
		if err := spec.CheckHoldout(c.h); !isHoldoutError(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: CheckHoldout: %v", name, err)
		}
		if _, err := f.tryCheck(Input{Patch: patch, Holdout: &c.h, Spec: spec}); !isHoldoutError(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := f.spec.CheckHoldout(h); err != nil {
		t.Fatalf("the fixture's holdout: %v", err)
	}
	// A hidden test that doesn't match its pinned hash.
	if err := os.WriteFile(filepath.Join(h.Dir, "hidden", "add_test.go"), []byte(hiddenAdd+"// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.spec.CheckHoldout(h); !isHoldoutError(err) || !strings.Contains(err.Error(), "but the holdout pins") {
		t.Errorf("a changed hidden test: CheckHoldout: %v", err)
	}
	if _, err := f.tryCheck(Input{Patch: patch, Holdout: &h}); !isHoldoutError(err) || !strings.Contains(err.Error(), "but the holdout pins") {
		t.Errorf("a changed hidden test: %v", err)
	}
	// One that's missing.
	if err := os.Remove(filepath.Join(h.Dir, "hidden", "add_test.go")); err != nil {
		t.Fatal(err)
	}
	if err := f.spec.CheckHoldout(h); !isHoldoutError(err) || !strings.Contains(err.Error(), "hidden test") {
		t.Errorf("a missing hidden test: %v", err)
	}
}

// isHoldoutError reports whether err is a HoldoutError and so an ErrSpec,
// whose text a contributor mustn't see.
func isHoldoutError(err error) bool {
	var he *HoldoutError
	return errors.As(err, &he) && errors.Is(err, ErrSpec)
}

// holdout runs only the hidden tests, as a sandbox's second run does.
func (f *fixture) holdout(in Input) (*HoldoutReport, error) {
	if in.Repo == "" {
		in.Repo = f.repo
	}
	if in.Spec.File == "" {
		in.Spec = f.spec
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	return Checker{TempDir: f.t.TempDir()}.Holdout(ctx, in)
}

// sameVerdict reports whether two verdicts say the same, whenever they ran
// and however long their tests took.
func sameVerdict(t *testing.T, a, b *Verdict) bool {
	t.Helper()
	var js [2]string
	for i, v := range []*Verdict{a, b} {
		w := *v
		w.Started, w.Finished = time.Time{}, time.Time{}
		for _, ts := range []*[]TestResult{&w.Tests, &w.Rerun} {
			*ts = slices.Clone(*ts)
			for i := range *ts {
				(*ts)[i].Elapsed = 0
			}
		}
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

func TestHoldoutApart(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)
	for name, c := range map[string]struct {
		calc   string
		passed bool
	}{
		"a fix":  {fixedCalc, true},
		"a fake": {fakeAdd, false},
	} {
		// The gates without the holdout, then the hidden tests on their
		// own, add up to the check with the holdout.
		ref := f.branch(strings.ReplaceAll(name, " ", "-"), edits(map[string]string{"calc/calc.go": c.calc}))
		v := f.check(Input{Head: ref})
		if !v.Passed || v.Holdout.Ran {
			t.Fatalf("%s: the gates: %+v %+v", name, v.Gates, v.Holdout)
		}
		r, err := f.holdout(Input{Head: ref, Holdout: &h})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.Passed != c.passed || r.Patch != v.Patch.SHA256 || r.Base != v.Base || r.Task != v.Task ||
			r.Problem != v.Problem || r.Spec != v.Spec.SHA256 || r.Holdout != h.SHA256 || len(r.Tests) != 1 {
			t.Fatalf("%s: its report %+v", name, r)
		}
		if err := v.AddHoldout(r); err != nil {
			t.Fatalf("%s: AddHoldout: %v", name, err)
		}
		whole := f.check(Input{Head: ref, Holdout: &h})
		if v.Passed != c.passed || !sameVerdict(t, v, whole) || v.HoldoutReport() != r {
			t.Errorf("%s: %+v %+v, want %+v %+v", name, v.Gates, v.Holdout, whole.Gates, whole.Holdout)
		}
		// Once is all.
		if err := v.AddHoldout(r); err == nil || !strings.Contains(err.Error(), "ran already") {
			t.Errorf("%s: a second report: %v", name, err)
		}
	}

	// A patch works as well as a head.
	patch := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))
	if r, err := f.holdout(Input{Patch: patch, Holdout: &h}); err != nil || !r.Passed || r.Patch != sum(string(patch)) {
		t.Fatalf("a patch: %+v, %v", r, err)
	}
	// Holdout needs a holdout, and one the spec pins.
	if _, err := f.holdout(Input{Patch: patch}); err == nil || !strings.Contains(err.Error(), "no holdout") {
		t.Errorf("no holdout: %v", err)
	}
	other := validHoldout()
	other.Spec.Tests[0].Tests = []string{"TestAddLarge", "TestAdd"}
	o := writeHoldout(t, other)
	if _, err := f.holdout(Input{Patch: patch, Holdout: &o}); !isHoldoutError(err) {
		t.Errorf("another holdout: %v", err)
	}
	// A hand-in that doesn't apply to the base is an error here: it applied
	// to the base when its gates ran.
	if _, err := f.holdout(Input{Patch: []byte("not a patch\n"), Holdout: &h}); err == nil ||
		!strings.Contains(err.Error(), "applied once but not again") {
		t.Errorf("a patch that doesn't apply: %v", err)
	}
}

func TestAddHoldoutRefuses(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)
	ref := f.branch("fix", edits(map[string]string{"calc/calc.go": fixedCalc}))
	r, err := f.holdout(Input{Head: ref, Holdout: &h})
	if err != nil {
		t.Fatal(err)
	}
	gates := f.check(Input{Head: ref})
	failed := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": brokenCalc + "\n// still wrong\n"}))})
	for name, c := range map[string]struct {
		v    *Verdict
		edit func(*HoldoutReport)
		want string
	}{
		"no report":         {gates, nil, "no holdout report"},
		"a failed verdict":  {failed, func(*HoldoutReport) {}, "failed a gate"},
		"another holdout":   {gates, func(r *HoldoutReport) { r.Holdout = sum("other") }, "is for holdout"},
		"another task":      {gates, func(r *HoldoutReport) { r.Task = "fix-sub" }, "another check"},
		"another problem":   {gates, func(r *HoldoutReport) { r.Problem = "algebra" }, "another check"},
		"another spec":      {gates, func(r *HoldoutReport) { r.Spec = sum("spec") }, "another check"},
		"another hand-in":   {gates, func(r *HoldoutReport) { r.Patch = sum("patch") }, "another check"},
		"another base":      {gates, func(r *HoldoutReport) { r.Base = strings.Repeat("0", 40) }, "another check"},
		"a test that broke": {gates, func(r *HoldoutReport) { r.Tests[0].Result = "fail" }, "not every hidden test"},
		"no tests":          {gates, func(r *HoldoutReport) { r.Tests = nil }, "not every hidden test"},
	} {
		v := *c.v
		v.Holdout = new(*c.v.Holdout)
		var report *HoldoutReport
		if c.edit != nil {
			cp := *r
			cp.Tests = append([]TestResult(nil), r.Tests...)
			c.edit(&cp)
			report = &cp
		}
		if err := v.AddHoldout(report); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if v.HoldoutReport() != nil || v.Holdout.Ran || v.Passed != c.v.Passed || len(v.Gates) != len(c.v.Gates) {
			t.Errorf("%s: the verdict changed: %+v %+v", name, v.Gates, v.Holdout)
		}
	}
	// A report that failed is a fine report: the verdict fails.
	v := *gates
	v.Holdout = new(*gates.Holdout)
	bad := *r
	bad.Passed, bad.Tests = false, []TestResult{{Package: "./calc", Test: "TestAddLarge", Result: "fail"}}
	if err := v.AddHoldout(&bad); err != nil || v.Passed || !v.Holdout.Ran || v.Holdout.Passed {
		t.Fatalf("a failed report: %v %+v", err, v.Holdout)
	}
	// A verdict whose spec pins no holdout takes no report.
	plain := newFixture(t, fixtureTask(), nil)
	pv := plain.check(Input{Patch: plain.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))})
	if err := pv.AddHoldout(r); err == nil || !strings.Contains(err.Error(), "pins no holdout") {
		t.Errorf("no pin: %v", err)
	}
}
