package problems

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// version is task's spec file, padded with a comment to size bytes when it
// is shorter, for tests under these sources.
func version(t *testing.T, task Task, size int, files map[string]string) string {
	t.Helper()
	task.Spec.Tests.Files = nil
	for source, content := range files {
		task.Spec.Tests.Files = append(task.Spec.Tests.Files, LockedFile{Path: "calc/" + filepath.Base(source), Source: source, SHA256: sum(content)})
	}
	b, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	if n := size - len(b); n > 0 {
		b = append(b, []byte("#"+strings.Repeat("x", n-2)+"\n")...)
	}
	return string(b)
}

func TestCheckVersion(t *testing.T) {
	const kib = 1 << 10
	of := func(n int) string { return strings.Repeat("x", n) }
	two := map[string]string{"tests/add_test.go": lockedAdd, "tests/cases.json": "[]"}
	for _, c := range []struct {
		name  string
		size  int
		files map[string]string
	}{
		{"one test", 0, map[string]string{"tests/add_test.go": lockedAdd}},
		{"a test and its cases", 0, two},
		{"no locked test", 0, nil},
		{"the largest spec file", 64 * kib, two},
		{"the largest test", 0, map[string]string{"tests/a_test.go": of(256 * kib)}},
		{"the most in all", 64 * kib, map[string]string{"tests/a_test.go": of(256 * kib), "tests/b_test.go": of(200 * kib), "tests/c_test.go": of(56 * kib)}},
	} {
		body := version(t, validTask(), c.size, c.files)
		if c.size > 0 && len(body) != c.size {
			t.Fatalf("%s: the spec file is %d bytes, want %d", c.name, len(body), c.size)
		}
		l, err := CheckVersion(body, c.files)
		if err != nil || l.SHA256 != sum(body) || l.Metadata.Name != "fix-add" {
			t.Errorf("%s: %+v, %v", c.name, l, err)
		}
	}

	good := version(t, validTask(), 0, two)
	blank := validTask()
	blank.Spec.Brief.Objective = " \n"
	with := func(source, content string) map[string]string {
		out := map[string]string{}
		for s, b := range two {
			out[s] = b
		}
		out[source] = content
		return out
	}
	for _, c := range []struct {
		name, body, want string
		files            map[string]string
	}{
		{"a spec file too large", version(t, validTask(), 64*kib+1, two), "task spec task.yaml: it is 65537 bytes, and the desk keeps at most 65536", two},
		{"a spec file that isn't text", good + "# \xff\n", "task spec task.yaml: it isn't UTF-8 text", two},
		{"a spec file with a NUL", good + "# \x00\n", "task spec task.yaml: it has a NUL character", two},
		{"a spec that doesn't load", good + "extra: true\n", `unknown field "extra"`, two},
		{"no objective", version(t, blank, 0, two), "spec.brief.objective is empty: say what the task is for", two},
		{"a test missing", good, "locked test tests/cases.json is missing", map[string]string{"tests/add_test.go": lockedAdd}},
		{"a test changed", good, "locked test tests/cases.json has sha256 " + sum("[1]") + ", but the spec pins " + sum("[]"), with("tests/cases.json", "[1]")},
		{"a file the spec doesn't name", good, "it names no locked test tests/notes.md", with("tests/notes.md", "Read me.")},
		{"a test too large", version(t, validTask(), 0, with("tests/a_test.go", of(256*kib+1))), "locked test tests/a_test.go: it is 262145 bytes, and the desk keeps at most 262144", with("tests/a_test.go", of(256*kib+1))},
		{"a test that isn't text", version(t, validTask(), 0, with("tests/a_test.go", "\xfe")), "locked test tests/a_test.go: it isn't UTF-8 text", with("tests/a_test.go", "\xfe")},
		{"a test with a NUL", version(t, validTask(), 0, with("tests/a_test.go", "a\x00b")), "locked test tests/a_test.go: it has a NUL character", with("tests/a_test.go", "a\x00b")},
	} {
		if _, err := CheckVersion(c.body, c.files); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want ErrSpec saying %q", c.name, err, c.want)
		}
	}
	files := map[string]string{"tests/a_test.go": of(256 * kib), "tests/b_test.go": of(256 * kib), "tests/c_test.go": "x"}
	if _, err := CheckVersion(version(t, validTask(), 0, files), files); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "its locked tests are 524289 bytes in all, and the desk keeps at most 524288") {
		t.Errorf("too much in all: %v", err)
	}
}

func TestVersion(t *testing.T) {
	repo := taskRepo(t, validTask())
	load := func() Loaded {
		t.Helper()
		l, err := LoadTaskDir(repo, "problems/calc/fix-add")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := load()
	body, files, err := l.Version()
	if err != nil || sum(body) != l.SHA256 || !reflect.DeepEqual(files, map[string]string{"tests/add_test.go": lockedAdd}) {
		t.Fatalf("read %q, %v, %v", body, files, err)
	}

	test := filepath.Join(l.Dir, "tests", "add_test.go")
	if err := os.WriteFile(test, []byte(lockedAdd+"// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Version(); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "locked test tests/add_test.go has sha256") {
		t.Errorf("an edited test: %v", err)
	}
	if err := os.Remove(test); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Version(); !errors.Is(err, ErrSpec) || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing test: %v", err)
	}

	// What the desk would refuse is refused here, naming the task.
	task := validTask()
	task.Spec.Brief.Objective = ""
	repo = taskRepo(t, task)
	if _, _, err := load().Version(); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "problems/calc/fix-add: ") {
		t.Errorf("no objective: %v", err)
	}
	l = load()
	if err := os.Remove(l.File); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Version(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing spec file: %v", err)
	}
}

func TestTaskDirs(t *testing.T) {
	repo := t.TempDir()
	write := func(name string) {
		t.Helper()
		p := filepath.Join(repo, "problems", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"calc/problem.yaml", "calc/sub/task.yaml", "calc/add/task.yaml", "calc/add/tests/add_test.go", "other/mul/task.yaml"} {
		write(name)
	}
	if dirs, err := TaskDirs(repo, "calc"); err != nil || !reflect.DeepEqual(dirs, []string{"problems/calc/add", "problems/calc/sub"}) {
		t.Errorf("the tasks of calc: %v, %v", dirs, err)
	}
	if dirs, err := TaskDirs(repo, "none"); !errors.Is(err, fs.ErrNotExist) || dirs != nil {
		t.Errorf("a problem that isn't there: %v, %v", dirs, err)
	}
	write("calc/mul/task.yml")
	if dirs, err := TaskDirs(repo, "calc"); !errors.Is(err, fs.ErrNotExist) || dirs != nil || !strings.Contains(err.Error(), "problems/calc/mul has no task.yaml") {
		t.Errorf("a directory with no spec: %v, %v", dirs, err)
	}
}

func TestTaskTitle(t *testing.T) {
	words := strings.Repeat("nine char ", 11) // 110 characters
	for _, c := range []struct{ title, objective, want string }{
		{"Add two numbers", "Add returns the sum of its arguments.", "Add two numbers"},
		{"", "Add returns the sum of its arguments.", "Add returns the sum of its arguments"},
		{"", "  Two\n  lines,\tone title ", "Two lines, one title"},
		{"", "Ends with dots.. and more.", "Ends with dots.. and more"},
		{"", strings.Repeat("é", 120), strings.Repeat("é", 120)},
		{"", strings.Repeat("é", 121), strings.Repeat("é", 119) + "…"},
		{"", words + "to the end", words + "to the end"},         // 120 characters
		{"", words + "to the ends", words + "to the…"},           // 121: cut in a word
		{"", words + "to theend and more", words + "to theend…"}, // cut at a space
		{"", words + "to theendand more", words + "to…"},
	} {
		var l Loaded
		l.Spec.Title, l.Spec.Brief.Objective = c.title, c.objective
		if got := l.TaskTitle(); got != c.want {
			t.Errorf("title %q, objective %q:\n got %q\nwant %q", c.title, c.objective, got, c.want)
		}
	}
}
