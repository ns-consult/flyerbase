package problems

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// pinTests pins a spec none of whose tests takes the place of a file. That needs no
// repository.
func pinTests(spec string) ([]string, error) {
	return Checker{Git: "none"}.Pin(context.Background(), "nowhere", "", spec)
}

// Pinning a spec changes the hashes of its tests in the file, wherever they are
// and whatever stood there, and nothing else.
func TestPin(t *testing.T) {
	const one, two = "package shop\n", "package shop // Gäste\n"
	hash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])
	}
	for name, c := range map[string]struct {
		files string // %1 and %2 are the first and the second test's hash
		was   []string
		want  []string
	}{
		"to fill in":            {files: "    - source: one_test.go\n      sha256: %1\n      path: a_test.go\n    - {path: Gäste/b_test.go, source: d/two_test.go, sha256: %2} # both\n", was: []string{"SHA256", "SHA256"}, want: []string{"one_test.go", "d/two_test.go"}},
		"left empty":            {files: "    - source: one_test.go\n      sha256:%1\n    - sha256:%2 # its hash\n      source: d/two_test.go\n", was: []string{"", ""}, want: []string{"one_test.go", "d/two_test.go"}},
		"in quotes":             {files: "    - source: \"one_test.go\"\n      sha256: \"%1\"\n    - source: 'd/two_test.go'\n      sha256: '%2'\n", was: []string{"", "x"}, want: []string{"one_test.go", "d/two_test.go"}},
		"one changed":           {files: "    - source: one_test.go\n      sha256: %1\n    - source: d/two_test.go\n      sha256: %2\n", was: []string{hash(one), hash("before")}, want: []string{"d/two_test.go"}},
		"none changed":          {files: "    - source: one_test.go\n      sha256: %1\n    - source: d/two_test.go\n      sha256: %2\n", was: []string{hash(one), hash(two)}},
		"null":                  {files: "    - source: one_test.go\n      sha256: %1\n    - source: d/two_test.go\n      sha256: %2\n", was: []string{"~", "null"}, want: []string{"one_test.go", "d/two_test.go"}},
		"with Windows' endings": {files: "    - source: one_test.go\r\n      sha256: %1\r\n    - source: d/two_test.go\r\n      sha256: %2\r\n", was: []string{"SHA256", "SHA256"}, want: []string{"one_test.go", "d/two_test.go"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, body := range map[string]string{"one_test.go": one, "d/two_test.go": two} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			spec := filepath.Join(dir, SpecFile)
			// The sha256 in the text is none to pin, and the rest isn't a spec yet.
			with := func(first, second string) string {
				return "# sha256: of each test\nspec:\n  title: \"sha256: SHA256\"\n  tests:\n    files:\n" +
					strings.NewReplacer("%1", first, "%2", second).Replace(c.files) + "    mustPass: []\n"
			}
			if err := os.WriteFile(spec, []byte(with(c.was[0], c.was[1])), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := pinTests(spec)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("pinned %q, %v; want %q", got, err, c.want)
			}
			want := with(hash(one), hash(two))
			if name == "left empty" {
				want = with(" "+hash(one), " "+hash(two))
			}
			if b, err := os.ReadFile(spec); err != nil || string(b) != want {
				t.Errorf("%v, the file is now\n%s\nwant\n%s", err, b, want)
			}
			if got, err := pinTests(spec); err != nil || got != nil {
				t.Errorf("once more, pinned %q, %v", got, err)
			}
		})
	}
}

// What can't be pinned stays as it is, and the error says what to do.
func TestPinRefuses(t *testing.T) {
	entry := func(s string) string { return "spec:\n  tests:\n    files:\n    - " + s + "\n" }
	for name, c := range map[string]struct{ body, want string }{
		"no YAML":                  {"spec: [", "task.yaml: yaml:"},
		"nothing":                  {"", "names no test files to pin"},
		"no tests":                 {"spec:\n  title: x\n", "names no test files to pin"},
		"no list":                  {"spec:\n  tests:\n    files: one_test.go\n", "names no test files to pin"},
		"one that isn't in a list": {"spec:\n  tests:\n    files:\n      source: one_test.go\n      sha256: x\n", "names no test files to pin"},
		"an empty list":            {"spec:\n  tests:\n    files: []\n", "names no test files to pin"},
		"no source":                {entry("sha256: x"), "spec.tests.files[0]: it has no source: say where the test file is"},
		"no entry":                 {entry("one_test.go"), "spec.tests.files[0]: it has no source: say where the test file is"},
		"no sha256":                {entry("source: one_test.go"), "spec.tests.files[0]: it has no sha256: add one"},
		"outside":                  {entry("{source: ../one_test.go, sha256: x}"), `spec.tests.files[0]: source: "../one_test.go" must be a clean relative path`},
		"no such file":             {entry("{source: two_test.go, sha256: x}"), "two_test.go: no such file"},
		"one over several lines":   {entry("source: one_test.go\n      sha256: >-\n        x"), "can't put its sha256 in line 5: write "},
		"one named elsewhere":      {"name: &x y\n" + entry("{source: one_test.go, sha256: *x}"), "can't put its sha256 in line 5: write "},
		"a list":                   {entry("{source: one_test.go, sha256: []}"), "can't put its sha256 in line 4: write "},
		// The first can be, and still isn't changed when the second can't.
		"the second": {entry("{source: one_test.go, sha256: x}\n    - {source: one_test.go}"), "spec.tests.files[1]: it has no sha256"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			spec := filepath.Join(dir, SpecFile)
			for file, body := range map[string]string{SpecFile: c.body, "one_test.go": "package shop\n"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := pinTests(spec); !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("pinned %q, %v; want an error with %q", got, err, c.want)
			}
			if b, err := os.ReadFile(spec); err != nil || string(b) != c.body {
				t.Errorf("%v, the file is now\n%s", err, b)
			}
		})
	}
	if _, err := pinTests(filepath.Join(t.TempDir(), SpecFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a file: %v", err)
	}
}

// Where a test file takes the place of one that the repository has, pinning puts that
// one's hash into the spec too, as it is at the commit that the spec was written against.
func TestPinWhatIsReplaced(t *testing.T) {
	const first, second, mine = "package calc // first\n", "package calc // second\n", "package calc // mine\n"
	f := newFixture(t, fixtureTask(), nil)
	commit := func(content string) string {
		writeFiles(t, f.repo, map[string]string{"calc/über_test.go": content})
		git(t, f.repo, "add", "-A")
		git(t, f.repo, "commit", "-q", "-m", "a test")
		return git(t, f.repo, "rev-parse", "HEAD")
	}
	before, after := commit(first), commit(second)
	const has = "calc/über_test.go as the repository has it"
	for name, c := range map[string]struct {
		rev, base string // what the caller names, and the spec
		file      string // in the list; REPLACES and SHA256 are to be put in
		was       string // what stands for REPLACES
		want      string // the content of the file whose hash goes there
		pinned    []string
		err       string
	}{
		"at the spec's base": {base: before, file: "{path: calc/über_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", want: first, pinned: []string{"mine_test.go", has}},
		"before its own":     {base: before, file: "{path: calc/über_test.go, replaces: REPLACES, source: mine_test.go, sha256: SHA256}", was: "x", want: first, pinned: []string{"mine_test.go", has}},
		"left empty":         {base: before, file: "path: calc/über_test.go\n      source: mine_test.go\n      replaces:REPLACES\n      sha256: SHA256", want: first, pinned: []string{"mine_test.go", has}},
		"at the newest":      {file: "{path: calc/über_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", want: second, pinned: []string{"mine_test.go", has}},
		"at another commit":  {rev: "HEAD", base: before, file: "{path: calc/über_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", want: second, pinned: []string{"mine_test.go", has}},
		"as it is":           {base: after, file: "{path: calc/über_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: sum(second), want: second, pinned: []string{"mine_test.go"}},

		"no such file":   {file: "{path: calc/other_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", err: "replaces: the repository has no file at calc/other_test.go at commit " + after[:12]},
		"a directory":    {file: "{path: calc, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", err: "replaces: the repository has no file at calc at commit " + after[:12]},
		"no such commit": {base: "COMMIT", file: "{path: calc/über_test.go, source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", err: "replaces: COMMIT is not a commit in " + f.repo},
		"no path":        {file: "{source: mine_test.go, sha256: SHA256, replaces: REPLACES}", was: "x", err: `replaces: path: "" must be a clean relative path inside the repository`},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), SpecFile)
			with := func(hash, replaces string) string {
				base := ""
				if c.base != "" {
					base = "  base: " + c.base + "\n"
				}
				return "spec:\n" + base + "  tests:\n    files:\n    - " + strings.NewReplacer("SHA256", hash, "REPLACES", replaces).Replace(c.file) + "\n    mustPass: []\n"
			}
			writeFiles(t, filepath.Dir(file), map[string]string{SpecFile: with("y", c.was), "mine_test.go": mine})
			got, err := Checker{}.Pin(t.Context(), f.repo, c.rev, file)
			want := with(sum(mine), sum(c.want))
			switch {
			case c.err != "":
				want = with("y", c.was)
				if !errors.Is(err, ErrSpec) || !strings.HasSuffix(err.Error(), "spec.tests.files[0]: "+c.err) {
					t.Errorf("pinned %q, %v; want an error that ends in %q", got, err, c.err)
				}
			case err != nil || !slices.Equal(got, c.pinned):
				t.Errorf("pinned %q, %v; want %q", got, err, c.pinned)
			}
			if name == "left empty" {
				want = with(sum(mine), " "+sum(c.want))
			}
			if b, err := os.ReadFile(file); err != nil || string(b) != want {
				t.Errorf("%v, the file is now\n%s\nwant\n%s", err, b, want)
			}
		})
	}
}
