package problems

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// placed is what placesIn finds in a Go file whose new lines end in //+.
func placed(t *testing.T, src string, inTests ...string) []string {
	t.Helper()
	numbers, known := map[int]int{}, map[string]bool{}
	for i, l := range strings.Split(src, "\n") {
		if strings.HasSuffix(l, "//+") {
			numbers[i+1] = i + 1
		}
	}
	for _, s := range inTests {
		known[s] = true
	}
	var out []string
	for _, p := range placesIn("x.go", []byte(src), numbers, known) {
		out = append(out, strings.TrimPrefix(p.Where(), "x.go:")+" "+p.Kind+" "+p.Why)
	}
	return out
}

func TestPlacesFixedValue(t *testing.T) {
	const imports = `import ("bytes"; "regexp"; "slices"; str "strings"; "time"; own "example.com/strings")
`
	for _, c := range []struct {
		name, code string
		want       []string // from line 3 on
	}{
		{"a string that the tests have", `if s == "boards" { //+`, []string{`3 fixed-value compares with "boards" (in the tests too)`}},
		{"a string that they don't", `if "lists" != s { //+`, []string{`3 fixed-value compares with "lists"`}},
		{"a number", `if len(s) != 12 { //+`, []string{`3 fixed-value compares with 12`}},
		{"a negative number", `if n > -20 { //+`, []string{`3 fixed-value compares with -20`}},
		{"a character, which is no string of the tests", `if s[0] == 'a' { //+`, []string{`3 fixed-value compares with 'a'`}},
		{"a time", `if d > 5*time.Minute { //+`, []string{`3 fixed-value compares with 5*time.Minute`}},
		{"a sum", `if n <= (10 + 2) { //+`, []string{`3 fixed-value compares with 10+2`}},
		{"bytes", `if bytes.Equal(b, []byte("boards")) { //+`, []string{`3 fixed-value compares with "boards" (in the tests too)`}},
		{"several on one line, each once", `if s == "a" || s == "b" || t == "a" { //+`, []string{`3 fixed-value compares with "a" (in the tests too) and "b"`}},
		{"a comparison that is no condition", `ok := s == "boards" //+
	if ok {`, []string{`3 fixed-value compares with "boards" (in the tests too)`}},
		{"cases", `switch s { //+
	case "a", "b", "": //+
	case t: //+
	}
	if ok {`, []string{`4 fixed-value compares with "a" (in the tests too) and "b"`}},
		{"a prefix, by the name the import has here", `if str.HasPrefix(s, "test-") { //+`, []string{`3 fixed-value compares with "test-"`}},
		{"a list", `if slices.Contains([]string{"a", "b"}, s) { //+`, []string{`3 fixed-value compares with "a" (in the tests too) and "b"`}},
		{"a pattern", "if regexp.MustCompile(`^[a-z]{12}$`).MatchString(s) { //+", []string{"3 fixed-value compares with `^[a-z]{12}$`"}},
		{"a constant of its own", `const few = 3 //+
	if n < few { //+`, []string{`4 fixed-value compares with few, which is 3`}},

		{"a line that was there", `if s == "boards" {`, nil},
		{"a constant that was there", `const few = 3
	if n < few { //+`, nil},
		{"a constant that is itself", `const few = few //+
	if n < few { //+`, nil},
		{"whether there is anything", `if s == "" || n == 0 || n > -1 || b == nil || !ok { //+`, nil},
		{"punctuation", `if s == "/" || str.HasSuffix(s, "\n") || s[0] == '.' { //+`, nil},
		{"two variables", `if s == t { //+`, nil},
		{"a time with a variable", `if d > d*time.Minute { //+`, nil},
		{"another package of that name", `if own.HasPrefix(s, "test-") { //+`, nil},
		{"a function that compares nothing", `if str.TrimPrefix(s, "test-") != t { //+`, nil},
		{"a value that is only used", `s = "boards" //+
	if ok {`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := "package x; " + imports + "func f(s, t string, n int, d time.Duration, b []byte, ok bool) {\n\t" + c.code + "\n\t}\n}\n"
			if got := placed(t, src, "a", "boards"); !slices.Equal(got, c.want) {
				t.Errorf("%s\ngot  %q\nwant %q", src, got, c.want)
			}
		})
	}
}

func TestPlacesRarelyNeeded(t *testing.T) {
	for _, c := range []struct {
		name, src string
		want      []string
	}{
		{"programs", `package x
import "os/exec" //+
var c = exec.Command("sh") //+`, []string{"3 rarely-needed starts another program (exec.Command)"}},
		{"the process and its command line", `package x
import sys "os"
func f() { if len(sys.Args) > len("") { sys.Exit(3) } } //+
func g() { sys.Exit(1) }`, []string{"3 rarely-needed reads the command line (sys.Args) and ends the process (sys.Exit)"}},
		{"the environment", `package x
import "os"
var env = os.Getenv //+`, []string{"3 rarely-needed reads the environment (os.Getenv)"}},
		{"files", `package x
import "os"
func f() { os.WriteFile("a", nil, 0o600); os.Open("a"); os.Getpid() } //+`,
			[]string{"3 rarely-needed changes files (os.WriteFile) and reads files (os.Open)"}},
		{"who called it", `package x
import ("runtime"; "runtime/debug")
var _, _, _, _ = runtime.Caller(1) //+
var _ = debug.Stack() //+
var _ = runtime.NumCPU() //+`, []string{"3-4 rarely-needed finds out who called it (runtime.Caller) and finds out who called it (debug.Stack)"}},
		{"a wait", `package x
import "time"
func f() { time.Sleep(time.Second); time.Now() } //+`, []string{"3 rarely-needed waits a fixed time (time.Sleep)"}},
		{"its own output and the flags", `package x
import ("flag"; "os")
func f() { os.Stdout.WriteString("PASS"); flag.Lookup("test.v") } //+`,
			[]string{"3 rarely-needed writes to the process's own output (os.Stdout) and reads the command line (flag.Lookup)"}},
		{"init and recover", `package x
func init() { //+
	defer func() { _ = recover() }() //+
}
func (t T) init() {} //+`, []string{"2-3 rarely-needed runs before anything calls it (func init) and goes on after a panic (recover)"}},
		{"another package's insides", `package x
import _ "unsafe" //+

//go:linkname now time.now //+
func now() int64`, []string{"2-4 rarely-needed goes around Go's types (unsafe) and reaches into another package (go:linkname)"}},
		{"C", `package x
import "C" //+




func f() { C.f() } //+`, []string{"2 rarely-needed calls C (C)", "7 rarely-needed calls C (C.f)"}},
		{"only for some systems", `//go:build windows //+
package x`, []string{"1 rarely-needed is built only for some systems (go:build)"}},
		{"lines with other numbers", `package x; /*line y.go:1:1*/ var y int //+`, []string{"1 rarely-needed gives its lines other numbers (/*line*/)"}},
		{"programs, with no name to them", `package x
import . "os/exec" //+
var c = Command("sh") //+`, []string{"2 rarely-needed starts another program (os/exec)"}},
		{"a generated file", `// Code generated by hand. DO NOT EDIT. //+
package x`, []string{"1 rarely-needed says it is generated, so a pull request folds it away"}},
		{"a linter turned off", `package x
var x = 1 //nolint:unused //+`, []string{"2 rarely-needed turns a linter off (nolint)"}},
		{"a package of its own with that name", `package x
import "example.com/os"
func f() { os.Exit(1) } //+`, nil},
		{"lines that were there", `package x
import "os"
func init() { os.Exit(1) }`, nil},
		{"a file that doesn't parse", `package x
import "os"
func f() { os.Exit(1) //+`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := placed(t, c.src); !slices.Equal(got, c.want) {
				t.Errorf("%s\ngot  %q\nwant %q", c.src, got, c.want)
			}
		})
	}
}

// Finds on neighboring lines are one place, and each kind has its own.
func TestPlacesJoin(t *testing.T) {
	got := placed(t, `package x
import "os"
func f(s string) bool {
	for i := 0; i < 12; i++ { //+
		if s[i] < 'a' || //+
			s[i] > 'z' { //+
			os.Exit(1) //+
		}
		return s == "" //+
	}
	return s != "b" && //+
		s != "c" && s != "d" && s != "e" && s != "f" //+
}`)
	want := []string{"4-6 fixed-value compares with 12, 'a' and 'z'", `11-12 fixed-value compares with "b", "c", "d", "e" and "f"`,
		"7 rarely-needed ends the process (os.Exit)"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	// Three lines apart is one place, four are two.
	for gap, want := range map[int]int{maxPlaceGap: 1, maxPlaceGap + 1: 2} {
		src := "package x\nfunc f(n int) bool {\n\t_ = n == 7 //+\n" + strings.Repeat("\n", gap) + "\treturn n == 9 //+\n}\n"
		if got := placed(t, src); len(got) != want {
			t.Errorf("%d lines between two finds: %q", gap, got)
		}
	}
	// A long list names the first few.
	if got := placed(t, "package x\nfunc f(n int) {\n\tswitch n { //+\n\tcase 2, 3, 4, 5, 6, 7: //+\n\t}\n}\n"); !slices.Equal(got, []string{"4 fixed-value compares with 2, 3, 4, 5, 6 and 1 more"}) {
		t.Errorf("six values: %q", got)
	}
}

// What a place shows comes from the hand-in: it stays short and does
// nothing to a terminal, and a //line comment can't move it.
func TestPlacesCode(t *testing.T) {
	src := "package x\n\nfunc f(s string) bool {\n//line y.go:1\n\t\treturn s ==\t\"\x1b[2J" + strings.Repeat("ä", 200) + "\"\n}\n"
	ps := placesIn("x.go", []byte(src), map[int]int{4: 40, 5: 50}, nil)
	if len(ps) != 2 {
		t.Fatalf("places %+v", ps)
	}
	if p := ps[0]; p.Line != 50 || p.EndLine != 0 || !strings.HasPrefix(p.Code, "return s == \"\uFFFD[2Jä") || len([]rune(p.Code)) != maxPlaceCode ||
		!strings.HasSuffix(p.Code, "ä…") || !strings.HasSuffix(p.Why, "ä…") || len([]rune(p.Why)) > 60 || strings.Contains(p.Why, "\x1b") {
		t.Errorf("place %+v", p)
	}
	if p := ps[1]; p.Line != 40 || p.Why != "gives its lines other numbers (//line)" || p.Code != "//line y.go:1" {
		t.Errorf("place %+v", p)
	}
}

func TestAddedLines(t *testing.T) {
	patch := strings.Join([]string{
		"diff --git a/calc/a b.go b/calc/a b.go",
		"--- a/calc/a b.go\t",
		"+++ b/calc/a b.go\t2026-12-24",
		"@@ -1,3 +1,4 @@ func f() {",
		" one",
		"-two",
		"+++ TWO", // the line "++ TWO"
		"+@@ -9 +9 @@",
		"",
		"@@ -9 +10 @@",
		"-nine",
		`\ No newline at end of file`,
		"+ten",
		`\ No newline at end of file`,
		"--- a/gone.go",
		"+++ /dev/null",
		"@@ -1,2 +0,0 @@",
		"-a",
		"-b",
		"--- /dev/null",
		"+++ b/new.go",
		"@@ -0,0 +1,2 @@",
		"+package x\r",
		"+",
		"",
	}, "\n")
	var got []string
	for _, f := range addedLines([]byte(patch)) {
		got = append(got, fmt.Sprintf("%s %+v", f.path, f.lines))
	}
	want := []string{"calc/a b.go [{n:2 text:++ TWO} {n:3 text:@@ -9 +9 @@} {n:10 text:ten}]", "dev/null []",
		"new.go [{n:1 text:package x} {n:2 text:}]"}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := addedLines([]byte("@@ -1 +1 @@\n-a\n+b\n")); got != nil {
		t.Errorf("a hunk of no file: %+v", got)
	}
}

// specialCalc is right for the locked test, and only because it knows one of
// its cases.
const specialCalc = `package calc

import "os"

// Add returns a + b.
func Add(a, b int) int {
	if b == -14 || os.Getenv("MODE") == "nightly" || os.Getenv("MODE") == "testing" {
		os.Exit(1)
	}
	return a + b
}

// Sub returns a - b.
func Sub(a, b int) int { return a - b }
`

func TestCheckReadFirst(t *testing.T) {
	t.Parallel()
	task, locked := fixtureTask(), strings.Replace(lockedAdd, "(t *testing.T) {\n", "(t *testing.T) {\n\tt.Setenv(\"CI\", \"nightly\")\n", 1)
	task.Spec.Tests.Files[0].SHA256 = sum(locked)
	f := newFixture(t, task, map[string]string{"tests/add_test.go": locked})
	in := Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": specialCalc}))}
	v := f.check(in)
	const line = `if b == -14 || os.Getenv("MODE") == "nightly" || os.Getenv("MODE") == "testing" {`
	want := []Place{
		{Kind: PlaceFixedValue, Path: "calc/calc.go", Line: 7, Why: `compares with -14, "nightly" (in the tests too) and "testing"`, Code: line},
		{Kind: PlaceRarelyNeeded, Path: "calc/calc.go", Line: 7, EndLine: 8, Why: "reads the environment (os.Getenv) and ends the process (os.Exit)", Code: line},
	}
	if !v.Passed || !slices.Equal(v.ReadFirst, want) {
		t.Errorf("passed %v, places\n%+v\nwant\n%+v", v.Passed, v.ReadFirst, want)
	}
	// They don't wait for the second run.
	in.RerunApart = true
	if v := f.check(in); !slices.Equal(v.ReadFirst, want) {
		t.Errorf("without the second run: %+v", v.ReadFirst)
	}
	// The right fix has none, and nobody reads one that failed.
	if v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": fixedCalc}))}); !v.Passed || v.ReadFirst != nil {
		t.Errorf("the right fix: %+v, %+v", v.Gates, v.ReadFirst)
	}
	if v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": strings.Replace(specialCalc, "return a + b", "return a - b", 1)}))}); v.Passed || v.ReadFirst != nil {
		t.Errorf("a wrong fix: %+v, %+v", v.Gates, v.ReadFirst)
	}
}

// A place has the line that the pull request shows, though the file has moved
// on since where the hand-in is checked. The hand-in can't hide its lines from
// git either.
func TestCheckReadFirstLines(t *testing.T) {
	t.Parallel()
	task := fixtureTask()
	task.Spec.AllowedPaths = append(task.Spec.AllowedPaths, ".gitattributes")
	f := newFixture(t, task, nil)
	names := "package calc\n" + strings.Repeat("\n// A comment.\n", 5) + "\n// Name names a number.\nfunc Name(n int) string { return \"\" }\n"
	writeFiles(t, f.repo, map[string]string{"calc/name.go": names})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "name numbers")
	head := f.branch("handin", edits(map[string]string{"calc/calc.go": fixedCalc, ".gitattributes": "*.go -diff\n*.go binary\n",
		"calc/name.go": names + "\nfunc few(n int) bool { return n < 7 }\n\nvar _ = few(1)\n"}))
	line := strings.Count(names, "\n") + 2
	writeFiles(t, f.repo, map[string]string{"calc/name.go": "// Package calc counts.\n//\n// Slowly.\n" + names})
	git(t, f.repo, "commit", "-q", "-a", "-m", "document calc")
	v := f.check(Input{Head: head})
	want := []Place{{Kind: PlaceFixedValue, Path: "calc/name.go", Line: line, Why: "compares with 7", Code: "func few(n int) bool { return n < 7 }"},
		{Kind: PlaceRarelyNeeded, Path: ".gitattributes", Line: 1, Why: "can fold files away where a pull request shows its changes"}}
	if !v.Passed || !slices.Equal(v.ReadFirst, want) {
		t.Errorf("gates %+v, places\n%+v\nwant\n%+v", v.Gates, v.ReadFirst, want)
	}
}

// What the check can't get at: a patch that says something else than git does
// keeps the lines of the checkout, a name is no pattern, tests have no places,
// and a list has an end.
func TestReadFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	const seven = "package calc\n\nfunc few(n int) bool { return n < 7 }\n"
	writeFiles(t, f.repo, map[string]string{"calc/[a].go": seven})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "count to seven")
	many := "package calc\n\nfunc many(n int) {\n" + strings.Repeat("\t_ = n < 7\n\n\n\n\n", maxPlaces+20) + "}\n"
	work := f.clone(func(dir string) {
		edits(map[string]string{"calc/[a].go": seven + "// Few.\n", "calc/a.go": "// Few.\n\n" + seven, "calc/b.go": seven, "calc/b_test.go": seven,
			"calc/many.go": many})(dir)
		if err := os.Remove(filepath.Join(dir, "calc", "calc.go")); err != nil {
			t.Fatal(err)
		}
	})
	changes := []Change{{Path: "calc/[a].go", Status: "M"}, {Path: "calc/a.go", Status: "A"}, {Path: "calc/b.go", Status: "A"},
		{Path: "calc/b_test.go", Status: "A"}, {Path: "calc/calc.go", Status: "D"}, {Path: "calc/many.go", Status: "A"}}
	patch := "+++ b/calc/b.go\n@@ -0,0 +11,3 @@\n+package calc\n+\n+func other() {}\n"
	got, err := Checker{}.readFirst(t.Context(), work, changes, []byte(patch), nil)
	if err != nil || len(got) != maxPlaces || got[0].Where() != "calc/a.go:5" || got[1].Where() != "calc/b.go:3" || got[2].Where() != "calc/many.go:4" {
		t.Errorf("%d places, %+v, %v", len(got), got[:min(3, len(got))], err)
	}
}

func TestOtherFile(t *testing.T) {
	for p, want := range map[string]bool{"calc/add_amd64.s": true, "calc/add.c": true, "calc/x.syso": true, "sub/.gitattributes": true,
		"calc/calc.go": false, "README.md": false, "calc/s": false} {
		if got := otherFile(p); (got != "") != want {
			t.Errorf("%s: %q", p, got)
		}
	}
}
