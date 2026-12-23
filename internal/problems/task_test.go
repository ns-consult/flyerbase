package problems

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestTaskFromBody(t *testing.T) {
	for _, c := range []struct {
		name, body, want string
	}{
		{"no body", "", ""},
		{"no task line", "Fixes the lease timer.\n\nPart of #337.", ""},
		{"task in prose is not a task line", "This task: fixes the lease timer.", ""},
		{"a task line", "Fixes it.\n\nTask: problems/flyerbase/lease-expiry\n", "problems/flyerbase/lease-expiry"},
		{"any case, indented, CRLF", "Fixes it.\r\n  TASK:\tproblems/flyerbase/lease-expiry \r\n", "problems/flyerbase/lease-expiry"},
		{"the same task twice", "Task: problems/calc/fix-add\nTask: problems/calc/fix-add", "problems/calc/fix-add"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := TaskFromBody(c.body)
			if err != nil || got != c.want {
				t.Fatalf("TaskFromBody = %q, %v; want %q", got, err, c.want)
			}
		})
	}
	for _, c := range []struct {
		name, body, want string
	}{
		{"empty", "Task:", "doesn't name a task"},
		{"not under problems", "Task: internal/calc", "doesn't name a task"},
		{"the spec file", "Task: problems/calc/fix-add/task.yaml", "doesn't name a task"},
		{"a trailing slash", "Task: problems/calc/fix-add/", "doesn't name a task"},
		{"upper case name", "Task: problems/Calc/fix-add", "doesn't name a task"},
		{"climbs out", "Task: problems/../etc", "doesn't name a task"},
		{"words after it", "Task: problems/calc/fix-add, see #12", "doesn't name a task"},
		{"two tasks", "Task: problems/calc/fix-add\ntask: problems/calc/fix-sub", "two tasks"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := TaskFromBody(c.body)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("TaskFromBody = %q, %v; want an error with %q", got, err, c.want)
			}
		})
	}
}

// taskRepo writes task under repo/problems/<problem>/<name>/ with its
// locked test, as a repository holds it.
func taskRepo(t *testing.T, task Task) string {
	t.Helper()
	repo := t.TempDir()
	dir := filepath.Join(repo, "problems", task.Spec.Problem, task.Metadata.Name)
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SpecFile), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tests", "add_test.go"), []byte(lockedAdd), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestLoadTaskDir(t *testing.T) {
	repo := taskRepo(t, validTask())
	l, err := LoadTaskDir(repo, "problems/calc/fix-add")
	if err != nil {
		t.Fatal(err)
	}
	if l.Metadata.Name != "fix-add" || l.Dir != filepath.Join(repo, "problems", "calc", "fix-add") {
		t.Fatalf("loaded %s from %s", l.Metadata.Name, l.Dir)
	}
	if _, _, err := l.lockedFiles(); err != nil {
		t.Fatalf("the locked test isn't found beside the spec: %v", err)
	}

	for _, c := range []struct {
		name, dir, want string
		edit            func(*Task)
	}{
		{name: "not a task directory", dir: "problems/calc", want: "not a task directory"},
		{name: "no spec there", dir: "problems/calc/fix-sub", want: "no such file"},
		{name: "spec names another task", dir: "problems/calc/fix-add", want: `task "fix-sub"`,
			edit: func(t *Task) { t.Metadata.Name = "fix-sub" }},
		{name: "spec names another problem", dir: "problems/calc/fix-add", want: `problem "maths"`,
			edit: func(t *Task) { t.Spec.Problem = "maths" }},
		{name: "spec names no problem", dir: "problems/calc/fix-add", want: `problem ""`,
			edit: func(t *Task) { t.Spec.Problem = "" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := repo
			if c.edit != nil {
				task := validTask()
				c.edit(&task)
				repo = t.TempDir()
				dir := filepath.Join(repo, "problems", "calc", "fix-add")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				b, _ := yaml.Marshal(task)
				if err := os.WriteFile(filepath.Join(dir, SpecFile), b, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err := LoadTaskDir(repo, c.dir)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("LoadTaskDir = %v; want an error with %q", err, c.want)
			}
			if c.want != "no such file" && !errors.Is(err, ErrSpec) {
				t.Fatalf("%v is not an ErrSpec", err)
			}
		})
	}
}
