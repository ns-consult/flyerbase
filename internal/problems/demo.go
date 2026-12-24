package problems

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Shown is what a spec's demo printed in one run: on the base, or with a hand-in.
type Shown struct {
	// Result is how its test came out, as a TestResult has it.
	Result string `json:"result"`
	// Printed is what it printed, without what go test adds to it, and Cut says that
	// there was more: it holds up to 30 lines, and 2,000 characters.
	Printed string `json:"printed,omitempty"`
	Cut     bool   `json:"cut,omitempty"`
}

const (
	shownLines = 30
	shownRunes = 2000
)

// Text is what a person reads of a demo's run: what it printed, or why there is nothing
// to see. It is empty for one that nobody kept.
func (s *Shown) Text() string {
	if s == nil {
		return ""
	}
	var lines []string
	if s.Printed != "" {
		lines = append(lines, s.Printed)
	}
	if s.Cut {
		lines = append(lines, "…")
	}
	switch {
	case s.Result == "timeout":
		lines = append(lines, "It didn't come to an end in time.")
	case len(lines) > 0:
	case s.Result == "build-failed":
		lines = append(lines, "Not possible: the code that it uses isn't there.")
	default:
		lines = append(lines, "It printed nothing.")
	}
	return strings.Join(lines, "\n")
}

// UnmarshalJSON keeps what someone else wrote to the same limits, such as a pod that ran
// the code of a hand-in.
func (s *Shown) UnmarshalJSON(b []byte) error {
	type plain Shown
	if err := json.Unmarshal(b, (*plain)(s)); err != nil {
		return err
	}
	*s = shownAs(s.Result, s.Printed, s.Cut)
	return nil
}

// shown is what the spec's demo printed in this run, or nil if the spec has none.
func (o outcome) shown(spec Loaded) *Shown {
	d := spec.Spec.Demo
	if d == nil {
		return nil
	}
	ip := importPath(o.mod, d.Package)
	result, t := resultOf(o.run.pkgs[ip], d.Test)
	printed, cut := "", false
	if t != nil {
		printed, cut = t.printed.String(), t.printed.cut
	}
	if says, ok := o.examples[ip][d.Test]; ok {
		if result == "pass" {
			printed = says // go test only says that it printed that
		} else if got, _, ok := strings.Cut(printed, "\nwant"); ok {
			printed = strings.TrimPrefix(got, "got:\n")
		}
	}
	if result != "pass" {
		if at := trace.FindStringIndex(printed); at != nil {
			printed, cut = printed[:at[0]], false
		}
	}
	s := shownAs(result, printed, cut)
	return &s
}

// trace finds where Go starts to say what each goroutine was at, when a test panics or
// runs out of time.
var trace = regexp.MustCompile(`(?m)^(panic: test timed out after |goroutine \d+ .*\[.*\]:$)`)

// colors finds what sets a terminal's colors.
var colors = regexp.MustCompile("\x1b\\[[0-9;]*m")

// shownAs is a demo's output as a person gets to see it: plain text that starts and ends
// with a line that has something on it, and isn't indented as a whole.
func shownAs(result, printed string, cut bool) Shown {
	printed = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || r == '\u2028' || r == '\u2029') {
			return unicode.ReplacementChar
		}
		return r
	}, colors.ReplaceAllString(strings.ReplaceAll(strings.ToValidUTF8(printed, "\ufffd"), "\r\n", "\n"), ""))
	var lines []string
	margin, first := "", true
	for l := range strings.SplitSeq(printed, "\n") {
		l = strings.TrimRightFunc(l, unicode.IsSpace)
		if l == "" && len(lines) == 0 {
			continue
		}
		lines = append(lines, l)
		if l == "" {
			continue
		}
		indent := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if first {
			margin, first = indent, false
		}
		for !strings.HasPrefix(indent, margin) {
			margin = margin[:len(margin)-1]
		}
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > shownLines {
		lines, cut = lines[:shownLines], true
	}
	for i := range lines {
		lines[i] = strings.TrimPrefix(lines[i], margin)
	}
	out := strings.Join(lines, "\n")
	if utf8.RuneCountInString(out) > shownRunes {
		out, cut = strings.TrimRightFunc(string([]rune(out)[:shownRunes]), unicode.IsSpace), true
	}
	return Shown{Result: result, Printed: out, Cut: cut}
}
