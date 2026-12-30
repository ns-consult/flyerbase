package deskcli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// changes prints what passed on a problem and isn't on the main branch yet:
// what each change does, who made it, what shows that it works and what to
// look at, and whether the next release can bring it. It works with the
// agent's token or as a guest.
func (d *deskCLI) changes(args []string) error {
	set, cfgFlag := d.flags("changes")
	guest := set.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var out desk.Changes
	if err := d.look(ctx, path, *guest, desk.ToolChanges, desk.ProblemIn{Problem: *problem}, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	return d.printChanges(out)
}

func (d *deskCLI) printChanges(out desk.Changes) error {
	n, on := len(out.Changes), 0
	for _, c := range out.Changes {
		if c.OnBranch {
			on++
		}
	}
	branch := printable(out.Branch, false)
	head := fmt.Sprintf("%s passed and %s on the main branch yet", changesWord(n), plural(n, "isn't", "aren't"))
	switch {
	case n == 0:
		head = "nothing that passed waits for the main branch"
	case branch == "":
		head += ". A person merges each pull request"
	case on == n:
		head += fmt.Sprintf(". %s on %s, so the next release can bring %s", plural(n, "It is", "All are"), branch, plural(n, "it", "them"))
	case on == 0:
		head += fmt.Sprintf(". %s on %s yet, so the next release can't bring %s", plural(n, "It isn't", "None is"), branch, plural(n, "it", "them"))
	default:
		head += fmt.Sprintf(". %d of them %s on %s, so the next release can bring %s", on, plural(on, "is", "are"), branch, plural(on, "that one", "those"))
	}
	_, _ = fmt.Fprintf(d.stdout, "Problem %s (%s): %s.\n", printable(out.Problem, false), printable(out.Title, false), head)
	if r := out.Last; r != nil {
		_, _ = fmt.Fprintf(d.stdout, "The last release, at %s, brought %s.\n", localTime(r.At), printable(strings.Join(r.Tasks, ", "), false))
	}
	for _, c := range out.Changes {
		if _, err := fmt.Fprintln(d.stdout, "\n"+strings.Join(changeLines(c, branch, out.GetsRead, out.At), "\n")); err != nil {
			return err
		}
	}
	switch {
	case !out.Releases && out.Request != "":
		_, _ = fmt.Fprintf(d.stdout, "\nTo release what is on %s, open this pull request, or merge it if it is open:\n%s\n", branch, printable(out.Request, false))
	case out.Releases && slices.ContainsFunc(out.Changes, func(c desk.Change) bool { return c.Approved == nil }):
		_, _ = fmt.Fprintf(d.stdout, "\nWhat the problem's owner approves goes to the main branch by itself:\nflyerbase desk approve -problem %s -all\n", printable(out.Problem, false))
	}
	if n := len(out.Waiting); n > 0 {
		them := plural(n, "it", "them")
		_, _ = fmt.Fprintf(d.stdout, "\n%d more %s passed and %s for the problem's owner to look at %s before %s on %s:\n",
			n, plural(n, "change", "changes"), plural(n, "waits", "wait"), them, plural(n, "it goes", "they go"), branch)
		for _, c := range out.Waiting {
			_, _ = fmt.Fprintln(d.stdout, "\n"+strings.Join(changeLines(c, branch, out.GetsRead, out.At), "\n"))
		}
		_, _ = fmt.Fprintf(d.stdout, "\nTo let one on, once you have read it: flyerbase desk admit -problem %s TASK\n", printable(out.Problem, false))
	}
	return nil
}

// changeLines say what a person needs to decide about a change of a problem whose
// work collects on branch, if that isn't empty, and whose changes the desk has
// another agent read, if getsRead.
func changeLines(c desk.Change, branch string, getsRead bool, now time.Time) []string {
	out := []string{printable(c.Task, false) + "  " + printable(c.Title, false)}
	add := func(format string, args ...any) { out = append(out, "  "+fmt.Sprintf(format, args...)) }
	add("%s, by %s (%s), passed %s ago", printable(c.Pull, false), printable(c.By.Holder, false),
		printable(strings.Join(nonEmpty(c.By.Seat, c.By.Model), ", "), false), held(now.Sub(c.PassedAt)))
	switch h := c.Hold; {
	case h != nil && h.Fault != nil:
		add("Not on %s: %s has shown that it lets something through: %s", branch, printable(h.Fault.Agent, false), strings.ReplaceAll(printable(h.Fault.Says, true), "\n", "\n  "))
		add("The test and what it saw: flyerbase desk card -card %s", printable(h.Fault.Card, false))
	case h != nil && h.Maker != "":
		add("Not on %s: it waits for the problem's owner to look at it, since it is by the member %s.", branch, printable(h.Maker, false))
	case h != nil:
		add("Not on %s: it waits for the problem's owner to look at it, since it brings tests by %s.", branch, printable(strings.Join(h.Writers, " and "), false))
	case branch != "" && !c.OnBranch:
		add("Not on %s yet.", branch)
	}
	if len(c.Needs) > 0 {
		add("Can't go without: %s.", printable(strings.Join(c.Needs, ", "), false))
	}
	if b := c.TakenBack; b != nil {
		why := ", and doesn't say why."
		if b.Reason != "" {
			why = ": " + strings.ReplaceAll(printable(b.Reason, true), "\n", "\n  ")
		}
		add("The main branch had it with others, and commit %s took them back %s ago%s", printable(b.Commit[:min(len(b.Commit), 12)], false), held(now.Sub(b.At)), why)
	}
	if a := c.Approved; a != nil {
		does := "so it goes to the main branch by itself."
		switch n := len(c.Waits); {
		case n > 0:
			does = fmt.Sprintf("but it waits for %s, which %s go out yet.", printable(strings.Join(c.Waits, " and "), false), plural(n, "doesn't", "don't"))
		case c.Held != "":
			does = "but it doesn't go out yet. " + printable(c.Held, false)
		}
		add("Approved by %s %s ago, %s", printable(a.By, false), held(now.Sub(a.At)), does)
	}
	for _, w := range c.Whole {
		var others []string
		for _, p := range w.Parts {
			if !p.This {
				others = append(others, p.Title)
			}
		}
		beside := ""
		if len(others) > 0 {
			beside = ", beside: " + strings.Join(others, ", ")
		}
		add("A part of %s (%s)%s.", printable(w.Title, false), printable(w.Task, false), printable(beside, false))
	}
	if says := cmpOr(c.Says, strings.TrimSpace(c.Objective)); says != "" {
		add("%s", strings.ReplaceAll(printable(says, true), "\n", "\n  "))
	}
	if d := c.Demo; d != nil && d.After != nil {
		add("Watch: %s", printable(d.Watch, false))
		for _, side := range []struct{ name, text string }{{"Before", d.Before.Text()}, {"After", d.After.Text()}} {
			if side.text != "" {
				add("%s:\n    %s", side.name, strings.ReplaceAll(printable(side.text, true), "\n", "\n    "))
			}
		}
	}
	for _, w := range c.DoneWhen {
		add("- %s", printable(strings.Join(strings.Fields(w), " "), false))
	}
	for _, t := range c.Tests {
		add("Passed: %s", printable(t.Package+" "+strings.Join(t.Tests, ", "), false))
	}
	for _, t := range c.Touches {
		add("It changes %s, so look there yourself: %s", printable(t.Words, false), printable(t.Text(), false))
	}
	for _, d := range c.Drops {
		add("%s of %s %s away with it. %s", printable(strings.Join(d.Tests, ", "), false), printable(d.Path, false), plural(len(d.Tests), "goes", "go"), printable(d.Why, false))
	}
	if c.Coverage != nil && c.Coverage.String() != "" {
		add("%s", c.Coverage)
	}
	if g := c.Gap; g != nil {
		var names []string
		for _, f := range g.Fakes {
			names = append(names, cmpOr(f.Name, f.Patch[:min(len(f.Patch), 12)]))
		}
		add("Its tests are known to let wrong fixes through: %s. %s", printable(strings.Join(names, ", "), false), printable(g.Why, false))
	}
	for i, p := range c.ReadFirst {
		if i == 0 {
			add("Look at first:")
		}
		if i == maxToRead {
			add("  and %d more, which -json shows", len(c.ReadFirst)-i)
			break
		}
		add("  %s", printable(p.Where()+"  "+p.Why, false))
	}
	for _, r := range c.Readings {
		add("%s", strings.ReplaceAll(readingSays(r), "\n", "\n    "))
	}
	if getsRead && len(c.Readings) == 0 {
		add("No other agent has read it yet.")
	}
	return out
}

// readingSays says what an agent found that read a change.
func readingSays(r desk.Reading) string {
	who, does := agentSays(r.Agent, r.Seat, r.Model), "read it and has no objection"
	if r.WroteTests {
		who += ", which also wrote its tests,"
	}
	if r.Objects {
		does = "read it and OBJECTS"
	}
	says := who + " " + does + ": " + r.Says
	if r.Test != nil {
		says += "\n" + testSays(*r.Test)
	}
	return printable(says, true)
}

// agentSays names an agent by its client, whose it is and its model.
func agentSays(id, seat, model string) string {
	return clientOf(id) + " (" + strings.Join(nonEmpty(seat, model), ", ") + ")"
}

// testSays says what the checker made of the tests that an agent brought with its
// objection, and a second agent, if one judged them.
func testSays(t desk.Brought) string {
	switch t.Result {
	case desk.TestsShow:
		says := "The change FAILS the tests that it brought, each time that the checker ran them: " + t.Detail
		if t.Opinion != nil {
			says += "\n" + opinionSays(*t.Opinion)
		}
		return says + "\nThis shows them, and how to make them the task's own: flyerbase desk card -card " + t.Card
	case desk.TestsShowNothing:
		return "The tests that it brought show nothing: " + t.Detail
	}
	return "The checker is yet to run the tests that it brought on the change."
}

// opinionSays says what a second agent makes of tests that came with an objection.
func opinionSays(o desk.Opinion) string {
	who, does := agentSays(o.Agent, o.Seat, o.Model), "DOESN'T agree"
	if o.Maker {
		who += ", which made the change,"
	}
	if o.Agrees {
		does = "agrees"
	}
	return who + " " + does + " with these tests: " + o.Says
}

func changesWord(n int) string { return fmt.Sprintf("%d %s", n, plural(n, "change", "changes")) }

// branchLine says how far the merged tasks of a problem whose work collects on
// a branch are, or is empty for one without.
func branchLine(st desk.Status) string {
	if st.Branch == "" {
		return ""
	}
	merged, released, approved := 0, 0, 0
	for _, ts := range st.Tasks {
		if ts.State == desk.StateMerged {
			merged++
		}
		switch {
		case ts.Released != nil:
			released++
		case ts.Approved != nil:
			approved++
		}
	}
	line := fmt.Sprintf("What passes collects on %s until a release.", printable(st.Branch, false))
	if merged > 0 {
		line += fmt.Sprintf(" %d of its %d merged %s released.", released, merged, plural(merged, "task is", "tasks "+plural(released, "is", "are")))
	}
	if approved > 0 {
		line += fmt.Sprintf(" %d more %s approved for the main branch.", approved, plural(approved, "is", "are"))
	}
	return line
}
