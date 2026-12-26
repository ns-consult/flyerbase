package problems

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// A version that is only to add to an earlier one keeps all that the earlier one
// asks for, and brings at least one more test file.
func TestAddsTo(t *testing.T) {
	t.Parallel()
	read := func(edit func(*Task)) Loaded {
		t.Helper()
		task := validTask()
		task.Spec.Title, task.Spec.Says = "Add adds", "Sums come out right."
		task.Spec.Demo = &Demo{Watch: "The sum.", Package: "./calc", Test: "TestAdd"}
		task.Spec.Brief.DoneWhen[0].Tests = []string{"TestAdd"}
		task.Spec.Tests.Holdout = sum("hidden")
		if edit != nil {
			edit(&task)
		}
		b, err := yaml.Marshal(task)
		if err != nil {
			t.Fatal(err)
		}
		l, err := Parse(SpecFile, b)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	more := LockedFile{Path: "calc/more_test.go", Source: "more_test.go", SHA256: sum("more")}
	add := func(task *Task) { task.Spec.Tests.Files = append(task.Spec.Tests.Files, more) }
	was := read(nil)
	for name, edit := range map[string]func(*Task){
		"a file": add,
		"a file before the others, with tests, a clause and a package": func(task *Task) {
			s := &task.Spec
			s.Tests.Files = slices.Insert(s.Tests.Files, 0, more)
			s.Tests.MustPass = []PackageTests{{Package: "./report", Tests: []string{"TestMore"}}, {Package: "./calc", Tests: []string{"TestZero", "TestAdd"}}}
			s.Tests.KeepPassing = []string{"./report", "./..."}
			s.Brief.DoneWhen[0].Tests = []string{"TestZero", "TestAdd"}
			s.Brief.DoneWhen = append(s.Brief.DoneWhen, Clause{ID: "more", Text: "Lines add up too.", Tests: []string{"TestMore"}})
		},
	} {
		l := read(edit)
		if err := l.AddsTo(was); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := l.Added(was); !slices.Equal(got, []LockedFile{more}) {
			t.Errorf("%s: added %+v", name, got)
		}
	}
	for name, c := range map[string]struct {
		edit func(*Task)
		want string
	}{
		"the very same":        {func(*Task) {}, "it brings no test file that the version it adds to doesn't have"},
		"only a must-pass one": {func(task *Task) { task.Spec.Tests.MustPass[0].Tests = []string{"TestAdd", "TestZero"} }, "it brings no test file that the version it adds to doesn't have"},
		"another task":         {func(task *Task) { task.Metadata.Name = "other" }, "metadata has to stay as it is in the version that it adds to"},
		"another title":        {func(task *Task) { task.Spec.Title = "Sums" }, "spec.title has to stay as it is in the version that it adds to"},
		"another objective":    {func(task *Task) { task.Spec.Brief.Objective = "Sub subtracts." }, "spec.brief.objective has to stay as it is in the version that it adds to"},
		"no demo":              {func(task *Task) { task.Spec.Demo = nil }, "spec.demo has to stay as it is in the version that it adds to"},
		"more paths and time": {func(task *Task) { task.Spec.AllowedPaths, task.Spec.Timeout = []string{"**"}, "1h" },
			"spec.allowedPaths, spec.timeout has to stay as it is in the version that it adds to"},
		"no holdout": {func(task *Task) { task.Spec.Tests.Holdout = "" }, "spec.tests.holdout has to stay as it is in the version that it adds to"},
		"no clause":  {func(task *Task) { task.Spec.Brief.DoneWhen = nil }, "clause sum has to stay in spec.brief.doneWhen, with the tests that it names"},
		"a clause that says something else": {func(task *Task) { task.Spec.Brief.DoneWhen[0].Text = "It adds." },
			"clause sum has to stay in spec.brief.doneWhen, with the tests that it names"},
		"a clause without its test": {func(task *Task) { task.Spec.Brief.DoneWhen[0].Tests = []string{"TestZero"} },
			"clause sum has to stay in spec.brief.doneWhen, with the tests that it names"},
		"a file with other tests": {func(task *Task) { task.Spec.Tests.Files[0].SHA256 = sum("other") },
			"calc/add_test.go has to stay in spec.tests.files as it is; put more tests in a file of their own"},
		"a file less": {func(task *Task) { task.Spec.Tests.Files = task.Spec.Tests.Files[1:] },
			"calc/add_test.go has to stay in spec.tests.files as it is; put more tests in a file of their own"},
		"a must-pass test less": {func(task *Task) {
			task.Spec.Demo.Test, task.Spec.Tests.MustPass[0].Tests = "TestZero", []string{"TestZero"}
		}, "spec.demo has to stay as it is in the version that it adds to"},
		"a must-pass test in another package": {func(task *Task) {
			task.Spec.Tests.MustPass = []PackageTests{{Package: "./report", Tests: []string{"TestAdd"}}}
			task.Spec.Demo = nil
		}, "spec.demo has to stay as it is in the version that it adds to"},
		"a file in another's place": {func(task *Task) { task.Spec.Tests.Files[0].Replaces = sum("other") },
			"calc/add_test.go has to stay in spec.tests.files as it is; put more tests in a file of their own"},
		"a file in the place of the repository's": {func(task *Task) { task.Spec.Tests.Files[len(task.Spec.Tests.Files)-1].Replaces = sum("theirs") },
			"calc/more_test.go takes the place of a file that the repository has; put more tests in a file of their own"},
		"nothing keeps passing": {func(task *Task) { task.Spec.Tests.KeepPassing = []string{"./calc"} }, "./... has to stay in spec.tests.keepPassing"},
	} {
		l := read(func(task *Task) {
			if !strings.HasPrefix(name, "the very") && !strings.HasPrefix(name, "only a") {
				add(task)
			}
			c.edit(task)
		})
		if err := l.AddsTo(was); !errors.Is(err, ErrNotAdded) || err.Error() != "it changes more than it adds: "+c.want {
			t.Errorf("%s: %v\nwant %s", name, err, c.want)
		}
	}
	// What the version before said of a file whose place it takes stays as well.
	takes := func(why string, edit func(*Task)) Loaded {
		return read(func(task *Task) {
			f := &task.Spec.Tests.Files[0]
			f.Replaces, f.Drops = sum("theirs"), &Dropped{Tests: []string{"TestSub"}, Why: why}
			if edit != nil {
				edit(task)
			}
		})
	}
	if err := takes("Nobody subtracts.", add).AddsTo(takes("Nobody subtracts.", nil)); err != nil {
		t.Errorf("a file in the place of the repository's, as before: %v", err)
	}
	if err := takes("It is wrong.", add).AddsTo(takes("Nobody subtracts.", nil)); err == nil ||
		err.Error() != "it changes more than it adds: calc/add_test.go has to stay in spec.tests.files as it is; put more tests in a file of their own" {
		t.Errorf("another reason why a test goes: %v", err)
	}
	// A must-pass test that goes, where there is no demo to go with it.
	plain := func(edit func(*Task)) Loaded {
		return read(func(task *Task) {
			task.Spec.Demo = nil
			if edit != nil {
				add(task)
				edit(task)
			}
		})
	}
	for name, edit := range map[string]func(*Task){
		"less":            func(task *Task) { task.Spec.Tests.MustPass[0].Tests = []string{"TestZero"} },
		"another package": func(task *Task) { task.Spec.Tests.MustPass[0].Package = "./report" },
	} {
		if err := plain(edit).AddsTo(plain(nil)); err == nil || err.Error() != "it changes more than it adds: TestAdd in ./calc has to stay in spec.tests.mustPass" {
			t.Errorf("a must-pass test, %s: %v", name, err)
		}
	}
}
