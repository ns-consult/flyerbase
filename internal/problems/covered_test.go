package problems

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Every statement counts once: a block's own statements count for it, and what
// only declares doesn't run. Those that start on a new line say which.
func TestStatementsIn(t *testing.T) {
	t.Parallel()
	src := `package x

var a = f() //+

func f() int { //+
	const three = 3 //+
	type t struct{} //+
	var n int //+
	n = 1
	if n = g(); n > three { //+
		n++; n-- //+
	} else if n < 0 { //+
		{ //+
			n = 2 //+
		} //+
	} //+
again: //+
	for i := range n { //+
		if i > 9 { continue again } //+
		;
	}
	switch n { //+
	case 1: //+
		n = 5 //+
	default:
		n = 6
	}
	select { //+
	case <-c: //+
		n = 7 //+
	}
	return func() int { //+
		return n //+
	}() //+
}

func h() { n++ } //+
`
	numbers := map[int]int{}
	for i, l := range strings.Split(src, "\n") {
		if strings.HasSuffix(l, "//+") {
			numbers[i+1] = 100 + i + 1
		}
	}
	var got []string
	for _, s := range statementsIn([]byte(src), numbers) {
		if s.n == 0 {
			got = append(got, fmt.Sprintf("old %d.%d-%d f%d", s.line, s.col, s.end, s.decl))
			continue
		}
		if s.n != 100+s.line {
			t.Errorf("line %d is %d", s.line, s.n)
		}
		got = append(got, fmt.Sprintf("%d.%d-%d f%d", s.n, s.col, s.end, s.decl))
	}
	want := []string{"108.2-108 f1", "old 9.2-0 f1", "110.2-116 f1", "111.3-111 f1", "111.8-111 f1", "114.4-114 f1", "118.2-118 f1", "119.3-119 f1", "119.14-119 f1",
		"122.2-122 f1", "124.3-124 f1", "old 26.3-0 f1", "128.2-128 f1", "130.3-130 f1", "132.2-134 f1", "133.3-133 f1", "137.12-137 f2"}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := statementsIn([]byte("not go"), map[int]int{1: 1}); got != nil {
		t.Errorf("no Go: %+v", got)
	}
}

// A return of the error that was just checked, as it is or wrapped, is what
// most code does with one. One that returns something else may lose it.
func TestPassesOn(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]bool{
		"if err != nil { return err }":                           true,
		"if err != nil { return 0, err }":                        true,
		`if err != nil { return 0, fmt.Errorf("x: %w", err) }`:   true,
		"if err := f(); err != nil { return err }":               true,
		"if err != nil { return nil }":                           false,
		"if err != nil { return err, nil }":                      false,
		"if err != nil { return errOther }":                      false,
		"if err != nil { return }":                               false,
		"if err == nil { return err }":                           false,
		"if nil != err { return err }":                           false,
		"if x.err != nil { return x.err }":                       false,
		"if n != 1 { return n }":                                 false,
		"if err != errOther { return err }":                      false,
		"if err != nil { err = f(err) }":                         false,
		"if err != nil { if n > 1 { return err } }":              false,
		"if err != nil { return err } else { return err }":       true,
		"if err != nil && n > 1 { return err }":                  false,
		"for err != nil { return err }":                          false,
		"switch { case err != nil: return err }":                 false,
		"if err != nil { return func() error { return err }() }": true,
	} {
		src := "package x\n\nfunc f() (int, error) {\n" + body + "\n}\n"
		got := false
		for _, s := range statementsIn([]byte(src), map[int]int{4: 4}) {
			got = got || s.passesOn
		}
		if got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

func TestReadProfile(t *testing.T) {
	t.Parallel()
	p, err := readProfile(strings.NewReader("mode: set\nexample.com/m/a b.go:3.14,5.3 2 0\nexample.com/m/x.go:7.2,9.4 1 1\nexample.com/m/a b.go:3.14,5.3 2 10\n" +
		"example.com/m/x.go:9.4,11.2 1 0\nexample.com/m/x.go:12.2,12.8 1 3\n"))
	if err != nil {
		t.Fatal(err)
	}
	for at, want := range map[[3]any]bool{
		{"a b.go", 3, 14}: true, {"a b.go", 3, 13}: false, {"a b.go", 3, 90}: true, {"a b.go", 4, 1}: true, {"a b.go", 5, 2}: true, {"a b.go", 5, 3}: false,
		{"a b.go", 2, 20}: false, {"a b.go", 6, 1}: false,
		{"x.go", 7, 2}: true, {"x.go", 8, 1}: true, {"x.go", 9, 3}: true, {"x.go", 9, 4}: false, {"x.go", 10, 1}: false, {"x.go", 12, 2}: true, {"x.go", 12, 8}: false,
		{"y.go", 7, 2}: false,
	} {
		if got := p.at("example.com/m/"+at[0].(string), at[1].(int), at[2].(int)); got != want {
			t.Errorf("%v ran: %v", at, got)
		}
	}
	if _, err := readProfile(strings.NewReader("mode: set\nx.go:99999999999999999999.2,9.4 1 1\n")); err == nil {
		t.Error("a line that is no number")
	}
}

// New code that no test runs is listed from the first statement to the last
// with nothing between them that ran or was there before, the longest parts
// first. What only passes on an error isn't, unless it is among other such
// code.
func TestCoverageLook(t *testing.T) {
	t.Parallel()
	// Statements as line[-end], with ! for one that ran, e for one that passes
	// on an error, and o for an old one; | starts another function.
	file := func(name, statements string) (codeFile, map[string]bool) {
		f, ran, decl := codeFile{path: name}, map[string]bool{}, 1
		for _, w := range strings.Fields(statements) {
			if w == "|" {
				decl++
				continue
			}
			s := statement{col: 2, decl: decl, passesOn: strings.HasSuffix(w, "e")}
			w = strings.TrimSuffix(w, "e")
			w, old := strings.CutSuffix(w, "o")
			w, run := strings.CutSuffix(w, "!")
			if n, _ := fmt.Sscanf(w, "%d-%d", &s.line, &s.end); n == 1 {
				s.end = s.line
			}
			if s.n, s.end = 1000+s.line, 1000+s.end; old {
				s.n, s.end = 0, 0
			}
			f.statements, ran[fmt.Sprintf("%s:%d.2", name, s.line)] = append(f.statements, s), run
		}
		return f, ran
	}
	for name, c := range map[string]struct {
		statements, want string
	}{
		"all of it runs":              {"1! 2! 3!", "3/3"},
		"none of it does":             {"1 2 3", "0/3 1-3"},
		"parts":                       {"1! 2 3-5 4! 6 7! 8! 9", "4/8 2-5 6-6 9-9"},
		"longest first":               {"1 2! 3 4 5 6! 7 8", "2/8 3-5 7-8 1-1"},
		"old code":                    {"1 2 3o 4 5!o 6 7e 8o 9! 10o", "1/6 1-2 6-7 4-4"},
		"only old code":               {"1o 2!o", "0/0"},
		"another function":            {"1 | 2 3 | 4", "0/4 2-3 1-1 4-4"},
		"a statement of several":      {"1-9 2 3", "0/3 1-9"},
		"only an error passed on":     {"1! 2e 3! 4 5e 6 7! 8e 9e", "3/9 4-6"},
		"a part that starts with one": {"1! 2e 3", "1/3 2-3"},
		"nothing":                     {"", "0/0"},
		"many":                        {strings.Repeat("1 2! ", maxNotRun+3), fmt.Sprintf("13/26%s", strings.Repeat(" 1-1", maxNotRun))},
	} {
		f, ran := file("a.go", c.statements)
		var r CoverageReport
		r.look([]codeFile{f}, func(file string, line, col int) bool { return ran[fmt.Sprintf("%s:%d.%d", file, line, col)] })
		got := fmt.Sprintf("%d/%d", r.Run, r.Statements)
		for _, l := range r.NotRun {
			if l.Path != "a.go" {
				t.Errorf("%s: in %s", name, l.Path)
			}
			got += fmt.Sprintf(" %d-%d", l.Line-1000, l.EndLine-1000)
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	// Each file starts anew.
	a, _ := file("a.go", "1 2")
	b, _ := file("b.go", "1")
	var r CoverageReport
	r.look([]codeFile{a, b}, func(string, int, int) bool { return false })
	if want := []Lines{{"a.go", 1001, 1002}, {"b.go", 1001, 1001}}; !slices.Equal(r.NotRun, want) || r.Statements != 3 || r.Run != 0 {
		t.Errorf("two files: %+v", r)
	}
}

// roomyCalc is right for the locked test, with code that no test runs.
const roomyCalc = `// Add returns the sum of a and b.
func Add(a, b int) int {
	if a > 1<<20 {
		a--
		// Too large.
		a++
	}
	return a + b
}

// Sub returns a minus b.
func Sub(a, b int) int { return a - b }

func half(n int) (int, error) {
	if n%2 != 0 {
		return 0, errOdd
	}
	return n / 2, nil
}

var _ = func() (int, error) {
	n, err := half(4)
	if err != nil {
		return 0, err
	}
	return n, nil
}
`

// A hand-in that passed says how much of its new code the tests run, and where
// the code is that none runs, by the lines of its own patch.
func TestCheckCoverage(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	comments := strings.Repeat("\n// A comment.\n", 5) + "\n"
	base := "package calc\n" + comments + strings.TrimPrefix(brokenCalc, "package calc\n\n")
	writeFiles(t, f.repo, map[string]string{"calc/calc.go": base, "calc/old.go": "package calc\n\nfunc old() int { return 1 }\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "comment")
	edit := edits(map[string]string{"calc/calc.go": "package calc\n" + comments + roomyCalc, "calc/notes.md": "Notes.\n",
		"calc/odd.go": "package calc\n\nimport \"errors\"\n\nvar errOdd = errors.New(\"odd\")\n", "report/extra/extra.go": "package extra\n\nfunc Extra() int { return 1 }\n\nfunc Same(s string) string { return s }\n",
		"report/report.go": strings.NewReplacer("package report\n", "package report\n\nimport \"example.com/fixture/report/extra\"\n", "+ s", "+ extra.Same(s)").Replace(reportGo), "report/report_windows.go": "package report\n\nfunc other() {\n\tprintln()\n}\n"})
	head := f.branch("handin", func(dir string) {
		edit(dir)
		if err := os.Remove(filepath.Join(dir, "calc", "old.go")); err != nil {
			t.Fatal(err)
		}
	})
	writeFiles(t, f.repo, map[string]string{"calc/calc.go": "// Package calc counts.\n//\n// Slowly.\n" + base})
	git(t, f.repo, "commit", "-q", "-a", "-m", "document calc")
	notRun := func(line, end int, path, code string) Place {
		return Place{Kind: PlaceNotRun, Path: path, Line: line, EndLine: end, Why: "no test runs it", Code: code}
	}
	want := []Place{{Kind: PlaceFixedValue, Path: "calc/calc.go", Line: 15, Why: "compares with 1<<20", Code: "if a > 1<<20 {"},
		notRun(16, 18, "calc/calc.go", "a--"), notRun(27, 30, "calc/calc.go", "if n%2 != 0 {"), notRun(34, 38, "calc/calc.go", "n, err := half(4)"),
		notRun(3, 0, "report/extra/extra.go", "func Extra() int { return 1 }"), notRun(4, 0, "report/report_windows.go", "println()")}
	in := Input{Head: head, Coverage: true}
	v := f.check(in)
	if !v.Passed || v.Coverage == nil || *v.Coverage != (Coverage{Statements: 15, Run: 4}) || !slices.Equal(v.ReadFirst, want) {
		t.Fatalf("gates %+v, %+v, places\n%+v\nwant\n%+v", v.Gates, v.Coverage, v.ReadFirst, want)
	}

	// Without being asked, a check takes no such run. One of its own says the
	// same.
	alone := f.check(Input{Head: head})
	if !alone.Passed || alone.Coverage != nil || !slices.Equal(alone.ReadFirst, want[:1]) {
		t.Errorf("unasked: %+v, %+v", alone.Coverage, alone.ReadFirst)
	}
	c := Checker{TempDir: t.TempDir()}
	in.Spec, in.Repo = f.spec, f.repo
	r, err := c.Coverage(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.Resolve(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if err := alone.AddCoverage(r, h.Patch); err != nil || alone.Coverage == nil || *alone.Coverage != *v.Coverage || !slices.Equal(alone.ReadFirst, want) {
		t.Errorf("a run of its own: %+v, %+v, %v", alone.Coverage, alone.ReadFirst, err)
	}

	// All of it can run, and a hand-in that failed doesn't say.
	f = newFixture(t, fixtureTask(), nil)
	for name, c := range map[string]struct {
		calc string
		want *Coverage
	}{
		"the right fix":          {fixedCalc, &Coverage{Statements: 1, Run: 1}},
		"with a case of its own": {strings.Replace(fixedCalc, "return a + b", "if a == 1<<20 { return b }; return a + b", 1), &Coverage{Statements: 3, Run: 2}},
		"a wrong fix":            {strings.Replace(fixedCalc, "a + b", "b - a", 1), nil},
	} {
		v := f.check(Input{Patch: f.patch(edits(map[string]string{"calc/calc.go": c.calc})), Coverage: true})
		if v.Passed != (c.want != nil) || (v.Coverage == nil) != (c.want == nil) || c.want != nil && *v.Coverage != *c.want {
			t.Errorf("%s: passed %v, %+v, want %+v", name, v.Passed, v.Coverage, c.want)
		}
	}
}

// A verdict takes the numbers of a run of its own only for the same check, and
// looks its lines up in the hand-in: the hand-in's code ran where they were
// counted.
func TestAddCoverage(t *testing.T) {
	t.Parallel()
	const patch = `diff --git a/calc/calc.go b/calc/calc.go
--- a/calc/calc.go
+++ b/calc/calc.go
@@ -3,2 +3,5 @@
 func Add(a, b int) int {
-	return a - b
+	if a > 1000 {
+		return 7 | 8
+	}
+	return a + b
 }
diff --git a/calc/notes.md b/calc/notes.md
--- a/calc/notes.md
+++ b/calc/notes.md
@@ -1 +1,2 @@
 Notes.
+More.
diff --git a/calc/new_test.go b/calc/new_test.go
new file mode 100644
--- /dev/null
+++ b/calc/new_test.go
@@ -0,0 +1 @@
+package calc
`
	special := Place{Kind: PlaceFixedValue, Path: "calc/calc.go", Line: 4, Why: "compares with 1000", Code: "if a > 1000 {"}
	at := func() *Verdict {
		v := &Verdict{Task: "fix-add", Problem: "calc", Base: "b", Patch: PatchDigest{SHA256: sum(patch)}, Spec: SpecDigest{SHA256: "s"}, ReadFirst: []Place{special}}
		v.add(Gate{Name: GateMustPass, Passed: true})
		return v
	}
	good := func() *CoverageReport {
		return &CoverageReport{Task: "fix-add", Problem: "calc", Base: "b", Patch: sum(patch), Spec: "s", Coverage: Coverage{Statements: 9, Run: 6},
			NotRun: []Lines{{Path: "calc/calc.go", Line: 7, EndLine: 7}, {Path: "calc/calc.go", Line: 5, EndLine: 6}}}
	}
	v := at()
	if err := v.AddCoverage(good(), []byte(patch)); err != nil {
		t.Fatal(err)
	}
	want := []Place{special, {Kind: PlaceNotRun, Path: "calc/calc.go", Line: 5, EndLine: 6, Why: "no test runs it", Code: "return 7 | 8"},
		{Kind: PlaceNotRun, Path: "calc/calc.go", Line: 7, Why: "no test runs it", Code: "return a + b"}}
	if !v.Passed || *v.Coverage != (Coverage{Statements: 9, Run: 6}) || !slices.Equal(v.ReadFirst, want) {
		t.Errorf("%+v, places %+v", v.Coverage, v.ReadFirst)
	}

	line := func(edit func(*Lines)) func(*Verdict, *CoverageReport) {
		return func(_ *Verdict, r *CoverageReport) { edit(&r.NotRun[1]) }
	}
	const other, numbers, old = "another check", "don't add up", "isn't new"
	for name, c := range map[string]struct {
		edit func(*Verdict, *CoverageReport)
		want string
	}{
		"a second time":       {func(v *Verdict, _ *CoverageReport) { v.Coverage = &Coverage{} }, "has its coverage already"},
		"a failed verdict":    {func(v *Verdict, _ *CoverageReport) { v.Passed = false }, "failed a gate"},
		"another task":        {func(_ *Verdict, r *CoverageReport) { r.Task = "fix-sub" }, other},
		"another problem":     {func(_ *Verdict, r *CoverageReport) { r.Problem = "algebra" }, other},
		"another spec":        {func(_ *Verdict, r *CoverageReport) { r.Spec = "x" }, other},
		"another base":        {func(_ *Verdict, r *CoverageReport) { r.Base = "x" }, other},
		"another hand-in":     {func(_ *Verdict, r *CoverageReport) { r.Patch = "x" }, other},
		"another verdict":     {func(v *Verdict, _ *CoverageReport) { v.Patch.SHA256 = "x" }, other},
		"neither's patch":     {func(v *Verdict, r *CoverageReport) { v.Patch.SHA256, r.Patch = "x", "x" }, other},
		"fewer than none":     {func(_ *Verdict, r *CoverageReport) { r.Run = -1 }, numbers},
		"more than there are": {func(_ *Verdict, r *CoverageReport) { r.Run = 10 }, numbers},
		"numbers that wrap":   {func(_ *Verdict, r *CoverageReport) { r.Statements, r.Run = math.MinInt, 1 }, numbers},
		"places that all ran": {func(_ *Verdict, r *CoverageReport) { r.Run = 8 }, numbers},
		"too many places": {func(_ *Verdict, r *CoverageReport) {
			r.Statements, r.NotRun = 99, slices.Repeat(r.NotRun[:1], maxNotRun+1)
		}, numbers},
		"another file":         {line(func(l *Lines) { l.Path = "calc/other.go" }), old},
		"one that isn't Go":    {line(func(l *Lines) { *l = Lines{Path: "calc/notes.md", Line: 2, EndLine: 2} }), old},
		"one of a test":        {line(func(l *Lines) { *l = Lines{Path: "calc/new_test.go", Line: 1, EndLine: 1} }), old},
		"a line from before":   {line(func(l *Lines) { l.Line = 3 }), old},
		"an end from before":   {line(func(l *Lines) { l.EndLine = 8 }), old},
		"an end before it all": {line(func(l *Lines) { l.EndLine = 4 }), old},
	} {
		v, r := at(), good()
		c.edit(v, r)
		was := *v
		if err := v.AddCoverage(r, []byte(patch)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if v.Coverage != was.Coverage || !slices.Equal(v.ReadFirst, was.ReadFirst) {
			t.Errorf("%s: the verdict changed: %+v", name, v)
		}
	}
	if err := at().AddCoverage(nil, []byte(patch)); err == nil || !strings.Contains(err.Error(), "no report") {
		t.Errorf("no report: %v", err)
	}
	if err := at().AddCoverage(good(), []byte(patch+"\n")); err == nil || !strings.Contains(err.Error(), other) {
		t.Errorf("another patch: %v", err)
	}
}

// The run with coverage decides nothing. A test that fails only then leaves
// the verdict as it is, without numbers: it stopped early, so they would be
// too low. A hand-in that failed or adds no statement takes no such run.
func TestCheckWithoutCoverage(t *testing.T) {
	t.Parallel()
	f := newFixture(t, fixtureTask(), nil)
	add := func(first string) string {
		return strings.Replace(fixedCalc, "{ return a + b }", "{\n"+first+"\treturn a + b\n}", 1)
	}
	writeFiles(t, f.repo, map[string]string{"calc/calc.go": add("\tb = -b\n"), "report/cover_test.go": "package report\n\nimport \"testing\"\n\n" +
		"func TestUncovered(t *testing.T) {\n\tif testing.CoverMode() != \"\" {\n\t\tt.Fatal(\"covered\")\n\t}\n}\n"})
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-q", "-m", "a test that wants no coverage")
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *-coverprofile*) echo \"$*\" >>%q;; esac\nexec go \"$@\"\n", log)
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := Checker{TempDir: t.TempDir(), Go: filepath.Join(dir, "go")}
	for _, step := range []struct {
		name, calc string
		passed     bool
		want       *Coverage
		runs       int // with coverage, so far
	}{
		{"a wrong fix", add("\tb = 0\n"), false, nil, 0},
		{"without a new statement", add("\t// Both.\n"), true, &Coverage{}, 0},
		{"with one", add("\ta = a + 0\n"), true, nil, 1},
	} {
		in := Input{Spec: f.spec, Repo: f.repo, Patch: f.patch(edits(map[string]string{"calc/calc.go": step.calc})), Coverage: true}
		v, err := c.Check(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		ran, _ := os.ReadFile(log)
		if n := strings.Count(string(ran), "\n"); v.Passed != step.passed || !reflect.DeepEqual(v.Coverage, step.want) || v.ReadFirst != nil || n != step.runs {
			t.Errorf("%s: passed %v, %+v, places %+v, after %d runs", step.name, v.Passed, v.Coverage, v.ReadFirst, n)
		}
		if step.runs == 0 {
			continue
		}
		if r, err := c.Coverage(t.Context(), in); err == nil || err.Error() != "the tests of ./report didn't pass with coverage" {
			t.Errorf("%s: %+v, %v", step.name, r, err)
		}
	}
}
