package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// stateWords say each of a task's states in a count.
var stateWords = map[string]string{
	desk.StateNoLock:   "waiting for a lock",
	desk.StateOpen:     "open",
	desk.StateLeased:   "leased",
	desk.StateChecking: "being checked",
	desk.StateVerified: "verified",
	desk.StateMerged:   "merged",
	desk.StateClosed:   "closed",
}

// tasks prints a problem's status feed: each task's state on the map, who
// holds it and what they're doing, how many attempts it has had, and what
// needs a person. It works with the agent's token or as a guest.
func (d *deskCLI) tasks(args []string) error {
	set, cfgFlag := d.flags("tasks")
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var st desk.Status
	if err := d.callDesk(ctx, path, *guest, desk.ToolStatus, desk.ProblemIn{Problem: *problem}, &st); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(st)
	}
	return d.printStatus(st)
}

func (d *deskCLI) printStatus(st desk.Status) error {
	problem := printable(st.Problem, false)
	if len(st.Tasks) == 0 {
		_, err := fmt.Fprintf(d.stdout, "Problem %s has no tasks yet.\n", problem)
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
	_, _ = fmt.Fprintf(d.stdout, "Problem %s (%s): %s.%s\n\n", problem, printable(st.Title, false), strings.Join(counts, ", "), need)
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATE\tTASK\tAREA\tHOLDER\tATTEMPTS\tTITLE")
	var doing, needs []string
	for _, ts := range st.Tasks {
		task, holder := printable(ts.Task, false), "-"
		if h := ts.Holder; h != nil {
			holder = printable(h.Holder, false) + " (" + printable(h.Seat, false) + ")"
			who := printable(h.Holder, false) + " (" + printable(strings.Join(nonEmpty(h.Seat, h.Model), ", "), false) + ")"
			doing = append(doing, fmt.Sprintf("  %s  %s, for %s: %s", task, who, held(st.At.Sub(h.Since)),
				cmpOr(printable(h.Doing, false), "no word yet")))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", printable(ts.State, false), task, cmpOr(printable(ts.Area, false), "-"),
			holder, len(ts.Attempts), printable(ts.Title, false))
		for _, a := range ts.Attention {
			needs = append(needs, fmt.Sprintf("  %s  %s: %s", task, printable(a.Reason, false), printable(a.Detail, false)))
			if a.Fix != "" {
				needs = append(needs, "      "+printable(a.Fix, false))
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(doing) > 0 {
		_, _ = fmt.Fprintf(d.stdout, "\nDoing now:\n%s\n", strings.Join(doing, "\n"))
	}
	if len(needs) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(d.stdout, "\nNeeds a person:\n%s\n", strings.Join(needs, "\n"))
	return err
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
