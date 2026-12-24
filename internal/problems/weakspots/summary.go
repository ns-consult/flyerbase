package weakspots

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// most is how many lines the summary has for a function. The report has all.
const most = 10

// Summary says it in one screen.
func (r *Report) Summary() string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	name := r.Task
	if r.Problem != "" {
		name = r.Problem + "/" + r.Task
	}
	p("%s: what its tests leave open (spec %.12s, base %.12s)", name, r.Spec, r.Base)
	for _, f := range r.Fixes {
		if f.Passed {
			p("  ok      %s passes every gate", f.Name)
		} else {
			p("  REFUSED %s at %s: %s", f.Name, f.Gate, f.Detail)
		}
	}
	if !r.Accepted() {
		p("\nA right fix has to pass, so the tests ask for more than the brief does, or the fix isn't right. See to that first.")
		return b.String()
	}
	if len(r.NotRun) > 0 {
		p("\nNo test runs this part of the fix:")
		for _, pl := range r.NotRun[:min(len(r.NotRun), most)] {
			p("  %s  %s", lines(pl), pl.Code)
		}
	}
	r.sameSummary(&b)
	r.mistakesSummary(&b)
	if r.Tried > 0 && r.Skipped > 0 {
		p("  %s skipped here, as without a database, and so can't notice anything. -env gives the tests what they need.", plural(r.Skipped, "test"))
	}
	if len(r.Failing) > 0 {
		p("  Can't notice anything, since it fails here without a mistake too: %s", few(r.Failing))
	}
	return b.String()
}

// sameSummary lists what never varies, a function at a time.
func (r *Report) sameSummary(b *strings.Builder) {
	if len(r.Same) == 0 {
		return
	}
	b.WriteString("\nIn the functions that the fix changes, the agreed tests never vary this. A wrong fix that only works for it\npasses them:\n")
	for _, in := range byFunction(r.Same, func(s Same) string { return s.Path + "  " + s.Func }) {
		fmt.Fprintf(b, "  %s\n", in.name)
		var unset []string
		n := 0
		for _, s := range in.list {
			if s.Unset {
				unset = append(unset, s.What...)
			} else if n++; n <= most {
				fmt.Fprintf(b, "    %s\n", s)
			}
		}
		if n > most {
			fmt.Fprintf(b, "    ... and %d more in the report\n", n-most)
		}
		if len(unset) > 0 {
			slices.SortStableFunc(unset, func(a, b string) int { return depth(a) - depth(b) })
			fmt.Fprintf(b, "    %s: %s\n", few(unset), neverSet)
		}
	}
}

// few are the first of many names.
func few(names []string) string {
	if n := len(names) - most; n > 0 {
		return strings.Join(names[:most], ", ") + fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(names, ", ")
}

// mistakesSummary lists the mistakes that no test notices, a function at a
// time.
func (r *Report) mistakesSummary(b *strings.Builder) {
	switch {
	case r.Tried == 0:
		return
	case len(r.Mistakes) == 0:
		fmt.Fprintf(b, "\nOf %d small mistakes in and around the fix, the tests notice each one.\n", r.Tried)
		return
	}
	const each = 6
	fmt.Fprintf(b, "\nOf %d small mistakes in and around the fix, no test notices when the code does one of these %d instead:\n", r.Tried, len(r.Mistakes))
	for _, in := range byFunction(r.Mistakes, func(m Mistake) string {
		switch {
		case m.Func == "":
			return m.Path
		case m.Calls > 0:
			return m.Path + "  " + m.Func + ", " + plural(m.Calls, "call") + " away"
		}
		return m.Path + "  " + m.Func + ", changed by the fix"
	}) {
		fmt.Fprintf(b, "  %s\n", in.name)
		for _, m := range in.list[:min(len(in.list), each)] {
			fmt.Fprintf(b, "    line %d: %s\n", m.Line, m.What)
		}
		if n := len(in.list) - each; n > 0 {
			fmt.Fprintf(b, "    ... and %d more in the report\n", n)
		}
	}
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// group is what a report says about one function.
type group[T any] struct {
	name string
	list []T
}

func byFunction[T any](all []T, name func(T) string) []group[T] {
	var out []group[T]
	for _, x := range all {
		n := name(x)
		i := slices.IndexFunc(out, func(g group[T]) bool { return g.name == n })
		if i < 0 {
			i, out = len(out), append(out, group[T]{name: n})
		}
		out[i].list = append(out[i].list, x)
	}
	return out
}

// String is one line about it.
func (s Same) String() string {
	line := strings.Join(s.What, ", ") + ": " + s.Is
	if s.Others != "" {
		line += " (other tests: " + s.Others + ")"
	}
	return line
}

func lines(p problems.Place) string {
	if p.EndLine > p.Line {
		return fmt.Sprintf("%s:%d-%d", p.Path, p.Line, p.EndLine)
	}
	return fmt.Sprintf("%s:%d", p.Path, p.Line)
}
