package problems

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// withLocked adds the fixture's locked tests to edit, as they were locked.
func (f *fixture) withLocked(edit func(dir string)) func(dir string) {
	f.t.Helper()
	bodies, _, err := f.spec.lockedFiles()
	if err != nil {
		f.t.Fatal(err)
	}
	return func(dir string) {
		if err := writeLocked(dir, f.spec, bodies); err != nil {
			f.t.Error(err)
		}
		edit(dir)
	}
}

// A pull request that finishes a task brings the task's locked tests along,
// byte for byte, so they stay in the repository with the fix. A diff, as of a
// fake, may leave them out, but may not have others.
func TestCheckLockedTestsComeAlong(t *testing.T) {
	t.Parallel()
	const (
		leftOut = "leaves out these locked tests, which have to be merged with the change: calc/add_test.go"
		altered = "changes these locked tests, which have to stay as they were locked: calc/add_test.go"
		how     = "; flyerbase problems add-tests puts the locked tests in their places"
		since   = "the repository has changed at calc/add_test.go since the task's locked tests were written, and they would undo that: " +
			"no change to the code can mend it, so give the task back with spec_seems_wrong, for tests that start from what is there now"
		remark = "a pull request also has to bring these locked tests along: calc/add_test.go"
		fresh  = ": a new test or testdata file can only come with the task's locked tests"
	)
	fix := edits(map[string]string{"calc/calc.go": fixedCalc})
	other := strings.Replace(lockedAdd, "{10, 5, 15}", "{10, 5, 16}", 1)
	in := func(dir string) string { return filepath.Join(dir, "calc", "add_test.go") }
	must := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	for name, c := range map[string]struct {
		base        string // what the base has at the locked test's path, if anything
		was         string // what the spec says that it takes the place of, if anything
		edit        func(f *fixture) func(dir string)
		pull, patch string // the scope gate's detail for a pull request and for a diff, "" if it passes without one
	}{
		"as it was locked": {edit: func(f *fixture) func(string) { return f.withLocked(fix) }},
		"left out":         {edit: func(*fixture) func(string) { return fix }, pull: leftOut + how, patch: remark},
		"another one": {edit: func(*fixture) func(string) {
			return edits(map[string]string{"calc/calc.go": fixedCalc, "calc/add_test.go": other})
		}, pull: altered + how, patch: altered + how},
		"a byte more": {edit: func(*fixture) func(string) {
			return edits(map[string]string{"calc/calc.go": fixedCalc, "calc/add_test.go": lockedAdd + "\n"})
		}, pull: altered + how, patch: altered + how},
		"one that can be run": {edit: func(f *fixture) func(string) {
			return f.withLocked(func(dir string) { fix(dir); must(os.Chmod(in(dir), 0o755)) })
		}},
		"a link to it": {edit: func(*fixture) func(string) {
			return func(dir string) { fix(dir); must(os.Symlink("elsewhere", in(dir))) }
		}, pull: "calc/add_test.go is a symlink, and hand-ins may not add one; " + altered + how,
			patch: "calc/add_test.go is a symlink, and hand-ins may not add one; " + altered + how},
		"another file of tests too": {edit: func(f *fixture) func(string) {
			return f.withLocked(edits(map[string]string{"calc/calc.go": fixedCalc, "calc/more_test.go": "package calc\n"}))
		}, pull: "calc/more_test.go is protected" + fresh, patch: "calc/more_test.go is protected" + fresh},

		"the base has it":                             {base: lockedAdd, edit: func(*fixture) func(string) { return fix }},
		"the base has another one":                    {base: other, was: other, edit: func(*fixture) func(string) { return fix }, pull: leftOut + how, patch: remark},
		"it replaces the base's":                      {base: other, was: other, edit: func(f *fixture) func(string) { return f.withLocked(fix) }},
		"the base has one that the spec doesn't know": {base: other, edit: func(f *fixture) func(string) { return f.withLocked(fix) }, pull: since, patch: since},
		"the base's has changed since":                {base: other + "\n", was: other, edit: func(f *fixture) func(string) { return f.withLocked(fix) }, pull: since, patch: since},
		"the base's has changed, and it leaves it":    {base: other + "\n", was: other, edit: func(*fixture) func(string) { return fix }, pull: leftOut + how + "; " + since, patch: since},
		"the base's has gone":                         {was: other, edit: func(f *fixture) func(string) { return f.withLocked(fix) }, pull: since, patch: since},
		"the base has it by now":                      {base: lockedAdd, was: other, edit: func(*fixture) func(string) { return fix }},
		"it takes the base's away":                    {base: lockedAdd, edit: func(*fixture) func(string) { return func(dir string) { fix(dir); must(os.Remove(in(dir))) } }, pull: altered + how, patch: altered + how},
		"it changes the base's one": {base: lockedAdd, edit: func(*fixture) func(string) {
			return edits(map[string]string{"calc/calc.go": fixedCalc, "calc/add_test.go": other})
		}, pull: altered + how, patch: altered + how},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := fixtureTask()
			if c.was != "" {
				task.Spec.Tests.Files[0].Replaces = sum(c.was)
			}
			f := newFixture(t, task, nil)
			if c.base != "" {
				writeFiles(t, f.repo, map[string]string{"calc/add_test.go": c.base})
				git(t, f.repo, "add", "-A")
				git(t, f.repo, "commit", "-q", "-m", "a test")
			}
			edit := c.edit(f)
			for _, in := range []struct {
				Input
				want string
			}{
				{Input{Head: f.branch("fix", edit), PullRequest: true}, c.pull},
				{Input{Patch: f.patch(edit), PullRequest: true}, c.pull},
				{Input{Patch: f.patch(edit)}, c.patch},
			} {
				v := f.check(in.Input)
				if sc := gate(t, v, GateScope); sc.Detail != in.want || sc.Passed != (in.want == "" || in.want == remark) || v.Passed != sc.Passed {
					t.Errorf("a pull request: %t; scope %+v, passed %t; want %q", in.PullRequest, sc, v.Passed, in.want)
				}
			}
		})
	}
}

// Only the locked tests that aren't as they should be are named, those that
// were changed apart from those that are missing.
func TestCheckNamesTheLockedTests(t *testing.T) {
	t.Parallel()
	const helper = "package calc\n\nfunc two() int { return 2 }\n"
	task := fixtureTask()
	locked := map[string]string{"tests/add_test.go": lockedAdd}
	for _, name := range []string{"a", "b", "c", "d"} {
		locked["tests/"+name+".go"] = strings.Replace(helper, "two", "two"+name, 1)
		task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/" + name + "_test.go", Source: "tests/" + name + ".go", SHA256: sum(locked["tests/"+name+".go"])})
	}
	f := newFixture(t, task, locked)
	ref := f.branch("fix", edits(map[string]string{"calc/calc.go": fixedCalc, "calc/a_test.go": locked["tests/a.go"], "calc/b_test.go": helper, "calc/d_test.go": helper}))
	v := f.check(Input{Head: ref, PullRequest: true})
	want := "changes these locked tests, which have to stay as they were locked: calc/b_test.go, calc/d_test.go; " +
		"leaves out these locked tests, which have to be merged with the change: calc/add_test.go, calc/c_test.go; " +
		"flyerbase problems add-tests puts the locked tests in their places"
	if sc := gate(t, v, GateScope); sc.Passed || sc.Detail != want || gateNames(v) != "apply,scope" {
		t.Fatalf("scope %+v, want %q", sc, want)
	}
}

// What a hand-in brings along was the task's, not its own: it counts for none
// of the gates, isn't what a reviewer reads first, and is no new code. The
// verdict still lists it with what the hand-in changes.
func TestCheckLeavesTheLockedTestsAside(t *testing.T) {
	t.Parallel()
	const (
		helper = "package calctest\n\nimport \"os\"\n\nfunc Skip(name string) bool { return name == \"boards\" || os.Getenv(\"SKIP\") != \"\" }\n"
		module = "module example.com/other\n\ngo 1.22\n\nrequire example.com/dep v1.2.3\n"
		inC    = "int two(void) { return 2; }\n"
	)
	task := fixtureTask()
	locked := map[string]string{"tests/add_test.go": lockedAdd, "tests/skip.go": helper, "tests/go.mod": module, "tests/two.c": inC}
	for p, source := range map[string]string{"calctest/skip.go": "tests/skip.go", "calc/testdata/other/go.mod": "tests/go.mod", "calc/testdata/two.c": "tests/two.c"} {
		task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: p, Source: source, SHA256: sum(locked[source])})
	}
	f := newFixture(t, task, locked)
	fix := edits(map[string]string{"calc/calc.go": fixedCalc})
	alone := f.check(Input{Patch: f.patch(fix), Coverage: true})
	v := f.check(Input{Patch: f.patch(f.withLocked(fix)), PullRequest: true, Coverage: true})
	if !alone.Passed || !v.Passed || len(v.ReadFirst) != 0 || v.Coverage == nil || alone.Coverage == nil || *v.Coverage != *alone.Coverage || v.Coverage.Statements != 1 {
		t.Fatalf("alone %+v, coverage %+v; with the locked tests %+v, coverage %+v", alone, alone.Coverage, v, v.Coverage)
	}
	if v.Patch.ChangeID != alone.Patch.ChangeID || v.Patch.SHA256 == alone.Patch.SHA256 {
		t.Errorf("the same change has the ids %s and %s", v.Patch.ChangeID, alone.Patch.ChangeID)
	}
	var changed []string
	for _, ch := range v.Patch.Changed {
		changed = append(changed, ch.Path+" "+ch.Status)
	}
	if want := []string{"calc/add_test.go A", "calc/calc.go M", "calc/testdata/other/go.mod A", "calc/testdata/two.c A", "calctest/skip.go A"}; !slices.Equal(changed, want) {
		t.Errorf("changed %q, want %q", changed, want)
	}
}

// Where someone has done the work already, the locked tests alone finish the
// task, and stay in the repository.
func TestCheckTestsAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	alone := f.withLocked(func(string) {})
	in := Input{Head: f.branch("early", alone), PullRequest: true, Coverage: true}
	if v := f.check(in); v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing" || gate(t, v, GateMustPass).Passed {
		t.Fatalf("before the work is done: %+v", v.Gates)
	}
	writeFiles(t, f.repo, map[string]string{"calc/calc.go": fixedCalc})
	git(t, f.repo, "commit", "-q", "-am", "Add adds")
	in.Head = f.branch("tests", alone)
	if v := f.check(in); !v.Passed || len(v.Patch.Changed) != 1 || v.Coverage == nil || *v.Coverage != (Coverage{}) || len(v.ReadFirst) != 0 {
		t.Fatalf("once it is: %+v, coverage %+v", v, v.Coverage)
	}
}

// A locked path is one file, whatever its name would mean to git.
func TestCheckTakesLockedPathsLiterally(t *testing.T) {
	t.Parallel()
	const golden = "3\n"
	task := fixtureTask()
	for _, p := range []string{"calc/testdata/[ab].golden", ":(icase)calc/odd.txt"} {
		task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: p, Source: "tests/golden", SHA256: sum(golden)})
	}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/golden": golden})
	v := f.check(Input{Patch: f.patch(f.withLocked(edits(map[string]string{"calc/calc.go": fixedCalc}))), PullRequest: true})
	if !v.Passed {
		t.Fatalf("the fix with its locked tests: %+v", v.Gates)
	}
	more := edits(map[string]string{"calc/calc.go": fixedCalc, "calc/testdata/a.golden": "4\n"})
	other := f.check(Input{Patch: f.patch(f.withLocked(more)), PullRequest: true})
	if sc := gate(t, other, GateScope); sc.Detail != "calc/testdata/a.golden is protected: a new test or testdata file can only come with the task's locked tests" {
		t.Errorf("with another file: scope %+v", sc)
	}
	if other.Patch.ChangeID == v.Patch.ChangeID {
		t.Error("with another file, it is still the same change")
	}
}

func TestAddTests(t *testing.T) {
	t.Parallel()
	const golden = "3\n"
	task := fixtureTask()
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/testdata/sums/1 2.golden", Source: "tests/1 2.golden", SHA256: sum(golden)})
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedAdd, "tests/1 2.golden": golden})
	dir := f.clone(edits(map[string]string{"calc/calc.go": fixedCalc, "calc/add_test.go": "package calc\n"}))
	ctx := t.Context()

	// From anywhere in the repository, over what is there.
	paths, changed, err := Checker{}.AddTests(ctx, filepath.Join(dir, "report"), f.spec)
	if err != nil || !slices.Equal(paths, []string{"calc/add_test.go", "calc/testdata/sums/1 2.golden"}) || changed != nil {
		t.Fatalf("AddTests = %q, %q, %v", paths, changed, err)
	}
	for p, want := range map[string]string{"calc/add_test.go": lockedAdd, "calc/testdata/sums/1 2.golden": golden, "calc/calc.go": fixedCalc} {
		if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p))); err != nil || string(b) != want {
			t.Errorf("%s holds %q, %v", p, b, err)
		}
	}
	// What a contributor commits then is what the check asks for.
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "fix")
	git(t, f.repo, "fetch", "-q", dir, "HEAD:fix")
	if v := f.check(Input{Head: "fix", PullRequest: true}); !v.Passed {
		t.Errorf("the fix with the tests: %+v", v.Gates)
	}

	// It says where the newest commit has something else than the tests were written to
	// take the place of. What nobody has committed doesn't count.
	writeFiles(t, dir, map[string]string{"calc/add_test.go": "package calc\n"})
	if _, changed, err := (Checker{}).AddTests(ctx, dir, f.spec); err != nil || changed != nil {
		t.Errorf("over an edit, changed %q, %v", changed, err)
	}
	writeFiles(t, dir, map[string]string{"calc/add_test.go": "package calc\n"})
	git(t, dir, "commit", "-q", "-a", "-m", "another")
	paths, changed, err = Checker{}.AddTests(ctx, dir, f.spec)
	if err != nil || len(paths) != 2 || !slices.Equal(changed, []string{"calc/add_test.go"}) {
		t.Errorf("over another file, AddTests = %q, %q, %v", paths, changed, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "calc", "add_test.go")); err != nil || string(b) != lockedAdd {
		t.Errorf("over another file, it wrote %q, %v", b, err)
	}

	if _, _, err := (Checker{}).AddTests(ctx, t.TempDir(), f.spec); err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("outside a repository: %v", err)
	}
	// Nothing is written through a link.
	away := t.TempDir()
	linked := f.clone(func(dir string) {
		if err := os.RemoveAll(filepath.Join(dir, "calc")); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(away, filepath.Join(dir, "calc")); err != nil {
			t.Error(err)
		}
	})
	if _, _, err := (Checker{}).AddTests(ctx, linked, f.spec); err == nil || !strings.Contains(err.Error(), "calc is not a plain directory") {
		t.Errorf("through a link: %v", err)
	}
	if left, _ := os.ReadDir(away); len(left) > 0 {
		t.Errorf("wrote %v through a link", left)
	}
	// Nor anything that isn't what was locked.
	writeFiles(t, f.spec.Dir, map[string]string{"tests/1 2.golden": "4\n"})
	if _, _, err := (Checker{}).AddTests(ctx, dir, f.spec); !errors.Is(err, ErrSpec) {
		t.Errorf("a source that isn't as it was locked: %v", err)
	}
	none := fixtureTask()
	none.Spec.Tests.Files = nil
	if paths, changed, err := (Checker{}).AddTests(ctx, dir, loadTask(t, none, nil)); err != nil || len(paths) != 0 || changed != nil {
		t.Errorf("a task that locks no files: %q, %q, %v", paths, changed, err)
	}
}
