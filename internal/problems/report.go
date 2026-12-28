package problems

import (
	"fmt"
	"html"
	"slices"
	"strings"
)

// maxSummary keeps a Markdown verdict under GitHub's 1 MiB limit for a job
// summary, with room to spare.
const maxSummary = 512 << 10

// Markdown renders a verdict for a CI job summary: the gates, the must-pass
// tests, then the output of each test that didn't pass. Everything that
// comes from the hand-in or its tests, paths and test names included, is
// shown as code or escaped HTML, so it can't change the layout, add a link
// or pass itself off as the checker's own words.
func Markdown(v *Verdict) string {
	var b strings.Builder
	result := "passed"
	if !v.Passed {
		result = "failed"
	}
	fmt.Fprintf(&b, "### Hand-in for %s %s\n\n", code(v.Task), result)
	fmt.Fprintf(&b, "Base %s, patch %s, spec %s, checked by the %s runner", code(short(v.Base)), code(short(v.Patch.SHA256)),
		code(short(v.Spec.SHA256)), code(v.Runner.Kind))
	if v.Runner.Go != "" {
		fmt.Fprintf(&b, " with %s", code(v.Runner.Go))
	}
	b.WriteString(".\n\n| Gate | Result |\n|---|---|\n")
	for _, g := range v.Gates {
		r := "✅ passed"
		switch {
		case !g.Passed:
			r = "❌ " + code(g.Detail)
		case g.Detail != "":
			r += ": " + code(g.Detail)
		}
		fmt.Fprintf(&b, "| %s | %s |\n", g.Name, r)
	}
	if len(v.Tests) > 0 {
		b.WriteString("\n| Package | Test | Result | Time |\n|---|---|---|---|\n")
		for _, t := range v.Tests {
			mark := "❌"
			if t.Result == "pass" {
				mark = "✅"
			}
			fmt.Fprintf(&b, "| %s | %s | %s %s | %.2fs |\n", code(t.Package), code(t.Test), mark, code(t.Result), t.Elapsed)
		}
	}
	if n, some := v.skips(code); n > 0 {
		fmt.Fprintf(&b, "\n%s: %s.\n", skipped(n), some)
	}
	if s := v.CoverageText(); s != "" {
		fmt.Fprintf(&b, "\n%s\n", s)
	}
	if v.Passed && v.Demo != nil {
		fmt.Fprintf(&b, "\nWhat its demo shows whoever approves it:\n\n<pre>%s</pre>\n", html.EscapeString(v.Demo.Text()))
	}
	if places, more := v.toRead(maxShownPlaces); len(places) > 0 {
		fmt.Fprintf(&b, "\n**Read these lines first.** %s\n\n| Where | What is there | Line |\n|---|---|---|\n", whyReadFirst)
		for _, p := range places {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", code(p.Where()), code(p.Why), code(p.Code))
		}
		if more > 0 {
			fmt.Fprintf(&b, "\n%d more are in the verdict.\n", more)
		}
	}
	if len(v.FailedPackages) > 0 {
		quoted := make([]string, len(v.FailedPackages))
		for i, p := range v.FailedPackages {
			quoted[i] = code(p)
		}
		fmt.Fprintf(&b, "\nPackages that failed for another reason: %s.\n", strings.Join(quoted, ", "))
	}
	left := 0
	for _, t := range slices.Concat(v.Tests, v.Others, v.Rerun) {
		if t.Result == "pass" || t.Output == "" {
			continue
		}
		block := fmt.Sprintf("\n<details><summary>%s %s output</summary>\n\n<pre>%s</pre>\n\n</details>\n",
			html.EscapeString(oneLine(t.Package)), html.EscapeString(oneLine(t.Test)), html.EscapeString(t.Output))
		if b.Len()+len(block) > maxSummary {
			left++
			continue
		}
		b.WriteString(block)
	}
	if left > 0 {
		fmt.Fprintf(&b, "\nThe output of %d more tests is in the verdict.\n", left)
	}
	return b.String()
}

// SkippedText says how many tests skipped, and names some, or is empty if
// none did.
func (v *Verdict) SkippedText() string {
	n, some := v.skips(func(s string) string { return s })
	if n == 0 {
		return ""
	}
	return skipped(n) + ": " + some
}

func skipped(n int) string {
	if n == 1 {
		return "1 test skipped, so it says nothing about the hand-in"
	}
	return fmt.Sprintf("%d tests skipped, so they say nothing about the hand-in", n)
}

// skips is how many tests skipped, and the first few of each package, each
// name through show.
func (v *Verdict) skips(show func(string) string) (int, string) {
	n, pkgs := 0, make([]string, len(v.Skipped))
	for i, s := range v.Skipped {
		n += len(s.Tests)
		names := make([]string, len(s.Tests))
		for j, name := range s.Tests {
			names[j] = show(name)
		}
		pkgs[i] = show(s.Package) + " " + listSome(names, 3)
	}
	return n, listSome(pkgs, maxNoted)
}

const (
	// maxShownPlaces is how many places to read first a summary shows.
	maxShownPlaces = 20
	// maxNotices is how many notices GitHub shows of one step.
	maxNotices = 10
	// whyReadFirst says what the places have in common.
	whyReadFirst = "The tests can't say whether they are right: some may only suit the cases that the tests have, and some no test runs."
)

// CoverageText says how much of the new code in a hand-in that passed its
// tests run, or is empty if there is none or nobody found out.
func (v *Verdict) CoverageText() string {
	if v.Coverage == nil || !v.Passed {
		return ""
	}
	return v.Coverage.String()
}

// String says it in a sentence, or is empty for a hand-in without new
// statements.
func (c Coverage) String() string {
	switch {
	case c.Statements <= 0:
		return ""
	case c.Run == 0 && c.Statements == 1:
		return "No test runs its one new statement."
	case c.Run == 0:
		return fmt.Sprintf("No test runs any of its %d new statements.", c.Statements)
	case c.Statements == 1:
		return "The tests run its one new statement."
	case c.Run == c.Statements:
		return fmt.Sprintf("The tests run all %d of its new statements.", c.Statements)
	}
	return fmt.Sprintf("The tests run %d of its %d new statements.", c.Run, c.Statements)
}

// Where is the place as path:line, or path:line-line for more than one.
func (p Place) Where() string {
	if p.EndLine > p.Line {
		return fmt.Sprintf("%s:%d-%d", p.Path, p.Line, p.EndLine)
	}
	return fmt.Sprintf("%s:%d", p.Path, p.Line)
}

// toRead is at most n of the places to read first, and how many more there
// are. A hand-in that failed has none: nobody has to read it.
func (v *Verdict) toRead(n int) ([]Place, int) {
	if !v.Passed {
		return nil, 0
	}
	n = min(n, len(v.ReadFirst))
	return v.ReadFirst[:n], len(v.ReadFirst) - n
}

// ReadFirstText lists the places that a reviewer of a hand-in that passed
// reads first, each with its line of code, or is empty if there are none.
func (v *Verdict) ReadFirstText() string {
	places, more := v.toRead(maxShownPlaces)
	if len(places) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Read these lines first. %s\n", whyReadFirst)
	for _, p := range places {
		fmt.Fprintf(&b, "  %s  %s\n", p.Where(), p.Why)
		if p.Code != "" {
			fmt.Fprintf(&b, "      %s\n", p.Code)
		}
	}
	if more > 0 {
		fmt.Fprintf(&b, "  %d more are in the verdict.\n", more)
	}
	return b.String()
}

// Annotations are GitHub Actions workflow commands, which GitHub shows with
// the pull request: one error for each failed gate, or, once every gate
// passed, one notice beside each of the lines to read first.
func Annotations(v *Verdict) []string {
	var out []string
	for _, g := range v.Gates {
		if !g.Passed {
			out = append(out, fmt.Sprintf("::error title=%s::%s", escapeProperty("problems check: "+g.Name+" gate failed"),
				escapeData(g.Detail)))
		}
	}
	places, _ := v.toRead(maxNotices)
	for _, p := range places {
		out = append(out, fmt.Sprintf("::notice file=%s,line=%d,endLine=%d,title=Read this first::%s", escapeProperty(p.Path), p.Line,
			max(p.Line, p.EndLine), escapeData(p.Why)))
	}
	return out
}

// escapeData and escapeProperty escape workflow command text the way
// GitHub's own toolkit does, so a path or test name can't end the command
// and start another.
func escapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

func escapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}

// code shows s as a Markdown code span that is safe in a table cell: on one
// line, with its pipes escaped, and fenced by more backticks than s has in a
// row, so nothing in s can close it. Nothing in a code span is a link,
// emphasis or HTML.
func code(s string) string {
	s = strings.ReplaceAll(oneLine(s), "|", `\|`)
	if s == "" {
		return ""
	}
	fence := "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// oneLine collapses runs of white space, line breaks included, to one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func short(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// MarkdownError renders a check that couldn't run, such as a spec whose
// locked test doesn't match its hash, for a CI job summary.
func MarkdownError(err error) string {
	return "### Couldn't check the hand-in\n\n" + code(err.Error()) + "\n"
}

// AnnotationError is the workflow command for a check that couldn't run.
func AnnotationError(err error) string {
	return "::error title=" + escapeProperty("problems check: couldn't check") + "::" + escapeData(err.Error())
}
