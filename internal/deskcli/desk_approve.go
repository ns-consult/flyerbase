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

// approve is the yes of a problem's owner to a release with some of what passed, or
// with -take-back takes it back: it shows what each change does and what is known
// against it, and asks first. A job in the repository takes what is approved to the
// main branch.
func (d *deskCLI) approve(args []string) error {
	set, cfgFlag := d.flags("approve")
	problem := set.String("problem", "", "the problem")
	all := set.Bool("all", false, "every change that waits for it, or with -take-back every approved one")
	back := set.Bool("take-back", false, "take your approval back instead")
	yes := set.Bool("yes", false, "go ahead without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := set.Parse(args); err != nil {
		return err
	}
	tasks := set.Args()
	switch {
	case *problem == "":
		return errors.New("-problem is required")
	case *all && len(tasks) > 0:
		return errors.New("name the tasks, or pass -all for every one, but not both")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("approve", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var is desk.Changes
	if err := d.callAs(ctx, endpoint, token, desk.ToolChanges, desk.ProblemIn{Problem: *problem}, &is); err != nil {
		return err
	}
	picked, already, err := toApprove(is, tasks, *all, *back)
	if err != nil {
		return err
	}
	name := printable(is.Problem, false)
	if len(picked) == 0 {
		switch {
		case *asJSON:
			return d.printJSON(desk.Approvals{Problem: is.Problem, Changes: []desk.Approval{}})
		case len(already) > 0 && *back:
			_, err = fmt.Fprintf(d.stdout, "Not approved anyway: %s.\n", strings.Join(already, ", "))
		case len(already) > 0:
			_, err = fmt.Fprintf(d.stdout, "Approved already: %s.\n", strings.Join(already, ", "))
		case *back:
			_, err = fmt.Fprintf(d.stdout, "Nothing to take back: no change of problem %s is approved.\n", name)
		default:
			_, err = fmt.Fprintf(d.stdout, "Nothing to approve: no change of problem %s waits for that.\n", name)
		}
		return err
	}

	asks, no := "Approve %s of problem %s for the main branch, as %s:\n", "Approved nothing."
	question := "\nApprove " + plural(len(picked), "it", "them") + "? [y/N] "
	if *back {
		asks, no = "Take back your approval of %s of problem %s, as %s:\n", "Took nothing back."
		question = "Take " + plural(len(picked), "it", "them") + " back? [y/N] "
	}
	_, _ = fmt.Fprintf(d.stderr, asks, changesWord(len(picked)), name, printable(person, false))
	seen := make([]desk.Seen, 0, len(picked))
	for _, c := range picked {
		seen = append(seen, desk.Seen{Handin: c.Handin, View: c.View})
		if *back {
			_, _ = fmt.Fprintf(d.stderr, "  %s  %s\n", printable(c.Task, false), printable(c.Title, false))
			continue
		}
		_, _ = fmt.Fprintln(d.stderr, "\n"+strings.Join(changeLines(c, printable(is.Branch, false), is.GetsRead, is.At), "\n"))
	}
	if !*yes {
		ok, err := d.ask(question)
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, no)
			return err
		}
	}

	var out desk.Approvals
	if err := d.callAs(ctx, endpoint, token, desk.ToolApprove, desk.ApproveIn{Problem: *problem, Changes: seen, TakeBack: *back}, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	_, err = fmt.Fprint(d.stdout, approvedLines(out))
	return err
}

// toApprove picks the changes of the tasks that a person names, or all of them, of
// those that aren't approved yet, or with back of those that are, and says which of
// the named ones were so already. It refuses here what the desk would refuse, before
// anything is asked or sent.
func toApprove(is desk.Changes, tasks []string, all, back bool) (picked []desk.Change, already []string, err error) {
	problem, branch := printable(is.Problem, false), printable(is.Branch, false)
	switch {
	case branch == "":
		return nil, nil, fmt.Errorf("problem %s names no branch for its finished work, so each change goes to the main branch when a person merges its pull request", problem)
	case back:
	case !is.Releases:
		how := ""
		if is.Request != "" {
			how = fmt.Sprintf(" To release what is on %s, open this pull request, or merge it if it is open: %s", branch, printable(is.Request, false))
		}
		return nil, nil, fmt.Errorf("nothing in the repository takes what you approve on problem %s to the main branch: the job that keeps %s up to date isn't told to.%s", problem, branch, how)
	case !is.CanApprove:
		return nil, nil, fmt.Errorf("only the owner of problem %s approves its releases, and this token is for somebody else", problem)
	}
	var waits []desk.Change
	var lines []string
	for _, c := range is.Changes {
		if (c.Approved != nil) == back {
			waits, lines = append(waits, c), append(lines, "  "+printable(c.Task, false)+"  "+printable(c.Title, false))
		}
	}
	switch {
	case all || len(tasks)+len(waits) == 0:
		return waits, nil, nil
	case len(tasks) == 0:
		return nil, nil, fmt.Errorf("name the tasks whose changes you mean, or pass -all for every one:\n%s", strings.Join(lines, "\n"))
	}
	for _, task := range tasks {
		if !slices.ContainsFunc(is.Changes, func(c desk.Change) bool { return c.Task == task }) {
			return nil, nil, fmt.Errorf("no change for task %s waits for a release on problem %s", printable(task, false), problem)
		}
	}
	for _, c := range is.Changes {
		switch {
		case !slices.Contains(tasks, c.Task):
		case (c.Approved != nil) != back:
			already = append(already, printable(c.Task, false))
		default:
			picked = append(picked, c)
		}
	}
	for _, c := range picked {
		var without []string
		for _, w := range waits {
			if !back && slices.Contains(c.Needs, w.Task) && !slices.Contains(tasks, w.Task) {
				without = append(without, printable(w.Task, false))
			}
		}
		if len(without) > 0 {
			return nil, nil, fmt.Errorf("the change for task %s doesn't merge without %s, which you haven't approved: name %s too, or neither", printable(c.Task, false),
				strings.Join(without, " and "), plural(len(without), "that one", "those"))
		}
	}
	return picked, already, nil
}

// approvedLines say what becomes of the changes that a person has approved now, or
// taken their approval of back, and of those that wait because of it.
func approvedLines(out desk.Approvals) string {
	var goes, back []string
	waits := ""
	for _, a := range out.Changes {
		task := printable(a.Task, false)
		switch {
		case a.Approved == nil:
			back = append(back, task)
		case len(a.Waits) > 0:
			waits += fmt.Sprintf("Approved, but waiting: %s. It doesn't merge without %s, which %s go out yet.\n", task, printable(strings.Join(a.Waits, " and "), false),
				plural(len(a.Waits), "doesn't", "don't"))
		default:
			goes = append(goes, task)
		}
	}
	says := ""
	if n := len(goes); n > 0 {
		says += fmt.Sprintf("Approved: %s. %s\n", strings.Join(goes, ", "),
			plural(n, "It goes to the main branch by itself, once the repository's own checks pass with it.",
				"They go to the main branch by themselves, once the repository's own checks pass with exactly these."))
	}
	if n := len(back); n > 0 {
		says += fmt.Sprintf("Taken back: %s. %s off the main branch until you approve %s again, unless a release has just taken %s.\n", strings.Join(back, ", "),
			plural(n, "It stays", "They stay"), plural(n, "it", "them"), plural(n, "it", "them"))
	}
	return says + waits
}
