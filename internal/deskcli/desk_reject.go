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

// reject turns down a hand-in that passed its check, as the person who
// reviewed its pull request: it shows which one and asks first.
func (d *deskCLI) reject(args []string) error {
	set, cfgFlag := d.flags("reject")
	problem := set.String("problem", "", "the problem")
	task := set.String("task", "", "the task")
	handin := set.String("handin", "", "which of the task's hand-ins, when several have passed")
	why := set.String("why", "", "what is wrong with it; whoever takes the task next reads this")
	yes := set.Bool("yes", false, "turn it down without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	reason := strings.TrimSpace(*why)
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *task == "":
		return errors.New("-task is required")
	case reason == "":
		return errors.New("say what is wrong with it, with -why: whoever takes the task next reads it")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("reject", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var st desk.Status
	if err := d.callAs(ctx, endpoint, token, desk.ToolStatus, desk.ProblemIn{Problem: *problem}, &st); err != nil {
		return err
	}
	ts, waiting, err := waitingHandins(st, *task)
	if err != nil {
		return err
	}
	a, err := pickHandin(waiting, *handin, *task)
	if err != nil {
		return err
	}

	name := printable(ts.Task, false)
	_, _ = fmt.Fprintf(d.stderr, "Turn down the hand-in of task %s of problem %s (%s) as %s:\n  %s, by %s\n  Why: %s\n",
		name, printable(st.Problem, false), printable(ts.Title, false), printable(person, false), printable(a.Patch, false), madeBy(a),
		strings.ReplaceAll(printable(reason, true), "\n", "\n  "))
	if !*yes {
		ok, err := d.ask("Turn it down? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, "Turned down nothing.")
			return err
		}
	}

	var out desk.TurnedDown
	if err := d.callAs(ctx, endpoint, token, desk.ToolReject, desk.RejectIn{Problem: *problem, Handin: a.Handin, Reason: reason}, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	_, err = fmt.Fprintf(d.stdout, "Turned down. %s\n", afterNo(ts, a, len(waiting)-1, printable(st.Branch, false), printable(out.Patch, false)))
	return err
}

// afterNo says what becomes of a task once its hand-in a is turned down, of
// more hand-ins that passed besides, and of its pull request. The problem's
// work collects on branch, or on the main one when that is empty.
func afterNo(ts desk.TaskStatus, a desk.Attempt, more int, branch, pull string) string {
	next, name := "", printable(ts.Task, false)
	switch {
	case a.Rejected != nil:
		next = fmt.Sprintf("Task %s was back with the agents already. The next one reads why, instead of starting from it.", name)
	case more > 0 && branch != "":
		next = fmt.Sprintf("Task %s has %d more %s that passed, so it goes on %s next.", name, more, plural(more, "hand-in", "hand-ins"), branch)
	case more > 0:
		next = fmt.Sprintf("Task %s has %d more %s that passed, so it still waits for a merge.", name, more, plural(more, "hand-in", "hand-ins"))
	case ts.State == desk.StateMerged:
		next = fmt.Sprintf("Task %s goes back to the agents once %s is built again without this change, and the next one reads why.", name, branch)
	default:
		next = fmt.Sprintf("Task %s goes back to the agents, and the next one reads why.", name)
	}
	if branch != "" {
		return next + "\nThe desk doesn't close pull requests, so close this one: " + pull
	}
	return next + "\nThe desk doesn't close pull requests, and merging this one would still finish the task, so close it: " + pull
}

// waitingHandins finds a task in a problem's status, and its hand-ins that
// have passed and wait for a person to merge or release them, or to turn them
// down. If its next try starts from one that no longer fits in, it is that one
// instead.
func waitingHandins(st desk.Status, task string) (desk.TaskStatus, []desk.Attempt, error) {
	for _, ts := range st.Tasks {
		if ts.Task != task {
			continue
		}
		var waiting []desk.Attempt
		for _, a := range ts.Attempts {
			waits := ts.State == desk.StateVerified || ts.State == desk.StateMerged && st.Branch != "" && ts.Released == nil
			counts := waits && a.Verified && a.Rejected == nil && a.SpecHash == ts.SpecHash
			if counts || ts.StartsFrom != "" && a.Handin == ts.StartsFrom {
				waiting = append(waiting, a)
			}
		}
		if len(waiting) == 0 {
			fix := ""
			if ts.State == desk.StateMerged {
				fix = "; to take merged work back, revert its pull request, and the checker puts the task back"
			}
			return ts, nil, fmt.Errorf("task %s is %s, so no hand-in of it waits for a merge%s", printable(task, false),
				cmpOr(stateWords[ts.State], printable(ts.State, false)), fix)
		}
		return ts, waiting, nil
	}
	return desk.TaskStatus{}, nil, fmt.Errorf("problem %s has no task %s", printable(st.Problem, false), printable(task, false))
}

// pickHandin is the one of a task's waiting hand-ins that id names, or the
// only one.
func pickHandin(waiting []desk.Attempt, id, task string) (desk.Attempt, error) {
	if id == "" && len(waiting) == 1 {
		return waiting[0], nil
	}
	var lines []string
	for _, a := range waiting {
		if id != "" && a.Handin == id {
			return a, nil
		}
		lines = append(lines, fmt.Sprintf("  %s  %s, by %s", printable(a.Handin, false), printable(a.Patch, false), madeBy(a)))
	}
	what := "say which one with -handin"
	if id != "" {
		what = "none of them is " + printable(id, false)
	}
	return desk.Attempt{}, fmt.Errorf("%d %s of task %s passed, and %s:\n%s", len(waiting), plural(len(waiting), "hand-in", "hand-ins"),
		printable(task, false), what, strings.Join(lines, "\n"))
}

// madeBy says who made an attempt.
func madeBy(a desk.Attempt) string {
	return printable(a.Holder, false) + " (" + printable(strings.Join(nonEmpty(a.Seat, a.Model), ", "), false) + ")"
}

// turnedDownLines say which hand-ins on a task's locked spec, or on one that this
// adds tests to, people or two agents turned down after they had passed, or were
// merged and reverted, or stopped merging, or broke something on the problem's
// branch, and why, until the task is done.
func turnedDownLines(ts desk.TaskStatus) []string {
	if ts.State == desk.StateMerged || ts.State == desk.StateClosed {
		return nil
	}
	var out []string
	for _, a := range ts.Attempts {
		if r := a.Rejected; r != nil && (a.SpecHash == ts.SpecHash || slices.Contains(ts.AddsTo, a.SpecHash)) {
			who := r.By
			switch {
			case r.Opinion != "":
				who = "two agents"
			case r.TakenBack:
				who = "taken back by whoever made it"
			case r.Commit != "":
				who = "reverted in " + r.Commit[:min(len(r.Commit), 12)]
			case (r.ConflictsWith != "" || len(r.Broke) > 0) && a.Handin != ts.StartsFrom:
				continue // something came of it since
			case r.ConflictsWith != "":
				who = "stopped merging"
			case len(r.Broke) > 0:
				who = "broke " + strings.Join(r.Broke, ", ")
			}
			out = append(out, "  "+printable(ts.Task, false)+"  "+printable(a.Patch, false),
				"      "+printable(who, false)+": "+strings.ReplaceAll(printable(r.Reason, true), "\n", "\n        "))
		}
	}
	return out
}
