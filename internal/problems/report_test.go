package problems

import (
	"fmt"
	"strings"
	"testing"
)

func failedVerdict() *Verdict {
	v := &Verdict{
		Task:   "fix-add",
		Base:   "0123456789abcdef0123456789abcdef01234567",
		Patch:  PatchDigest{SHA256: strings.Repeat("ab", 32)},
		Spec:   SpecDigest{SHA256: strings.Repeat("cd", 32)},
		Runner: Runner{Kind: "ci", Go: "go1.26.0"},
		Tests: []TestResult{
			{Package: "./calc", Test: "TestAdd", Result: "pass", Elapsed: 0.01},
			{Package: "./calc", Test: "TestAdd/negative", Result: "fail", Elapsed: 0.02,
				Output: "add_test.go:9: Add(-1, -1) = 0, want -2\n</pre><script>alert(1)</script>"},
		},
		FailedPackages: []string{"example.com/calc/report"},
	}
	v.add(Gate{Name: GateApply, Passed: true})
	v.add(Gate{Name: GateScope, Passed: true})
	v.add(Gate{Name: GateMustPass, Detail: "TestAdd/negative failed"})
	v.add(Gate{Name: GateKeepPassing, Passed: true})
	return v
}

// pipes counts the unescaped pipes in a line: a table row with n cells has
// n+1.
func pipes(line string) int {
	n := 0
	for i := 0; i < len(line); i++ {
		if line[i] == '|' && (i == 0 || line[i-1] != '\\') {
			n++
		}
	}
	return n
}

func TestMarkdown(t *testing.T) {
	v := failedVerdict()
	v.Gates[1].Detail = "leaves out a|b"
	md := Markdown(v)
	for _, want := range []string{
		"### Hand-in for `fix-add` failed",
		"Base `0123456789ab`, patch `abababababab`, spec `cdcdcdcdcdcd`, checked by the `ci` runner with `go1.26.0`.",
		"| apply | ✅ passed |",
		"| scope | ✅ passed: `leaves out a\\|b` |",
		"| must-pass | ❌ `TestAdd/negative failed` |",
		"| `./calc` | `TestAdd` | ✅ `pass` | 0.01s |",
		"| `./calc` | `TestAdd/negative` | ❌ `fail` | 0.02s |",
		"<details><summary>./calc TestAdd/negative output</summary>",
		"&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;</pre>",
		"Packages that failed for another reason: `example.com/calc/report`.",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("summary lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "TestAdd output") {
		t.Errorf("a passing test's output is shown:\n%s", md)
	}

	v = failedVerdict()
	v.Gates[2].Passed, v.Passed, v.Tests = true, true, v.Tests[:1]
	if md := Markdown(v); !strings.Contains(md, "### Hand-in for `fix-add` passed") || strings.Contains(md, "<details>") {
		t.Errorf("passing summary:\n%s", md)
	}

	// A test that passed once and not again has its output shown too, and
	// one that never ran has none.
	v = failedVerdict()
	v.Gates, v.Tests = []Gate{{Name: GateMustPass, Passed: true}, {Name: GateRerun, Detail: "failed when run again"}}, v.Tests[:1]
	v.Rerun = []TestResult{{Package: "./calc", Test: "TestAdd", Result: "fail", Output: "3, not 4"}, {Package: "./calc", Test: "TestSub", Result: resultForged}}
	md = Markdown(v)
	if !strings.Contains(md, "| rerun | ❌ `failed when run again` |") || !strings.Contains(md, "<details><summary>./calc TestAdd output</summary>") || !strings.Contains(md, "3, not 4") ||
		strings.Contains(md, "TestSub") {
		t.Errorf("a summary of a second run:\n%s", md)
	}

	// So has a test that isn't the task's.
	v.Rerun, v.Others = nil, []TestResult{{Package: "./report", Test: "TestOld", Result: "fail", Output: "no report"}}
	if md := Markdown(v); !strings.Contains(md, "<details><summary>./report TestOld output</summary>\n\n<pre>no report</pre>") {
		t.Errorf("a summary of another test that failed:\n%s", md)
	}
}

// Tests that skipped say nothing about the hand-in, so both summaries name
// them, and not every one of many.
func TestSkippedText(t *testing.T) {
	v := failedVerdict()
	if s := v.SkippedText(); s != "" || strings.Contains(Markdown(v), "skipped") {
		t.Fatalf("no test skipped, but: %q\n%s", s, Markdown(v))
	}
	v.Skipped = []PackageTests{{Package: "./calc", Tests: []string{"TestBig/`a`"}}}
	if s := v.SkippedText(); s != "1 test skipped, so it says nothing about the hand-in: ./calc TestBig/`a`" {
		t.Errorf("one test: %q", s)
	}
	if md := Markdown(v); !strings.Contains(md, "\n1 test skipped, so it says nothing about the hand-in: `./calc` `` TestBig/`a` ``.\n") {
		t.Errorf("one test:\n%s", md)
	}
	v.Skipped = append(v.Skipped, PackageTests{Package: "./report", Tests: []string{"TestA", "TestB", "TestC", "TestD", "TestE"}})
	if s := v.SkippedText(); s != "6 tests skipped, so they say nothing about the hand-in: ./calc TestBig/`a`, ./report TestA, TestB, TestC and 2 more" {
		t.Errorf("many tests: %q", s)
	}
	for i := range maxNoted {
		v.Skipped = append(v.Skipped, PackageTests{Package: fmt.Sprintf("./p%d", i), Tests: []string{"TestX"}})
	}
	if s := v.SkippedText(); !strings.HasPrefix(s, "16 tests skipped") || !strings.HasSuffix(s, ", ./p7 TestX and 2 more") {
		t.Errorf("many packages: %q", s)
	}
}

// A hand-in names its own files and tests: none of them can add a link,
// break a table row, close a code span or end the output block.
func TestMarkdownEscapesTheHandIn(t *testing.T) {
	v := failedVerdict()
	v.Task = "fix|add"
	v.Gates[1] = Gate{Name: GateScope, Detail: "[approved](https://example.com) | is protected; a`b``c is protected\n| x | y |"}
	v.Tests[1].Test = "TestAdd/`|`"
	v.Tests[1].Package = "./calc\n\n<b>bold</b>"
	md := Markdown(v)
	for _, line := range strings.Split(md, "\n") {
		switch {
		case strings.HasPrefix(line, "| Gate"), strings.HasPrefix(line, "| scope"), strings.HasPrefix(line, "| apply"),
			strings.HasPrefix(line, "| must-pass"), strings.HasPrefix(line, "| keep-passing"):
			if pipes(line) != 3 {
				t.Errorf("gate row %q has %d cell borders, want 3", line, pipes(line))
			}
		case strings.HasPrefix(line, "| Package"), strings.HasPrefix(line, "| `"), strings.HasPrefix(line, "| ``"):
			if pipes(line) != 5 {
				t.Errorf("test row %q has %d cell borders, want 5", line, pipes(line))
			}
		}
	}
	for _, want := range []string{
		"### Hand-in for `fix\\|add` failed",
		"| scope | ❌ ```[approved](https://example.com) \\| is protected; a`b``c is protected \\| x \\| y \\|``` |",
		"| `./calc <b>bold</b>` |",
		"| `` TestAdd/`\\|` `` |",
		"<summary>./calc &lt;b&gt;bold&lt;/b&gt; TestAdd/`|` output</summary>",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("summary lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "\n\n<b>") || strings.Contains(md, "\n| x | y |") {
		t.Errorf("hand-in text started its own block:\n%s", md)
	}
}

func TestMarkdownStaysUnderTheSummaryLimit(t *testing.T) {
	v := failedVerdict()
	out := strings.Repeat("x", 4096)
	v.Tests = nil
	for i := range 300 {
		v.Tests = append(v.Tests, TestResult{Package: "./calc", Test: fmt.Sprintf("TestCase%d", i), Result: "fail", Output: out})
	}
	md := Markdown(v)
	if len(md) > maxSummary {
		t.Fatalf("summary is %d bytes, over %d", len(md), maxSummary)
	}
	shown := strings.Count(md, "<details>")
	if shown == 0 || !strings.Contains(md, fmt.Sprintf("The output of %d more tests is in the verdict.", 300-shown)) {
		t.Fatalf("shows %d outputs and doesn't say how many are left out", shown)
	}
}

func TestAnnotations(t *testing.T) {
	v := failedVerdict()
	v.Gates[1] = Gate{Name: GateScope, Detail: "a 100% hack\r\n::warning::fake, calc/add_test.go is protected"}
	got := Annotations(v)
	want := []string{
		"::error title=problems check%3A scope gate failed::a 100%25 hack%0D%0A::warning::fake, calc/add_test.go is protected",
		"::error title=problems check%3A must-pass gate failed::TestAdd/negative failed",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Annotations =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, a := range got {
		if strings.ContainsAny(a, "\r\n") {
			t.Fatalf("%q spans lines, so the rest would be a command of its own", a)
		}
	}
	v.Gates = []Gate{{Name: GateApply, Passed: true}}
	if a := Annotations(v); len(a) != 0 {
		t.Fatalf("a passing verdict has annotations %q", a)
	}
}

// How much of the new code the tests run is only for a hand-in that passed.
func TestCoverageText(t *testing.T) {
	v := failedVerdict()
	v.Coverage = &Coverage{Statements: 48, Run: 41}
	if s := v.CoverageText(); s != "" || strings.Contains(Markdown(v), "new statements") {
		t.Errorf("a hand-in that failed: %q\n%s", s, Markdown(v))
	}
	v.Gates, v.Passed = []Gate{{Name: GateApply, Passed: true}}, true
	for c, want := range map[Coverage]string{
		{}:                        "",
		{Statements: 1}:           "No test runs its one new statement.",
		{Statements: 1, Run: 1}:   "The tests run its one new statement.",
		{Statements: 5}:           "No test runs any of its 5 new statements.",
		{Statements: 5, Run: 5}:   "The tests run all 5 of its new statements.",
		{Statements: 48, Run: 41}: "The tests run 41 of its 48 new statements.",
	} {
		v.Coverage = &c
		if s, md := v.CoverageText(), Markdown(v); s != want || strings.Contains(md, " new statement") != (want != "") || !strings.Contains(md, "\n"+want+"\n") {
			t.Errorf("%+v: %q, want %q, in\n%s", c, s, want, md)
		}
	}
	v.Coverage = nil
	if s := v.CoverageText(); s != "" || strings.Contains(Markdown(v), " new statement") {
		t.Errorf("nobody found out: %q", s)
	}
}

// The places to read first are for a hand-in that passed. Their text comes
// from the hand-in, so it can't change the layout.
func TestReadFirstText(t *testing.T) {
	v := failedVerdict()
	v.ReadFirst = []Place{
		{Kind: PlaceFixedValue, Path: "calc/a,b.go", Line: 5, EndLine: 9, Why: "compares with \"a|b\"", Code: "if s == \"a|b\" { // `x`"},
		{Kind: PlaceRarelyNeeded, Path: ".gitattributes", Line: 1, Why: "can fold files away\n::error::fake"},
	}
	if s, md := v.ReadFirstText(), Markdown(v); s != "" || strings.Contains(md, "Read these lines") || len(Annotations(v)) != 1 {
		t.Fatalf("a hand-in that failed: %q\n%s\n%q", s, md, Annotations(v))
	}
	v.Gates, v.Passed = []Gate{{Name: GateApply, Passed: true}}, true
	want := "Read these lines first. The tests can't say whether they are right: some may only suit the cases that the tests have, and some no test runs.\n" +
		"  calc/a,b.go:5-9  compares with \"a|b\"\n      if s == \"a|b\" { // `x`\n  .gitattributes:1  can fold files away\n::error::fake\n"
	if s := v.ReadFirstText(); s != want {
		t.Errorf("text\n%s\nwant\n%s", s, want)
	}
	md := Markdown(v)
	for _, row := range []string{"\n**Read these lines first.** The tests can't say", "\n| `calc/a,b.go:5-9` | `compares with \"a\\|b\"` | `` if s == \"a\\|b\" { // `x` `` |\n",
		"\n| `.gitattributes:1` | `can fold files away ::error::fake` |  |\n"} {
		if !strings.Contains(md, row) {
			t.Errorf("summary lacks %q:\n%s", row, md)
		}
	}
	if got := Annotations(v); strings.Join(got, "\n") != "::notice file=calc/a%2Cb.go,line=5,endLine=9,title=Read this first::compares with \"a|b\"\n"+
		"::notice file=.gitattributes,line=1,endLine=1,title=Read this first::can fold files away%0A::error::fake" {
		t.Errorf("annotations %q", got)
	}

	// Of many, each shows as many as it can.
	v.ReadFirst = nil
	for i := range 23 {
		v.ReadFirst = append(v.ReadFirst, Place{Path: "calc/x.go", Line: i + 1, Why: "compares with 7"})
	}
	if s := v.ReadFirstText(); strings.Count(s, "compares with") != maxShownPlaces || !strings.HasSuffix(s, "calc/x.go:20  compares with 7\n  3 more are in the verdict.\n") {
		t.Errorf("many:\n%s", s)
	}
	if md := Markdown(v); strings.Count(md, "compares with") != maxShownPlaces || !strings.Contains(md, "\n3 more are in the verdict.\n") {
		t.Errorf("many:\n%s", md)
	}
	if got := Annotations(v); len(got) != 10 || !strings.Contains(got[9], "line=10,") {
		t.Errorf("many: %q", got)
	}
}
