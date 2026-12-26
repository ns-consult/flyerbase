package problems

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

	// A tested package that needs a module the cache doesn't have is the
	// check's problem: an error that says what to do, and no verdict.
	const want = "the check's Go and modules can't load the base: module lookup disabled by GOPROXY=off: example.com/nowhere/a, example.com/nowhere/b, " +
		"example.com/nowhere/c, example.com/nowhere/d, example.com/nowhere/e, example.com/nowhere/f, example.com/nowhere/g, example.com/nowhere/h, " +
		"example.com/nowhere/i, example.com/nowhere/j and 2 more. A check downloads no modules, so run go mod download first"
	files := map[string]string{"go.mod": nowhereMod, "go.sum": goSumNowhere}
	for _, r := range "lkjihgfedcba" {
		files["calc/"+string(r)+".go"] = strings.Replace(uses("calc"), "nowhere/x", "nowhere/"+string(r), 1)
	}
	missing := f.branch("missing-module", edits(files))
	v, err := f.tryCheck(Input{Base: missing, Patch: fix})
	if !errors.Is(err, ErrEnvironment) || v != nil || err.Error() != want {
		t.Fatalf("a missing module: %+v, %v", v, err)
	}
	// So it is for a spec, whose tests would all look broken.
	if card, err := f.trySpecCheck(SpecInput{Base: missing}); !errors.Is(err, ErrEnvironment) || card != nil || err.Error() != want {
		t.Fatalf("a spec check with a missing module: %+v, %v", card, err)
	}

	// Or a test in one.
	testOnly := f.branch("missing-test-module", edits(map[string]string{
		"go.mod": nowhereMod, "go.sum": goSumNowhere, "calc/uses_test.go": uses("calc"),
	}))
	if _, err := f.tryCheck(Input{Base: testOnly, Patch: fix}); !errors.Is(err, ErrEnvironment) {
		t.Fatalf("a test that needs a missing module: %v", err)
	}

	// No go.mod at all is no matter of this machine.
	none := f.branch("no-module", func(dir string) { git(t, dir, "rm", "-q", "go.mod") })
	if v, err := f.tryCheck(Input{Base: none, Patch: fix}); v != nil || err == nil || errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "the base has no go.mod at its root") {
		t.Fatalf("no go.mod: %+v, %v", v, err)
	}

	// The hand-in's own go.mod is the hand-in's: the check runs, and the
	// test gates fail.
	task := fixtureTask()
	task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, "go.mod")
	spec := loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	v, err = f.tryCheck(Input{Spec: spec, Patch: f.patch(edits(map[string]string{
		"calc/calc.go": fixedCalc, "go.mod": "module example.com/fixture\n\ngo 1.99\n",
	}))})
	if err != nil || v.Passed || !gate(t, v, GateDependencies).Passed || gate(t, v, GateMustPass).Passed ||
		!strings.Contains(gate(t, v, GateKeepPassing).Detail, "GOTOOLCHAIN=local") {
		t.Fatalf("a hand-in that needs a newer go: %+v, %v", v, err)
	}
}

// A package that has to keep passing counts as well as one with locked tests.
func TestSpecCheckNeedsTheBaseToLoad(t *testing.T) {
	t.Parallel()
	task := fixtureTask()
	task.Spec.Tests.KeepPassing = []string{"./calc", "./extra"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	base := f.branch("extra", edits(map[string]string{"go.mod": nowhereMod, "go.sum": goSumNowhere, "extra/extra.go": uses("extra")}))
	if card, err := f.trySpecCheck(SpecInput{Base: base}); !errors.Is(err, ErrEnvironment) || card != nil {
		t.Fatalf("%+v, %v", card, err)
	}
	// What only a locked test needs is the spec's fault. Its card says so.
	locked := strings.Replace(lockedAdd, `import "testing"`, "import (\n\t\"testing\"\n\n\t_ \"example.com/nowhere/x\"\n)", 1)
	task = fixtureTask()
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	spec := loadTask(t, task, map[string]string{"tests/add_test.go": locked})
	card, err := f.trySpecCheck(SpecInput{Spec: spec, Base: f.branch("nowhere", edits(map[string]string{"go.mod": nowhereMod, "go.sum": goSumNowhere}))})
	if err != nil || !slices.ContainsFunc(card.Findings, func(f Finding) bool { return f.Kind == FindNoBuildOnBase && strings.Contains(f.Detail, moduleMissing) }) {
		t.Fatalf("%+v, %v", card, err)
	}
}

// oldGo writes a go to dir that is too old to load any module, but finds a
// newer one, the real one, as every go since 1.21 does.
func oldGo(t *testing.T, dir string) string {
	t.Helper()
	newer, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "go")
	script := `#!/bin/sh
case "$1 $GOTOOLCHAIN" in
"env local") "` + newer + `" "$@" | sed 's/"GOVERSION": ".*"/"GOVERSION": "go1.21.0"/' ;;
"env "*) exec "` + newer + `" "$@" ;;
*) echo "go: go.mod requires go >= 1.22 (running go 1.21.0; GOTOOLCHAIN=$GOTOOLCHAIN)" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(old, []byte(script), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	return old
}

// A machine whose Go is too old for the repository runs a newer one there,
// whichever go command it is. A check does too.
func TestCheckPicksItsGo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for an older go is a shell script")
	}
	// A test that starts go itself has to get the same one.
	task := fixtureTask()
	const which = `package calc

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestWhich(t *testing.T) {
	out, err := exec.Command("go", "version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), runtime.Version()) {
		t.Errorf("%s %v", out, err)
	}
	if Add(2, 2) != 4 {
		t.Error("2 + 2 isn't 4")
	}
}
`
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/which_test.go", Source: "tests/which_test.go", SHA256: sum(which)})
	task.Spec.Tests.MustPass[0].Tests = append(task.Spec.Tests.MustPass[0].Tests, "TestWhich")
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/which_test.go": which})
	in := Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc})), Coverage: true}
	dir := t.TempDir()
	old := oldGo(t, dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	t.Setenv("GOTOOLCHAIN", "auto")
	v, err := f.tryCheck(in)
	if err != nil || !v.Passed || v.Runner.Go != runtime.Version() || v.Coverage == nil {
		t.Fatalf("%+v, %v", v, err)
	}
	in.Spec, in.Repo = f.spec, f.repo
	if r, err := (Checker{TempDir: t.TempDir()}).Rerun(t.Context(), in, v.Skipped); err != nil || !r.Passed {
		t.Errorf("a second run apart: %+v, %v", r, err)
	}
	if r, err := (Checker{TempDir: t.TempDir()}).Coverage(t.Context(), in); err != nil || r.Run == 0 {
		t.Errorf("coverage apart: %+v, %v", r, err)
	}
	card, err := f.trySpecCheck(SpecInput{Runs: 1})
	if err != nil || !card.Lockable || card.Runner.Go != runtime.Version() {
		t.Errorf("a spec check: %+v, %v", card, err)
	}
	if got, err := (Checker{}).GoOf(t.Context(), f.repo, "HEAD"); err != nil || got == old || filepath.Base(got) != "go" || !filepath.IsAbs(got) {
		t.Errorf("GoOf: %s, %v", got, err)
	}
	if got, err := (Checker{Go: "go"}).GoOf(t.Context(), f.repo, "HEAD"); err != nil || got == "go" {
		t.Errorf("GoOf from another: %s, %v", got, err)
	}

	// Whoever wants no other go gets none, and is told what is wrong. A spec
	// check says it as well, and not that the tests are broken.
	t.Setenv("GOTOOLCHAIN", "local")
	const want = "the check's Go and modules can't load the base: go list: go: go.mod requires go >= 1.22 (running go 1.21.0; GOTOOLCHAIN=local)"
	if v, err := f.tryCheck(in); !errors.Is(err, ErrEnvironment) || v != nil || err.Error() != want {
		t.Errorf("no other go: %+v, %v", v, err)
	}
	if card, err := f.trySpecCheck(SpecInput{Runs: 1}); !errors.Is(err, ErrEnvironment) || card != nil || err.Error() != want {
		t.Errorf("a spec check with no other go: %+v, %v", card, err)
	}
}

// Where the go that go.mod asks for can't be had, the installed one does if it
// is new enough. Else the error says why.
func TestCheckGoCannotBeHad(t *testing.T) {
	f := newFixture(t, fixtureTask(), nil)
	in := Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))}
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOTOOLCHAIN", "auto")
	mod := func(name, lines string) string {
		return f.branch(name, edits(map[string]string{"go.mod": "module example.com/fixture\n\n" + lines + "\n"}))
	}
	in.Base = mod("prefers", "go 1.22\n\ntoolchain go1.99.0")
	if v, err := f.tryCheck(in); err != nil || !v.Passed || v.Runner.Go != runtime.Version() {
		t.Errorf("one that would be better: %+v, %v", v, err)
	}
	in.Base = mod("needs", "go 1.99")
	want := "the check's Go and modules can't load the base: go list: go: go.mod requires go >= 1.99 (running " + strings.Replace(runtime.Version(), "go", "go ", 1) +
		"; GOTOOLCHAIN=local). The go that go.mod asks for can't be had: go: download go1.99.0 for " + runtime.GOOS + "/" + runtime.GOARCH + ": toolchain not available"
	if v, err := f.tryCheck(in); !errors.Is(err, ErrEnvironment) || v != nil || err.Error() != want {
		t.Errorf("one that it needs: %+v, %v\nwant %s", v, err, want)
	}
	if card, err := f.trySpecCheck(SpecInput{Base: in.Base}); !errors.Is(err, ErrEnvironment) || card != nil || err.Error() != want {
		t.Errorf("a spec check: %+v, %v", card, err)
	}
	if got, err := (Checker{}).GoOf(t.Context(), f.repo, "HEAD"); err != nil || got != "go" {
		t.Errorf("GoOf where the installed one will do: %s, %v", got, err)
	}
	// A go that can't even say where its caches are is an error of its own.
	if _, err := (Checker{TempDir: t.TempDir(), Go: "no-such-go"}).GoOf(t.Context(), f.repo, "HEAD"); err == nil || errors.Is(err, ErrEnvironment) {
		t.Errorf("no go: %v", err)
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
