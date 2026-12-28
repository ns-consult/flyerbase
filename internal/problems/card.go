package problems

import (
	"fmt"
	"strings"
)

// summaryRows bounds each list in a card's summary, so it fits on one
// screen; the JSON card has everything.
const summaryRows = 8

// Summary is the card on one screen: whether the spec can be locked and its
// risk, the must-pass tests on the base, the clauses, the fakes, and each
// finding with its fix.
func (c *Card) Summary() string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	state := "lockable"
	if !c.Lockable {
		state = "NOT lockable"
	}
	title := c.Task
	if c.Problem != "" {
		title += " (problem " + c.Problem + ")"
	}
	line("%s: %s, %s risk", title, state, c.Risk.Level)
	line("  base %.12s, spec %.12s, %d runs on the base with the locked tests in", c.Base, c.Spec.SHA256, c.Runs)
	if c.Others == OthersNever {
		line("  the packages' other tests are left out, since the spec goes back to its writer whatever they do")
	}
	if c.Objective != "" {
		line("  %s", c.Objective)
	}

	line("must-pass tests on the base:")
	rows(&b, len(c.Tests), func(i int) string {
		t := c.Tests[i]
		s := fmt.Sprintf("    %s %s: %s", t.Package, t.Test, strings.Join(t.Results, ", "))
		if len(t.Clauses) > 0 {
			s += " (checks " + strings.Join(t.Clauses, ", ") + ")"
		}
		return s
	})
	if d := c.Demo; d != nil {
		line("what the demo shows on the base (%s):", d.Result)
		shows := strings.Split(d.Text(), "\n")
		rows(&b, len(shows), func(i int) string { return "    " + shows[i] })
	}
	if len(c.Clauses) > 0 {
		line("clauses:")
		rows(&b, len(c.Clauses), func(i int) string {
			cl := c.Clauses[i]
			tests := "no test"
			if len(cl.Tests) > 0 {
				tests = strings.Join(cl.Tests, ", ")
			}
			return fmt.Sprintf("    %s: %s", cl.ID, tests)
		})
	}
	if len(c.Fakes) > 0 {
		line("fakes:")
		rows(&b, len(c.Fakes), func(i int) string {
			f := c.Fakes[i]
			how := "PASSED every gate"
			switch {
			case f.Caught:
				how = "caught by " + f.Gate
			case f.Untested && f.Gate == GateMustPass:
				how = "untested, it doesn't build"
			case f.Untested && f.Gate == GateRerun:
				how = "untested, it writes test results itself"
			case f.Gate == GateRerun:
				how = "PASSED the tests once, and not a second time"
			case f.Untested:
				how = "untested, refused by " + f.Gate
			}
			if f.Base != "" {
				how += fmt.Sprintf(", on %.12s, since it no longer applies to the base", f.Base)
			}
			return fmt.Sprintf("    %s: %s", fakeLabel(f.Attack, f.Name), how)
		})
	}
	if a := c.Against; a != nil {
		how := "PASSES its tests"
		switch {
		case a.Fails:
			how = fmt.Sprintf("fails the %s gate each time: %s", a.Gate, a.Detail)
		case a.Gate != "":
			how = fmt.Sprintf("shows nothing, by the %s gate: %s", a.Gate, a.Detail)
		}
		line("the change that it was written against, %s:", a.Handin)
		line("    %s", how)
	}
	if len(c.Assistants) > 0 {
		line("lock assistants:")
		rows(&b, len(c.Assistants), func(i int) string {
			a := &c.Assistants[i]
			return fmt.Sprintf("    %s: %s", a.Attack, a.describe())
		})
	}
	for _, r := range c.Risk.Reasons {
		line("risk: %s", r)
	}
	if len(c.Findings) == 0 {
		line("no findings")
		return b.String()
	}
	blocking := 0
	for _, f := range c.Findings {
		if f.Blocks {
			blocking++
		}
	}
	line("findings (%d of %d block the lock):", blocking, len(c.Findings))
	rows(&b, len(c.Findings), func(i int) string {
		f := c.Findings[i]
		mark := "warn  "
		if f.Blocks {
			mark = "BLOCKS"
		}
		return fmt.Sprintf("  %s %s\n         fix: %s", mark, f.Detail, f.Fix)
	})
	return b.String()
}

// rows writes up to summaryRows rows, then says how many more the card has.
func rows(b *strings.Builder, n int, row func(int) string) {
	for i := 0; i < n && i < summaryRows; i++ {
		b.WriteString(row(i))
		b.WriteByte('\n')
	}
	if n > summaryRows {
		fmt.Fprintf(b, "    and %d more in the card\n", n-summaryRows)
	}
}
