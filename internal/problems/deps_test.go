package problems

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDependencyAllowed(t *testing.T) {
	l := Loaded{Task: Task{Spec: TaskSpec{AllowDependencies: []string{"golang.org/x/...", "example.com/one", "@types/..."}}}}
	for name, want := range map[string]bool{
		"golang.org/x/mod":   true,
		"golang.org/x":       true,
		"golang.org/xx/mod":  false,
		"example.com/one":    true,
		"example.com/one/v2": false,
		"example.com/two":    false,
		"@types/node":        true,
		"@typesx/node":       false,
	} {
		if got := l.DependencyAllowed(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if (Loaded{}).DependencyAllowed("example.com/one") {
		t.Error("a spec that allows nothing allowed a dependency")
	}
	for _, d := range []string{"", "/...", "a b", "x/.../y", "tab\there", "..."} {
		if checkDependency(d) == nil {
			t.Errorf("%q passed", d)
		}
	}
	for _, d := range []string{"golang.org/x/...", "left-pad", "@scope/pkg"} {
		if err := checkDependency(d); err != nil {
			t.Errorf("%q: %v", d, err)
		}
	}
}

const baseMod = `module example.com/fixture

go 1.22

require (
	example.com/a v1.0.0
	example.com/b v1.1.0 // indirect
)

replace example.com/b => example.com/b v1.1.1

exclude example.com/c v0.1.0
`

func TestGoModChanges(t *testing.T) {
	for _, c := range []struct {
		name, after string
		want        []string
		notes       []string
	}{
		{"nothing new", baseMod + "\n// a comment\n", nil, nil},
		{"a new requirement", strings.Replace(baseMod, "example.com/a v1.0.0", "example.com/a v1.0.0\n\texample.com/new v0.2.0", 1),
			[]string{"example.com/new: adds example.com/new v0.2.0"}, nil},
		{"a new version", strings.Replace(baseMod, "example.com/a v1.0.0", "example.com/a v1.2.0", 1),
			[]string{"example.com/a: changes example.com/a from v1.0.0 to v1.2.0"}, nil},
		{"only the indirect mark", strings.Replace(baseMod, "v1.1.0 // indirect", "v1.1.0", 1), nil, nil},
		{"a new replacement", baseMod + "replace example.com/a => ../a\n",
			[]string{"example.com/a: replaces example.com/a with ../a"}, nil},
		{"a changed replacement", strings.Replace(baseMod, "example.com/b v1.1.1", "example.com/fork v1.1.1", 1),
			[]string{"example.com/b: replaces example.com/b with example.com/fork@v1.1.1"}, nil},
		{"a new exclusion", baseMod + "exclude example.com/a v1.0.0\n",
			[]string{"example.com/a: excludes example.com/a@v1.0.0"}, nil},
		{"an ignored directory", baseMod + "ignore ./report\n", nil,
			[]string{"go.mod ignores ./report, so package patterns such as ./... would skip its tests"}},
		{"a go.mod that doesn't parse", baseMod + "require (\n", nil, []string{"go.mod doesn't parse: "}},
	} {
		found, notes := goModChanges("go.mod", []byte(baseMod), []byte(c.after))
		if got := depStrings(found); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if len(notes) != len(c.notes) || (len(notes) > 0 && !strings.HasPrefix(notes[0], c.notes[0])) {
			t.Errorf("%s: notes %q, want %q", c.name, notes, c.notes)
		}
	}
	if found, notes := goModChanges("go.mod", []byte(baseMod), nil); found != nil || notes != nil {
		t.Errorf("a deleted go.mod: %v %v", found, notes)
	}
	// A new go.mod, or one replacing a base that doesn't parse, adds all
	// it names.
	for _, before := range []string{"", "not a go.mod"} {
		var b []byte
		if before != "" {
			b = []byte(before)
		}
		found, _ := goModChanges("sub/go.mod", b, []byte(baseMod))
		if got := depStrings(found); len(got) != 4 || got[0] != "example.com/a: adds example.com/a v1.0.0" {
			t.Errorf("before %q: %q", before, got)
		}
	}
}

func TestPackageJSONChanges(t *testing.T) {
	base := `{"name": "web", "dependencies": {"react": "^19.0.0"}, "devDependencies": {"vitest": "3.1.0"}}`
	for _, c := range []struct {
		name, after string
		want        []string
	}{
		{"nothing new", `{"name": "web2", "dependencies": {"react": "^19.0.0"}, "devDependencies": {"vitest": "3.1.0"}, "scripts": {"x": "y"}}`, nil},
		{"a new dependency", `{"dependencies": {"react": "^19.0.0", "left-pad": "1.3.0"}, "devDependencies": {"vitest": "3.1.0"}}`,
			[]string{"left-pad: adds left-pad 1.3.0 to dependencies"}},
		{"a new version", `{"dependencies": {"react": "^19.1.0"}, "devDependencies": {"vitest": "3.1.0"}}`,
			[]string{"react: changes react in dependencies from ^19.0.0 to ^19.1.0"}},
		{"moved to another list", `{"dependencies": {"react": "^19.0.0", "vitest": "3.1.0"}}`,
			[]string{"vitest: adds vitest 3.1.0 to dependencies"}},
		{"an override", `{"dependencies": {"react": "^19.0.0"}, "devDependencies": {"vitest": "3.1.0"}, "overrides": {"foo": {"bar": "2.0.0"}}}`,
			[]string{`foo: adds foo {"bar":"2.0.0"} to overrides`}},
	} {
		found, notes := packageJSONChanges("web/package.json", []byte(base), []byte(c.after))
		if got := depStrings(found); strings.Join(got, "\n") != strings.Join(c.want, "\n") || notes != nil {
			t.Errorf("%s: %q %q, want %q", c.name, got, notes, c.want)
		}
	}
	if _, notes := packageJSONChanges("web/package.json", []byte(base), []byte(`{"dependencies": [1]}`)); len(notes) != 1 ||
		!strings.HasPrefix(notes[0], "web/package.json doesn't parse: dependencies: ") {
		t.Errorf("a list that isn't an object: %q", notes)
	}
	if _, notes := packageJSONChanges("web/package.json", []byte(base), []byte(`{`)); len(notes) != 1 {
		t.Errorf("a file that isn't JSON: %q", notes)
	}
	if found, _ := packageJSONChanges("web/package.json", []byte(`{`), []byte(base)); len(found) != 2 {
		t.Errorf("a base that doesn't parse: %q", depStrings(found))
	}
}

func depStrings(ds []dependency) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.name+": "+d.what)
	}
	return out
}

func TestCheckDependencies(t *testing.T) {
	t.Parallel()
	task := fixtureTask()
	task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, "go.mod", "web/**")
	f := newFixture(t, task, nil)
	withDep := map[string]string{
		"calc/calc.go": fixedCalc,
		"go.mod":       "module example.com/fixture\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n",
	}
	v := f.check(Input{Patch: f.patch(edits(withDep))})
	g := gate(t, v, GateDependencies)
	if v.Passed || g.Passed || gateNames(v) != "apply,scope,dependencies" ||
		g.Detail != "go.mod adds example.com/dep v1.0.0, which the task doesn't allow" {
		t.Fatalf("a new requirement: %s %+v", gateNames(v), g)
	}

	web := map[string]string{"calc/calc.go": fixedCalc, "web/package.json": `{"dependencies": {"left-pad": "1.3.0"}}`}
	v = f.check(Input{Patch: f.patch(edits(web))})
	if g := gate(t, v, GateDependencies); g.Passed || g.Detail != "web/package.json adds left-pad 1.3.0 to dependencies, which the task doesn't allow" {
		t.Fatalf("a new package: %+v", g)
	}

	// Allowed, the requirement passes. Nothing imports it, so go test
	// needs nothing from the module.
	task.Spec.AllowDependencies = []string{"example.com/..."}
	f.spec = loadTask(t, task, map[string]string{"tests/add_test.go": lockedAdd})
	v = f.check(Input{Patch: f.patch(edits(withDep))})
	if g := gate(t, v, GateDependencies); g != (Gate{Name: GateDependencies, Passed: true, Detail: "go.mod adds example.com/dep v1.0.0"}) || !v.Passed {
		t.Fatalf("an allowed requirement: %+v", v.Gates)
	}
	if got := v.Touches(); len(got) != 1 || got[0].Area != "dependencies" || got[0].Where() != "go.mod" || got[0].What != "go.mod adds example.com/dep v1.0.0" {
		t.Fatalf("an allowed requirement touches %+v", got)
	}

	// A change that adds nothing passes.
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc, "go.mod": "module example.com/fixture\n\ngo 1.22\n\n// tidy\n"}))})
	if !v.Passed || gateNames(v) != "apply,scope,dependencies,must-pass,keep-passing,rerun" || gate(t, v, GateDependencies).Detail != "" {
		t.Fatalf("a go.mod comment: %s %+v", gateNames(v), v.Gates)
	}

	// Deleting a nested module's go.mod adds nothing. The base gets one
	// first.
	writeFiles(t, f.repo, map[string]string{"web/go.mod": "module example.com/fixture/web\n\ngo 1.22\n\nrequire example.com/dep v1.0.0\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a nested module")
	v = f.check(Input{Patch: f.patch(func(dir string) {
		edits(map[string]string{"calc/calc.go": fixedCalc})(dir)
		if err := os.Remove(filepath.Join(dir, "web", "go.mod")); err != nil {
			panic(err)
		}
	})})
	if !v.Passed || len(v.Patch.Changed) != 2 {
		t.Fatalf("a deleted go.mod: %+v %+v", v.Gates, v.Patch.Changed)
	}

	many := "module example.com/fixture\n\ngo 1.22\n\nrequire (\n"
	for _, c := range "abcdefghijkl" {
		many += "\texample.org/" + string(c) + " v1.0.0\n"
	}
	v = f.check(Input{Patch: f.patch(edits(map[string]string{"go.mod": many + ")\n"}))})
	if d := gate(t, v, GateDependencies).Detail; strings.Count(d, "example.org/") != maxDependencyNotes || !strings.HasSuffix(d, "; and 2 more") {
		t.Fatalf("twelve new requirements: %s", d)
	}
}
