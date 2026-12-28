package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// stateWords say each of a task's states in a count.
var stateWords = map[string]string{
	desk.StateNoLock:   "waiting for a lock",
	desk.StateOpen:     "open",
	desk.StateLeased:   "leased",
	desk.StateChecking: "being checked",
	desk.StateVerified: "verified",
	desk.StateInParts:  "made in parts",
	desk.StateMerged:   "merged",
	desk.StateClosed:   "closed",
}

// tasks prints a problem's status feed: each task's state on the map, who
// holds it and what they're doing, what the checker is on, where each agent
// is, how many attempts each task has had, the reader's own hand-ins that
// failed their check, the ones that people turned down after they had passed,
// what waits for an agent that writes tests, what needs a person, and the
// problem's newest summary. With -follow it goes on with each task's moves as
// they happen, and with what the agents do. It works with the agent's token or
// as a guest.
func (d *deskCLI) tasks(args []string) error {
	set, cfgFlag := d.flags("tasks")
	guest := set.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	follow := set.Bool("follow", false, "then print each task's moves and what the agents do as it happens, until stopped")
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
	ctx, stop := d.interrupted()
	defer stop()
	st, err := d.problemStatus(ctx, path, *guest, *problem)
	if err != nil {
		return err
	}
	if *asJSON {
		err = d.printJSON(st)
	} else {
		err = d.printStatus(st)
	}
	if err != nil || !*follow {
		return err
	}
	return d.follow(ctx, path, *guest, *problem, st, *asJSON)
}

// problemStatus asks the desk for a problem's status feed.
func (d *deskCLI) problemStatus(ctx context.Context, path, guest, problem string) (st desk.Status, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err = d.look(ctx, path, guest, desk.ToolStatus, desk.ProblemIn{Problem: problem}, &st)
	return st, err
}

func (d *deskCLI) printStatus(st desk.Status) error {
	problem := printable(st.Problem, false)
	there := section("Agents", agentLines(st.Agents, st.At)) + section("On its board", noteLines(st.Notes, st.Agents, st.At))
	var needs []string
	for _, a := range st.Attention {
		needs = append(needs, needLines("", a)...)
	}
	if len(st.Tasks) == 0 {
		_, err := fmt.Fprintf(d.stdout, "Problem %s has no tasks yet.\n%s%s%s", problem, summaryLines(st.Summary, st.At), there, section("Needs a person", needs))
		return err
	}
	var counts []string
	for _, s := range desk.States {
		if n := st.Counts[s]; n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", n, stateWords[s]))
		}
	}
	need := ""
	switch st.NeedYou {
	case 0:
	case 1:
		need = " 1 needs a person."
	default:
		need = fmt.Sprintf(" %d need a person.", st.NeedYou)
	}
	spent, untold := "", ""
	if n := st.Untold; n > 0 {
		untold = fmt.Sprintf(", and %d %s", n, plural(n, "piece of work didn't say what it took", "pieces of work didn't say what they took"))
	}
	switch {
	case st.BudgetPer != "":
		spent = fmt.Sprintf(" %s of %s tokens spent in the last %s, %s in all%s.", count(st.BudgetSpent), count(st.Budget), budgetSpan(st), count(st.Tokens), untold)
	case st.BudgetCounts == problems.CountsOwner:
		spent = fmt.Sprintf(" %s of %s tokens spent by the owner's side, %s in all%s.", count(st.BudgetSpent), count(st.Budget), count(st.Tokens), untold)
	case st.Budget > 0:
		spent = fmt.Sprintf(" %s of %s tokens spent%s.", count(st.Tokens), count(st.Budget), untold)
	case st.Tokens > 0:
		spent = fmt.Sprintf(" %s tokens spent%s.", count(st.Tokens), untold)
	}
	_, _ = fmt.Fprintf(d.stdout, "Problem %s (%s): %s.%s%s\n", problem, printable(st.Title, false), strings.Join(counts, ", "), need, spent)
	for _, line := range nonEmpty(budgetLine(st), branchLine(st), forecastLine(st.Forecast)) {
		_, _ = fmt.Fprintln(d.stdout, line)
	}
	_, _ = fmt.Fprintln(d.stdout, summaryLines(st.Summary, st.At))
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	epicHead := ""
	if len(st.Epics) > 0 {
		epicHead = "EPIC\t"
	}
	_, _ = fmt.Fprintln(tw, "STATE\tTASK\t"+epicHead+"AREA\tHOLDER\tATTEMPTS\tTOKENS\tTITLE")
	var doing, failed, rejected, tests, parts []string
	for _, ts := range st.Tasks {
		task, holder := printable(ts.Task, false), "-"
		h, what := ts.Holder, ""
		if h == nil {
			h, what = ts.Writing, "writes its tests, "
		}
		if h != nil {
			holder = printable(h.Holder, false) + " (" + printable(h.Seat, false) + ")"
			who := printable(h.Holder, false) + " (" + printable(strings.Join(nonEmpty(h.Seat, h.Model), ", "), false) + ")"
			doing = append(doing, fmt.Sprintf("  %s  %s, for %s: %s%s", task, who, held(st.At.Sub(h.Since)), what,
				cmpOr(printable(h.Doing, false), "no word yet")))
		}
		tokens := "-"
		if ts.Tokens > 0 {
			tokens = count(ts.Tokens)
		}
		epic := ""
		if len(st.Epics) > 0 {
			epic = cmpOr(printable(ts.Epic, false), "-") + "\t"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s%s\t%s\t%d\t%s\t%s\n", printable(ts.State, false), task, epic, cmpOr(printable(ts.Area, false), "-"),
			holder, len(ts.Attempts), tokens, printable(ts.Title, false))
		failed = append(failed, failedLines(ts)...)
		rejected = append(rejected, turnedDownLines(ts)...)
		for _, a := range ts.Attention {
			switch a.Turn {
			case desk.TurnWriter:
				tests = append(tests, needLines(task, a)...)
			case desk.TurnJudge:
				parts = append(parts, needLines(task, a)...)
			default:
				needs = append(needs, needLines(task, a)...)
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	doing = append(doing, checkerLines(desk.ChecksOf(st.Checking, st.Checks), st.At)...)
	_, err := fmt.Fprint(d.stdout, section("Epics", epicLines(st))+section("Too big for one change, so made in parts", partLines(st.Tasks))+section("Doing now", doing)+there+
		section("Your hand-ins that failed their check", failed)+
		section("Passed their check, and don't count any more", rejected)+
		section("Waits for an agent to write its tests", tests)+
		section("Waits for an agent to judge its parts", parts)+
		section("To be made in these parts, if somebody says yes", proposedLines(st.Tasks))+
		section("Not to be made in these parts, by the agent that judged them", refusedLines(st.Tasks))+
		section("Needs a person", needs))
	return err
}

// epicLines say how far each of a problem's epics is, and which of its tasks aren't on
// the desk: ones that nobody has published yet, or whose name is wrong. An item that is
// made in parts counts by those, and what is off the board doesn't count.
func epicLines(st desk.Status) []string {
	on := map[string]bool{}
	all, done := map[string]int{}, map[string]int{}
	for _, ts := range st.Tasks {
		on[ts.Task] = true
		if ts.State == desk.StateClosed || len(ts.Parts) > 0 {
			continue
		}
		all[ts.Epic]++
		if ts.State == desk.StateMerged || ts.State == desk.StateVerified {
			done[ts.Epic]++
		}
	}
	var out []string
	for _, e := range st.Epics {
		line := fmt.Sprintf("  %s  %s: %d of %d done or verified", printable(e.Name, false), printable(e.Title, false), done[e.Name], all[e.Name])
		var missing []string
		for _, t := range e.Tasks {
			if !on[t] {
				missing = append(missing, printable(t, false))
			}
		}
		if len(missing) > 0 {
			line += ". Not on the desk: " + strings.Join(missing, ", ")
		}
		out = append(out, line)
	}
	return out
}

// proposedLines are the parts that whoever was to write the tests of an item would make
// it in, with all that each asks for, while that waits for somebody's yes.
func proposedLines(tasks []desk.TaskStatus) []string {
	var out []string
	for _, ts := range tasks {
		if ts.Split == nil || ts.Split.Agreed != nil || ts.Split.Refused != nil {
			continue
		}
		out = append(out, fmt.Sprintf("  %s  %s", printable(ts.Task, false), printable(ts.Title, false)))
		for i, p := range ts.Split.Parts {
			out = append(out, partTitle(i, p), "         "+strings.ReplaceAll(strings.TrimSpace(printable(p.Wants, true)), "\n", "\n         "))
		}
	}
	return out
}

// refusedLines are the parts that an agent would have made an item in and another one said
// no to, with its reason, until somebody names others or has written the item's tests.
func refusedLines(tasks []desk.TaskStatus) []string {
	var out []string
	for _, ts := range tasks {
		if ts.Split == nil || ts.Split.Refused == nil {
			continue
		}
		no := ts.Split.Refused
		out = append(out, fmt.Sprintf("  %s  %s", printable(ts.Task, false), printable(ts.Title, false)))
		for i, p := range ts.Split.Parts {
			out = append(out, partTitle(i, p))
		}
		out = append(out, fmt.Sprintf("      No, says %s (%s): %s", printable(no.Holder, false), printable(strings.Join(nonEmpty(no.Seat, no.Model), ", "), false),
			strings.ReplaceAll(strings.TrimSpace(printable(no.Says, true)), "\n", "\n      ")))
	}
	return out
}

// partTitle is the line of one of the parts that somebody would make an item in.
func partTitle(i int, p problems.Part) string {
	after := ""
	if len(p.After) > 0 {
		var ns []string
		for _, n := range p.After {
			ns = append(ns, strconv.Itoa(n))
		}
		after = " (after " + listed(ns) + ")"
	}
	return fmt.Sprintf("      %d. %s%s", i+1, printable(p.Title, false), after)
}

// partLines say of each item that is made in parts, and isn't done yet, where those
// stand and which wait for others.
func partLines(tasks []desk.TaskStatus) []string {
	byID := map[string]desk.TaskStatus{}
	for _, ts := range tasks {
		byID[ts.Task] = ts
	}
	var out []string
	for _, ts := range tasks {
		if ts.State != desk.StateInParts {
			continue
		}
		out = append(out, fmt.Sprintf("  %s  %s", printable(ts.Task, false), printable(ts.Title, false)))
		for _, id := range ts.Parts {
			part := byID[id]
			is := stateWord(part.State)
			if len(part.WaitsFor) > 0 {
				is = "waits for " + printable(listed(part.WaitsFor), false)
			}
			out = append(out, fmt.Sprintf("      %s: %s", printable(id, false), is))
		}
	}
	return out
}

// listed names some things in a sentence: a, b and c.
func listed(names []string) string {
	if n := len(names); n > 1 {
		return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
	}
	return strings.Join(names, "")
}

// section is a part of the list of tasks below its title, or "" if it has no
// lines.
func section(title string, lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return "\n" + title + ":\n" + strings.Join(lines, "\n") + "\n"
}

// slowRun is how long the checker is on one run before a terminal says that
// it may have stopped: a run seldom takes more than a minute or two.
const slowRun = 10 * time.Minute

// checkerLines say what the checker is on at now, as the lines on who holds
// a task do.
func checkerLines(on []desk.Checking, now time.Time) []string {
	var out []string
	for _, c := range on {
		out = append(out, checkerLine(c, now))
	}
	return out
}

func checkerLine(c desk.Checking, now time.Time) string {
	what := "a hand-in"
	if c.For == desk.ForCard {
		what = "its card"
	}
	if c.Steps > 0 {
		what += fmt.Sprintf(", run %d of %d", c.Step, c.Steps)
	}
	if still := now.Sub(c.At); still >= slowRun {
		what += fmt.Sprintf(". It got no further for %s, so it may have stopped", held(still))
	}
	return fmt.Sprintf("  %s  the checker, for %s: %s", printable(c.Task, false), held(now.Sub(c.Since)), what)
}

// summaryLines are the lines of a problem's newest summary, with who
// wrote it and how long before at, or none if it has none.
func summaryLines(s *desk.Summary, at time.Time) string {
	if s == nil {
		return ""
	}
	who := printable(strings.Join(nonEmpty(s.Agent, s.Model), ", "), false)
	text := strings.ReplaceAll(printable(s.Text, true), "\n", "\n  ")
	return fmt.Sprintf("Summary by %s, %s ago:\n  %s\n", who, held(at.Sub(s.At)), text)
}

// failedLines say which of the reader's hand-ins on a task's locked spec
// failed their check, and on what, while the task is still to be done. The
// desk shows a failing verdict only to whoever made the hand-in.
func failedLines(ts desk.TaskStatus) []string {
	switch ts.State {
	case desk.StateVerified, desk.StateMerged, desk.StateClosed:
		return nil
	}
	var out []string
	for _, a := range ts.Attempts {
		if a.Verdict != "fail" || a.SpecHash != ts.SpecHash {
			continue
		}
		out = append(out, "  "+printable(ts.Task, false)+"  "+printable(a.Patch, false))
		for _, f := range a.Failed {
			out = append(out, "      "+strings.ReplaceAll(printable(f.String(), true), "\n", "\n        "))
		}
	}
	return out
}

// needLines say why a task needs somebody, or the whole problem when task is
// empty, what would fix it, and where to start reading what waits for a merge.
func needLines(task string, a desk.Attention) []string {
	why := printable(a.Reason, false) + ": " + printable(a.Detail, false)
	if task != "" {
		why = task + "  " + why
	}
	out := []string{"  " + why}
	if a.Fix != "" {
		out = append(out, "      "+printable(a.Fix, false))
	}
	for i, p := range a.ReadFirst {
		if i == maxToRead {
			out = append(out, fmt.Sprintf("        and %d more, which -json shows", len(a.ReadFirst)-i))
			break
		}
		out = append(out, "        "+printable(p.Where()+"  "+p.Why, false))
	}
	return out
}

// maxToRead is how many places in a pull request the list of tasks shows. The
// pull request's diff and the verdict have the rest.
const maxToRead = 5

// budgetSpan is how far back a budget counts that renews.
func budgetSpan(st desk.Status) string {
	_, span := problems.BudgetSpan(st.BudgetPer)
	return cmpOr(span, printable(st.BudgetPer, false))
}

// budgetLine says that a budget that renews is spent for now, and until when.
func budgetLine(st desk.Status) string {
	if st.BudgetPer == "" || st.BudgetSpent < st.Budget {
		return ""
	}
	until := ""
	if !st.BudgetFreeAt.IsZero() {
		until = " until " + clockTime(st.BudgetFreeAt)
	}
	return "The budget is spent for now, so the desk gives out no new work" + until + "."
}

// forecastLine says what the forecast says, if there are tasks left.
func forecastLine(f desk.Forecast) string {
	switch {
	case f.Left == 0:
		return ""
	case f.Need >= f.Left:
		return fmt.Sprintf("Forecast: %s left, too few to forecast.", tasksWord(f.Left))
	case f.Need > 0:
		return fmt.Sprintf("Forecast: %s left; a forecast comes once %d more %s done.", tasksWord(f.Left), f.Need, plural(f.Need, "is", "are"))
	}
	var parts []string
	if f.TokensHigh > 0 {
		parts = append(parts, fmt.Sprintf("%s to %s tokens", count(f.TokensLow), count(f.TokensHigh)))
	}
	if !f.FinishHigh.IsZero() {
		parts = append(parts, fmt.Sprintf("done between %s and %s", localTime(f.FinishLow), localTime(f.FinishHigh)))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Forecast: %s left; the done tasks don't say their tokens or when they were done.", tasksWord(f.Left))
	}
	return fmt.Sprintf("Forecast: %s left, %s, from %d done.", tasksWord(f.Left), strings.Join(parts, ", "), f.Done)
}

func tasksWord(n int) string { return fmt.Sprintf("%d %s", n, plural(n, "task", "tasks")) }

// count writes a number of tokens with a comma between each three digits.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// held says how long a lease has been held, to the minute.
func held(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	return strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
