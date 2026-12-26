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

// closeTask takes a task off the desk, as the problem's owner whose token it
// takes, or with -open puts a closed one back. It shows which one it is and
// what becomes of the work on it, and asks first.
func (d *deskCLI) closeTask(args []string) error {
	set, cfgFlag := d.flags("close")
	problem := set.String("problem", "", "the problem")
	task := set.String("task", "", "the task")
	open := set.Bool("open", false, "open the closed task again instead")
	yes := set.Bool("yes", false, "go ahead without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *task == "":
		return errors.New("-task is required")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("close", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var st desk.Status
	if err := d.callAs(ctx, endpoint, token, desk.ToolStatus, desk.ProblemIn{Problem: *problem}, &st); err != nil {
		return err
	}
	i := slices.IndexFunc(st.Tasks, func(ts desk.TaskStatus) bool { return ts.Task == *task })
	if i < 0 {
		return fmt.Errorf("problem %s has no task %s", printable(st.Problem, false), printable(*task, false))
	}
	ts, name := st.Tasks[i], printable(*task, false)
	verb, did := "Close", "Closed"
	if *open {
		verb, did = "Open", "Opened"
	}
	if *open == (ts.State == desk.StateClosed) { // or there is nothing to ask
		_, _ = fmt.Fprintf(d.stderr, "%s task %s of problem %s as %s:\n  %s\n", verb, name, printable(st.Problem, false), printable(person, false),
			printable(ts.Title, false))
		if ts.Wants != "" {
			_, _ = fmt.Fprintf(d.stderr, "\n  %s\n", strings.ReplaceAll(printable(ts.Wants, true), "\n", "\n  "))
		}
		if !*open {
			_, _ = fmt.Fprint(d.stderr, lost(st, ts))
		}
		if parts := partsToo(st, ts, *open); len(parts) > 0 {
			_, _ = fmt.Fprintf(d.stderr, "\n  It is made in parts, and these go with it:\n%s\n", strings.Join(parts, "\n"))
		}
		if !*yes {
			ok, err := d.ask(verb + " it? [y/N] ")
			if err != nil {
				return err
			}
			if !ok {
				_, err := fmt.Fprintln(d.stdout, did+" nothing.")
				return err
			}
		}
	}

	var out desk.Closed
	if err := d.callAs(ctx, endpoint, token, desk.ToolClose, desk.CloseIn{Problem: *problem, Task: *task, Open: *open}, &out); err != nil {
		return err
	}
	switch {
	case *asJSON:
		err = d.printJSON(out)
	case !out.Changed:
		_, err = fmt.Fprintf(d.stdout, "Task %s is %s already.\n", name, printable(out.Status, false))
	default:
		and, next := "", "Nobody gets it any more. To open it again, use -open."
		if *open {
			next = "It goes on from where it stood."
		}
		if n := len(out.Parts); n > 0 {
			and = fmt.Sprintf(", and with it %s", printable(listed(out.Parts), false))
			next = strings.NewReplacer("gets it", "gets them", "open it", "open them", "It goes", "They go", "it stood", "they stood").Replace(next)
		}
		_, err = fmt.Fprintf(d.stdout, "%s task %s%s. %s\n", did, name, and, next)
	}
	return err
}

// partsToo are the lines for the parts of a task that the desk closes with it, or opens:
// where each stands, and who has to stop.
func partsToo(st desk.Status, ts desk.TaskStatus, open bool) []string {
	of := map[string]string{}
	for _, t := range st.Tasks {
		of[t.Task] = t.PartOf
	}
	var out []string
	for _, t := range st.Tasks {
		up := t.PartOf
		for up != "" && up != ts.Task {
			up = of[up]
		}
		onMain := t.State == desk.StateMerged && len(t.Parts) == 0 && (st.Branch == "" || t.Released != nil)
		if up == "" || onMain || open != (t.State == desk.StateClosed) {
			continue
		}
		line := fmt.Sprintf("    %s  %s: %s", printable(t.Task, false), printable(t.Title, false), stateWord(t.State))
		if h := t.Holder; h != nil {
			line += fmt.Sprintf(". %s works on it, and has to stop", madeBy(desk.Attempt{Holder: h.Holder, Seat: h.Seat, Model: h.Model}))
		}
		out = append(out, line)
	}
	return out
}

// lost says what becomes of the work on a task that its problem's owner closes:
// who has to stop, whether anything leaves the problem's branch, and which pull
// requests are theirs to close.
func lost(st desk.Status, ts desk.TaskStatus) string {
	var out strings.Builder
	line := func(f string, args ...any) { _, _ = fmt.Fprintf(&out, "\n"+f+"\n", args...) }
	if h := ts.Holder; h != nil {
		line("%s works on it, and has to stop.", madeBy(desk.Attempt{Holder: h.Holder, Seat: h.Seat, Model: h.Model}))
	}
	if ts.State == desk.StateMerged {
		line("Its work is on %s, and comes off when that is built next.", printable(st.Branch, false))
	}
	var pulls []string
	for _, a := range ts.Attempts {
		if p := printable(a.Patch, false); p != "" && !slices.Contains(pulls, p) {
			pulls = append(pulls, p)
		}
	}
	if len(pulls) > 0 {
		line("The desk doesn't close pull requests, so %s yours to close: %s", plural(len(pulls), "this one is", "these are"), strings.Join(pulls, ", "))
	}
	return out.String()
}
