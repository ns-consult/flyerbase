package problems

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	dir := t.TempDir()
	b, err := yaml.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{"holdout.yaml": string(b), "hidden/add_test.go": hiddenAdd})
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
	if err != nil || h.SHA256 != sum(string(b)) || h.Dir != "dir" || h.runPattern() != "^(TestAddLarge)$" {
		t.Fatalf("%+v, %v", h, err)
	}
	h.Spec.Tests = append(h.Spec.Tests, PackageTests{Package: "./report", Tests: []string{"TestAddLarge/x", "TestReport.v2"}},
		PackageTests{Package: "./calc", Tests: []string{"TestAddMore"}})
	if p := h.runPattern(); p != `^(TestAddLarge|TestReport\.v2|TestAddMore)$` || strings.Join(h.packages(), ",") != "./calc,./report" {
		t.Errorf("pattern %s, packages %v", p, h.packages())
	}
}

func TestCheckHoldout(t *testing.T) {
	t.Parallel()
	f, h := holdoutFixture(t)

	// A real fix passes the hidden tests too.
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), Holdout: &h})
	r := v.HoldoutReport()
	if !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,holdout" ||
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
	for _, secret := range []string{"TestAddLarge", "hidden_test.go", "Add(1000, 2000)", "3000"} {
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
