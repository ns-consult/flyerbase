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

// admit is the yes of a problem's owner to members' changes on the branch that the
// problem's work collects on. It shows each and what is known against it, and asks
// first. There is no way to name all of them: each is somebody's code that others will run.
func (d *deskCLI) admit(args []string) error {
	set, cfgFlag := d.flags("admit")
	problem := set.String("problem", "", "the problem")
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
	case len(tasks) == 0:
		return fmt.Errorf("name the tasks whose changes you looked at: flyerbase desk changes -problem %s shows those that wait for you", printable(*problem, false))
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("admit", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var is desk.Changes
	if err := d.callAs(ctx, endpoint, token, desk.ToolChanges, desk.ProblemIn{Problem: *problem}, &is); err != nil {
		return err
	}
	name, branch := printable(is.Problem, false), printable(is.Branch, false)
	var picked []desk.Change
	for i, task := range tasks {
		n := slices.IndexFunc(is.Waiting, func(c desk.Change) bool { return c.Task == task })
		switch {
		case n < 0:
			return fmt.Errorf("no change for task %s waits for a yes on problem %s", printable(task, false), name)
		case !is.CanAdmit:
			return fmt.Errorf("only the owner of problem %s lets changes that wait on %s, and this token is for somebody else", name, branch)
		case !slices.Contains(tasks[:i], task):
			picked = append(picked, is.Waiting[n])
		}
	}
	them := plural(len(picked), "it", "them")
	_, _ = fmt.Fprintf(d.stderr, "Let %s of problem %s on %s, as %s. Everybody's agents then start from %s and run %s:\n",
		changesWord(len(picked)), name, branch, printable(person, false), them, them)
	in := desk.AdmitIn{Problem: *problem}
	for _, c := range picked {
		in.Changes = append(in.Changes, desk.Seen{Handin: c.Handin, View: c.View})
		_, _ = fmt.Fprintln(d.stderr, "\n"+strings.Join(changeLines(c, branch, is.GetsRead, is.At), "\n"))
	}
	if !*yes {
		ok, err := d.ask(fmt.Sprintf("\nHave you read %s, and does %s go on %s? [y/N] ", them, plural(len(picked), "it", "each"), branch))
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, "Let nothing on.")
			return err
		}
	}
	var out desk.Admissions
	if err := d.callAs(ctx, endpoint, token, desk.ToolAdmit, in, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	var done []string
	for _, c := range out.Changes {
		done = append(done, printable(c.Task, false))
	}
	_, err = fmt.Fprintf(d.stdout, "Let on: %s. %s on %s once the repository's own checks pass with %s.\n", strings.Join(done, ", "),
		plural(len(done), "It goes", "They go"), branch, plural(len(done), "it", "them"))
	return err
}
