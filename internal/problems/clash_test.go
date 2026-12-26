package problems

import (
	"reflect"
	"slices"
	"testing"

	"sigs.k8s.io/yaml"
)

// Tests of two tasks can both be in the repository only if no file of theirs is in the other's
// place, and nothing that they declare has a name twice in one package.
func TestTestsBesideOthers(t *testing.T) {
	t.Parallel()
	// tests are a task's locked tests, by where they go in the repository.
	tests := func(files map[string]string) TestFiles {
		t.Helper()
		task, out := validTask(), TestFiles{Files: map[string]string{}}
		task.Spec.Tests.Files = nil
		for path, body := range files {
			source := "tests/" + sum(path)
			task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: path, Source: source, SHA256: sum(body)})
			out.Files[source] = body
		}
		b, err := yaml.Marshal(task)
		if err != nil {
			t.Fatal(err)
		}
		if out.Loaded, err = Parse(SpecFile, b); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const mine = `package calc

import "testing"

func init() {}

func init() {}

var _, limit = 1, 2

const small, big = 1, 2

type box struct{ size int }

func (box) helper() {}

func newBox[T any]() box { return box{} }

func TestAdd(t *testing.T) { var inside int; _ = inside }
`
	type names = map[string][]string
	for name, c := range map[string]struct {
		mine, theirs map[string]string
		files        []string
		names        names
	}{
		"the same file": {mine: map[string]string{"calc/add_test.go": mine}, theirs: map[string]string{"calc/add_test.go": mine}},
		"another file in its place": {mine: map[string]string{"calc/add_test.go": mine, "calc/testdata/a.json": "1", "calc/testdata/b.json": "1"},
			theirs: map[string]string{"calc/add_test.go": mine + "\n", "calc/testdata/a.json": "2", "calc/testdata/b.json": "1"},
			files:  []string{"calc/add_test.go", "calc/testdata/a.json"}},
		"names": {mine: map[string]string{"calc/add_test.go": mine},
			theirs: map[string]string{"calc/sum_test.go": "package calc\n\ntype newBox int\n\nfunc big() {}\n\nfunc TestAdd() {}\n",
				"calc/more_test.go": "package calc\n\nvar limit, box int\n"},
			names: names{"calc": {"TestAdd", "big", "box", "limit", "newBox"}}},
		"names that a package can have twice": {mine: map[string]string{"calc/add_test.go": mine},
			theirs: map[string]string{"calc/sum_test.go": "package calc\n\nimport testing \"fmt\"\n\nvar _ = testing.Sprint()\n\n" +
				"type other struct{ limit int }\n\nfunc (other) TestAdd() {}\n\nfunc init() {}\n\nfunc helper(size int) { inside := size; _ = inside }\n"}},
		"names in another directory": {mine: map[string]string{"calc/add_test.go": mine}, theirs: map[string]string{"report/add_test.go": mine}},
		"names in the package beside it": {mine: map[string]string{"calc/add_test.go": mine},
			theirs: map[string]string{"calc/sum_test.go": "package calc_test\n\nfunc TestAdd() {}\n"}},
		"a name in both packages of a directory": {mine: map[string]string{"calc/add_test.go": mine, "calc/of_test.go": "package calc_test\n\nfunc TestAdd() {}\n"},
			theirs: map[string]string{"calc/sum_test.go": "package calc_test\n\nfunc TestAdd() {}\n", "calc/in_test.go": "package calc\n\nfunc TestAdd() {}\n"},
			names:  names{"calc": {"TestAdd"}}},
		"names in no package": {mine: map[string]string{"calc/add_test.go": mine, "calc/testdata/x/x.go": "package x\n\nfunc X() {}\n"},
			theirs: map[string]string{"calc/testdata/x/y.go": "package x\n\nfunc X() {}\n", "calc/notes.txt": mine}},
		"a file that is broken": {mine: map[string]string{"calc/add_test.go": mine}, theirs: map[string]string{"calc/sum_test.go": "package calc\n\nfunc TestAdd() {\n"}},
		// The file that both bring is there once.
		"names in the same file": {mine: map[string]string{"calc/add_test.go": mine, "calc/help_test.go": "package calc\n\nfunc help() {}\n"},
			theirs: map[string]string{"calc/sum_test.go": "package calc\n\nfunc help() {}\n", "calc/add_test.go": mine},
			names:  names{"calc": {"help"}}},
		"names in two directories": {mine: map[string]string{"a/a_test.go": mine, "b/b_test.go": mine},
			theirs: map[string]string{"a/x_test.go": "package calc\n\nvar big int\n", "b/x_test.go": "package calc\n\nvar small int\n"},
			names:  names{"a": {"big"}, "b": {"small"}}},
	} {
		x, y := tests(c.mine), tests(c.theirs)
		for _, way := range [][2]TestFiles{{x, y}, {y, x}} {
			files := way[0].SameFiles(way[1])
			if slices.Sort(files); !slices.Equal(files, c.files) {
				t.Errorf("%s: the files are %v, want %v", name, files, c.files)
			}
			if got := way[0].SameNames(way[1]); len(got)+len(c.names) > 0 && !reflect.DeepEqual(got, c.names) {
				t.Errorf("%s: the names are %v, want %v", name, got, c.names)
			}
		}
	}
}
