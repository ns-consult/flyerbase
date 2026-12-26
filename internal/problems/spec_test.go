package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

const lockedAdd = `package calc

import "testing"

func TestAdd(t *testing.T) {
	for _, c := range []struct{ a, b, want int }{{1, 2, 3}, {-4, 4, 0}, {10, 5, 15}} {
		if got := Add(c.a, c.b); got != c.want {
			t.Errorf("Add(%d, %d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
`

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// validTask is a spec for the fixture repository in check_test.go.
func validTask() Task {
	return Task{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: APIVersion, Kind: Kind},
		Metadata: v1alpha1.ObjectMeta{Name: "fix-add"},
		Spec: TaskSpec{
			Problem: "calc",
			Area:    "math",
			Brief: Brief{
				Objective: "Add returns the sum of its arguments.",
				DoneWhen:  []Clause{{ID: "sum", Text: "Add(a, b) returns a + b."}},
			},
			AllowedPaths: []string{"calc/**"},
			Tests: Tests{
				Files:       []LockedFile{{Path: "calc/add_test.go", Source: "tests/add_test.go", SHA256: sum(lockedAdd)}},
				MustPass:    []PackageTests{{Package: "./calc", Tests: []string{"TestAdd"}}},
				KeepPassing: []string{"./..."},
			},
			Timeout: "2m",
		},
	}
}

// writeSpec writes a task spec and the locked test it names into a new
// directory and returns the spec's path.
func writeSpec(t *testing.T, task Task, locked map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	b, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "task.yaml")
	if err := os.WriteFile(file, b, 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, body := range locked {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return file
}

func TestLoadValid(t *testing.T) {
	file := writeSpec(t, validTask(), map[string]string{"tests/add_test.go": lockedAdd})
	l, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if l.Timeout != 2*time.Minute || l.Dir != filepath.Dir(file) || len(l.SHA256) != 64 {
		t.Fatalf("loaded %+v", l)
	}
	raw, _ := os.ReadFile(file)
	if l.SHA256 != sum(string(raw)) {
		t.Fatal("SHA256 is not the spec file's hash")
	}
	bodies, digests, err := l.lockedFiles()
	if err != nil || len(bodies) != 1 || string(bodies[0]) != lockedAdd || digests[0].Path != "calc/add_test.go" {
		t.Fatalf("lockedFiles = %d bodies, %+v, %v", len(bodies), digests, err)
	}

	task := validTask()
	task.Spec.Timeout = ""
	task.Spec.Title, task.Spec.Says = strings.Repeat("é", MaxTitle), strings.Repeat("é", MaxSays)
	task.Spec.Demo = &Demo{Watch: strings.Repeat("é", MaxSays), Package: "./calc", Test: "TestAdd"}
	task.Spec.Tests.Files[0].Replaces = sum("package calc\n")
	task.Spec.Tests.Files[0].Drops = &Dropped{Tests: []string{"TestSub", "FuzzSub", "ExampleSub", "BenchmarkSub", "TestMain"}, Why: strings.Repeat("é", MaxSays)}
	l, err = Load(writeSpec(t, task, nil))
	if err != nil || l.Timeout != DefaultTimeout || *l.Spec.Demo != *task.Spec.Demo || !reflect.DeepEqual(l.Spec.Tests.Files, task.Spec.Tests.Files) {
		t.Fatalf("default timeout and the longest texts: %v, %+v, %v", l.Timeout, l.Spec.Tests.Files, err)
	}
}

func TestLoadRefuses(t *testing.T) {
	cases := map[string]func(*Task){
		"wrong kind":                 func(x *Task) { x.Kind = "Task" },
		"bad name":                   func(x *Task) { x.Metadata.Name = "Fix_Add" },
		"title too long":             func(x *Task) { x.Spec.Title = strings.Repeat("é", MaxTitle+1) },
		"title of two lines":         func(x *Task) { x.Spec.Title = "Add\ntwo numbers" },
		"title with a space last":    func(x *Task) { x.Spec.Title = "Add two numbers " },
		"bad area":                   func(x *Task) { x.Spec.Area = "Math Things" },
		"says too much":              func(x *Task) { x.Spec.Says = strings.Repeat("é", MaxSays+1) },
		"says two lines":             func(x *Task) { x.Spec.Says = "Numbers add up.\nAll of them." },
		"demo with nothing to watch": func(x *Task) { x.Spec.Demo = &Demo{Package: "./calc", Test: "TestAdd"} },
		"demo that says too much": func(x *Task) {
			x.Spec.Demo = &Demo{Watch: strings.Repeat("é", MaxSays+1), Package: "./calc", Test: "TestAdd"}
		},
		"demo of another test":    func(x *Task) { x.Spec.Demo = &Demo{Watch: "The sum.", Package: "./calc", Test: "TestSub"} },
		"demo of another package": func(x *Task) { x.Spec.Demo = &Demo{Watch: "The sum.", Package: "./report", Test: "TestAdd"} },
		"no allowed paths":        func(x *Task) { x.Spec.AllowedPaths = nil },
		"absolute allowed path":   func(x *Task) { x.Spec.AllowedPaths = []string{"/etc/**"} },
		"dotdot allowed path":     func(x *Task) { x.Spec.AllowedPaths = []string{"calc/../**"} },
		"partial double star":     func(x *Task) { x.Spec.AllowedPaths = []string{"calc/a**"} },
		"bad glob":                func(x *Task) { x.Spec.ProtectedPaths = []string{"calc/[x"} },
		"other runner":            func(x *Task) { x.Spec.Tests.Runner = "pytest" },
		"locked path escapes":     func(x *Task) { x.Spec.Tests.Files[0].Path = "../add_test.go" },
		"locked path in .git":     func(x *Task) { x.Spec.Tests.Files[0].Path = ".git/hooks/pre-commit" },
		"locked source escapes":   func(x *Task) { x.Spec.Tests.Files[0].Source = "../../etc/passwd" },
		"locked path twice":       func(x *Task) { x.Spec.Tests.Files = append(x.Spec.Tests.Files, x.Spec.Tests.Files[0]) },
		"short sha":               func(x *Task) { x.Spec.Tests.Files[0].SHA256 = "abc" },
		"upper-case sha":          func(x *Task) { x.Spec.Tests.Files[0].SHA256 = strings.ToUpper(sum(lockedAdd)) },
		"nothing must pass":       func(x *Task) { x.Spec.Tests.MustPass = nil },
		"no tests named":          func(x *Task) { x.Spec.Tests.MustPass[0].Tests = nil },
		"not a test name":         func(x *Task) { x.Spec.Tests.MustPass[0].Tests = []string{"Add"} },
		"test name with space":    func(x *Task) { x.Spec.Tests.MustPass[0].Tests = []string{"TestAdd TestSub"} },
		"must-pass wildcard":      func(x *Task) { x.Spec.Tests.MustPass[0].Package = "./calc/..." },
		"package without ./":      func(x *Task) { x.Spec.Tests.MustPass[0].Package = "calc" },
		"keep-passing mid ...":    func(x *Task) { x.Spec.Tests.KeepPassing = []string{"./a/.../b"} },
		"keep-passing escapes":    func(x *Task) { x.Spec.Tests.KeepPassing = []string{"./../x/..."} },
		"timeout too long":        func(x *Task) { x.Spec.Timeout = "2h" },
		"timeout not a duration":  func(x *Task) { x.Spec.Timeout = "soon" },
		"bad clause id":           func(x *Task) { x.Spec.Brief.DoneWhen[0].ID = "Sum It" },
		"clause id twice":         func(x *Task) { x.Spec.Brief.DoneWhen = append(x.Spec.Brief.DoneWhen, x.Spec.Brief.DoneWhen[0]) },
		"clause names a non-test": func(x *Task) { x.Spec.Brief.DoneWhen[0].Tests = []string{"Add"} },
		"bad dependency":          func(x *Task) { x.Spec.AllowDependencies = []string{"golang.org/x/... and more"} },
		"short holdout pin":       func(x *Task) { x.Spec.Tests.Holdout = "abc" },
	}
	takes := sum("package calc\n")
	drops := func(why string, tests ...string) *Dropped { return &Dropped{Tests: tests, Why: why} }
	for name, c := range map[string]struct {
		replaces string
		drops    *Dropped
	}{
		"replaces a short sha":  {replaces: "abc"},
		"replaces itself":       {replaces: sum(lockedAdd)},
		"drops from no file":    {drops: drops("It is wrong.", "TestSub")},
		"drops no test":         {replaces: takes, drops: drops("It is wrong.")},
		"drops without a word":  {replaces: takes, drops: drops("", "TestSub")},
		"drops two lines":       {replaces: takes, drops: drops("It is\nwrong.", "TestSub")},
		"drops a long story":    {replaces: takes, drops: drops(strings.Repeat("é", MaxSays+1), "TestSub")},
		"drops a subtest":       {replaces: takes, drops: drops("It is wrong.", "TestSub/zero")},
		"drops what is no test": {replaces: takes, drops: drops("It is wrong.", "TestSub", "sub")},
		"drops a test twice":    {replaces: takes, drops: drops("It is wrong.", "TestSub", "TestSub")},
	} {
		cases[name] = func(x *Task) { x.Spec.Tests.Files[0].Replaces, x.Spec.Tests.Files[0].Drops = c.replaces, c.drops }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			task := validTask()
			mutate(&task)
			if _, err := Load(writeSpec(t, task, nil)); !errors.Is(err, ErrSpec) {
				t.Fatalf("Load = %v, want ErrSpec", err)
			}
		})
	}
	t.Run("unknown field", func(t *testing.T) {
		file := writeSpec(t, validTask(), nil)
		b, _ := os.ReadFile(file)
		b = append(b, []byte("extra: true\n")...)
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(file); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "extra") {
			t.Fatalf("Load = %v, want ErrSpec naming the field", err)
		}
	})
}

func TestLockedFileMismatch(t *testing.T) {
	file := writeSpec(t, validTask(), map[string]string{"tests/add_test.go": lockedAdd + "// edited\n"})
	l, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.lockedFiles(); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "pins") {
		t.Fatalf("lockedFiles = %v, want a pinned-hash ErrSpec", err)
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"**", "a/b/c.go", true},
		{"calc/**", "calc/calc.go", true},
		{"calc/**", "calc/x/y.go", true},
		{"calc/**", "calcx/y.go", false},
		{"calc/*.go", "calc/calc.go", true},
		{"calc/*.go", "calc/x/y.go", false},
		{"*.go", "calc/calc.go", false},
		{"**/*_test.go", "calc_test.go", true},
		{"**/*_test.go", "a/b/calc_test.go", true},
		{"**/*_test.go", "a/b/calc.go", false},
		{"**/testdata/**", "a/testdata/x.json", true},
		{"**/testdata/**", "testdata/x.json", true},
		{"**/testdata/**", "a/testdatum/x.json", false},
		{"a/**/b/*.go", "a/b/x.go", true},
		{"a/**/b/*.go", "a/x/y/b/x.go", true},
		{"a/**/b/*.go", "a/x/y/c/x.go", false},
		{".github/**", ".github/workflows/ci.yml", true},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

// Every locked file gets into the repository with the change that passes. The
// ones that aren't tests, or what those read, could be its programs or its CI.
func TestNotTests(t *testing.T) {
	var l Loaded
	if got := l.NotTests(); got != nil {
		t.Errorf("of no files: %q", got)
	}
	tests := []string{"calc_test.go", "calc/x/double_test.go", "testdata/in.json", "calc/testdata/x/run.sh", "calc/testdata/cmd/main.go"}
	others := []string{"calc/double.go", "calc/helper_test.go.txt", "calc/test_double.py", "calc/testdata.go", "hack/run.sh", ".github/workflows/ci.yml", "go.mod"}
	for _, p := range append(slices.Clone(tests), others...) {
		l.Spec.Tests.Files = append(l.Spec.Tests.Files, LockedFile{Path: p})
	}
	if got := l.NotTests(); !slices.Equal(got, others) {
		t.Errorf("not tests: %q, want %q", got, others)
	}
}

func TestAllowedAndProtected(t *testing.T) {
	task := validTask()
	task.Spec.ProtectedPaths = []string{"calc/generated.go"}
	task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/cases.json", Source: "tests/cases.json", SHA256: sum("[]")})
	l := Loaded{Task: task}
	for p, want := range map[string]bool{"calc/calc.go": true, "calc/x/y.go": true, "README.md": false, "go.mod": false} {
		if got := l.Allowed(p); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", p, got, want)
		}
	}
	for p, want := range map[string]bool{
		"calc/calc.go":             false,
		"calc/calc_test.go":        true, // every test file
		"calc/testdata/in.txt":     true, // fixtures
		".github/workflows/ci.yml": true, // CI
		"calc/generated.go":        true, // the task's own
		"calc/cases.json":          true, // a locked file outside the defaults
	} {
		if got := l.Protected(p); got != want {
			t.Errorf("Protected(%q) = %v, want %v", p, got, want)
		}
	}
}
