package problems

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// nowhere is a module no module cache has, and goSumNowhere the go.sum
// lines that let go look for it rather than refuse a missing entry.
const (
	nowhereMod   = "module example.com/fixture\n\ngo 1.22\n\nrequire example.com/nowhere v1.0.0\n"
	goSumNowhere = "example.com/nowhere v1.0.0 h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n" +
		"example.com/nowhere v1.0.0/go.mod h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=\n"
	usesNowhere = "package %s\n\nimport _ \"example.com/nowhere/x\"\n"
)

func uses(pkg string) string { return strings.Replace(usesNowhere, "%s", pkg, 1) }

func TestCheckNeedsTheBaseToLoad(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	fix := f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))

	// A base whose go line is newer than this Go is the check's problem:
	// an error, and no verdict.
	newer := f.branch("newer-go", edits(map[string]string{"go.mod": "module example.com/fixture\n\ngo 1.99\n"}))
	if v, err := f.tryCheck(Input{Base: newer, Patch: fix}); !errors.Is(err, ErrEnvironment) || v != nil ||
		!strings.Contains(err.Error(), "requires go >= 1.99") {
		t.Fatalf("a newer go line: %+v, %v", v, err)
	}

	// So is a tested package that needs a module the cache doesn't have.
	missing := f.branch("missing-module", edits(map[string]string{
		"go.mod": nowhereMod, "go.sum": goSumNowhere, "calc/uses.go": uses("calc"),
	}))
	v, err := f.tryCheck(Input{Base: missing, Patch: fix})
	if !errors.Is(err, ErrEnvironment) || v != nil || !strings.HasSuffix(err.Error(), moduleMissing+": example.com/nowhere/x") {
		t.Fatalf("a missing module: %+v, %v", v, err)
	}

	// Or a test in one.
	testOnly := f.branch("missing-test-module", edits(map[string]string{
		"go.mod": nowhereMod, "go.sum": goSumNowhere, "calc/uses_test.go": uses("calc"),
	}))
	if _, err := f.tryCheck(Input{Base: testOnly, Patch: fix}); !errors.Is(err, ErrEnvironment) {
		t.Fatalf("a test that needs a missing module: %v", err)
	}

	// The hand-in's own go.mod is the hand-in's: the check runs, and the
	// test gates fail.
	task := fixtureTask()
	task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, "go.mod")
	spec := loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	v, err = f.tryCheck(Input{Spec: spec, Patch: f.patch(edits(map[string]string{
		"calc/calc.go": fixedCalc, "go.mod": "module example.com/fixture\n\ngo 1.99\n",
	}))})
	if err != nil || v.Passed || !gate(t, v, GateDependencies).Passed || gate(t, v, GateMustPass).Passed {
		t.Fatalf("a hand-in that needs a newer go: %+v, %v", v, err)
	}
}

// extraHoldout is a holdout whose hidden test is in ./extra, a package the
// spec doesn't test, and the spec that pins it, with the base's extra
// package needing a module the cache doesn't have.
func extraHoldout(t *testing.T, f *fixture) (Loaded, LoadedHoldout, string) {
	t.Helper()
	const hidden = "package extra\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) {}\n"
	h := validHoldout()
	h.Spec.Files = []LockedFile{{Path: "extra/hidden_test.go", Source: "hidden/extra_test.go", SHA256: sum(hidden)}}
	h.Spec.Tests = []PackageTests{{Package: "./extra", Tests: []string{"TestExtra"}}}
	lh := writeHoldoutFiles(t, h, map[string]string{"hidden/extra_test.go": hidden})
	task := fixtureTask()
	task.Spec.Tests.KeepPassing = []string{"./calc"}
	task.Spec.Tests.Holdout = lh.SHA256
	spec := loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	base := f.branch("extra", edits(map[string]string{
		"go.mod": nowhereMod, "go.sum": goSumNowhere, "extra/extra.go": uses("extra"),
	}))
	return spec, lh, base
}

func TestCheckNeedsTheHoldoutToLoad(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	spec, h, base := extraHoldout(t, f)
	in := Input{Spec: spec, Base: base, Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))}

	// Without the holdout, nothing the check runs needs the missing module.
	if v, err := f.tryCheck(in); err != nil || !v.Passed {
		t.Fatalf("without the holdout: %+v, %v", v, err)
	}
	// With it, the check finds out before any gate runs, even for a
	// hand-in that would fail them.
	in.Holdout = &h
	if _, err := f.tryCheck(in); !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "example.com/nowhere/x") {
		t.Fatalf("with the holdout: %v", err)
	}
	in.Patch = f.patch(edits(map[string]string{"calc/calc.go": brokenCalc + "\n// still wrong\n"}))
	if _, err := f.tryCheck(in); !errors.Is(err, ErrEnvironment) {
		t.Fatalf("a failing hand-in with the holdout: %v", err)
	}
	// Holdout on its own looks too.
	ctx, cancel := context.WithTimeout(context.Background(), MaxTimeout)
	defer cancel()
	in.Repo = f.repo
	if r, err := (Checker{TempDir: t.TempDir()}).Holdout(ctx, in); !errors.Is(err, ErrEnvironment) || r != nil {
		t.Fatalf("Holdout: %+v, %v", r, err)
	}
}

func TestBaseLoads(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	work := f.clone(func(string) {})
	ctx := context.Background()
	c := Checker{}
	tmp := t.TempDir()
	genv, err := c.goEnv(ctx, tmp)
	if err != nil {
		t.Fatal(err)
	}
	// A package the base doesn't have is the hand-in's to add. Of the others,
	// it lists those with test files, but none that they only import.
	writeFiles(t, work, map[string]string{"report/calc.go": "package report\n\nimport _ \"example.com/fixture/calc\"\n", "bare/bare.go": "package bare\n"})
	for _, c2 := range []struct{ pkgs, named, want []string }{
		{[]string{"./calc", "./fresh", "./..."}, []string{"./calc", "./fresh"}, []string{"example.com/fixture/calc"}},
		{[]string{"./calc", "./fresh", "./..."}, []string{"./..."}, []string{"example.com/fixture/calc", "example.com/fixture/report"}},
		{[]string{"./report"}, []string{"./report"}, []string{"example.com/fixture/report"}},
	} {
		tested, err := c.baseLoads(ctx, work, tmp, genv, c2.pkgs)
		if got := tested.named(c2.named); err != nil || !slices.Equal(got, c2.want) {
			t.Fatalf("%v of %v: %v, %v, want %v", c2.named, c2.pkgs, got, err, c2.want)
		}
	}
	// No go.mod at all is not the environment's fault.
	if _, err := c.baseLoads(ctx, filepath.Join(work, "calc"), tmp, genv, []string{"."}); err == nil ||
		errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "no go.mod") {
		t.Fatalf("no go.mod: %v", err)
	}
}

func TestReadPackages(t *testing.T) {
	out := `{"ImportPath": "example.com/b/x", "Error": {"Err": "` + moduleMissing + `"}}
{"ImportPath": "example.com/dep", "TestGoFiles": ["dep_test.go"]}
{"ImportPath": "example.com/fixture/report", "Match": ["./..."], "XTestGoFiles": ["report_test.go"]}
{"ImportPath": "example.com/fixture/calc", "Match": ["./calc", "./..."], "TestGoFiles": ["calc_test.go"], "DepsErrors": [{"Err": "` + moduleMissing + `"}]}
{"ImportPath": "example.com/fixture/calc [example.com/fixture/calc.test]", "Match": ["./calc"], "ForTest": "example.com/fixture/calc", "TestGoFiles": ["calc_test.go"]}
{"ImportPath": "example.com/fixture/calc.test", "Match": ["./calc"]}
{"ImportPath": "./fresh", "Error": {"Err": "stat /w/fresh: directory not found"}}
{"ImportPath": "example.com/a/y", "Error": {"Err": "` + moduleMissing + `"}}
{"ImportPath": "example.com/b/x", "Error": {"Err": "` + moduleMissing + `"}}
{"ImportPath": "example.com/fixture/bare", "Match": ["./..."]}
`
	missing, tested, err := readPackages([]byte(out))
	if err != nil || !slices.Equal(missing, []string{"example.com/a/y", "example.com/b/x"}) {
		t.Errorf("missing %q, %v", missing, err)
	}
	if want := (testedPackages{"example.com/fixture/calc": {"./calc", "./..."}, "example.com/fixture/report": {"./..."}}); !maps.EqualFunc(tested, want, slices.Equal) {
		t.Errorf("tested %v, want %v", tested, want)
	}
	if missing, tested, err := readPackages(nil); err != nil || missing != nil || len(tested) != 0 {
		t.Errorf("no output: %q, %v, %v", missing, tested, err)
	}
	if _, _, err := readPackages([]byte(`{"ImportPath": `)); err == nil {
		t.Error("cut-off output")
	}
}
