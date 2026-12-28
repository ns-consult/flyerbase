package deskcli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// open opens the problem that a repository's problem file describes, or
// brings it up to date with the file, as the person whose token it takes:
// it shows what that does and asks first.
func (d *deskCLI) open(args []string) error {
	set, cfgFlag := d.flags("open")
	problem := set.String("problem", "", "the problem")
	repo := set.String("repo", ".", "the repository that has the problem's file")
	yes := set.Bool("yes", false, "go ahead without asking")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin")
	deskURL := set.String("desk", "", "the desk (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	p, file, err := problems.LoadProblem(*repo, *problem)
	if err != nil {
		return err
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("open", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(check bool) (o desk.Opened, err error) {
		return o, d.callAs(ctx, endpoint, token, desk.ToolOpen, desk.OpenIn{File: string(file), Check: check}, &o)
	}

	o, err := call(true)
	if err != nil {
		return err
	}
	if o.New || len(o.Changed) > 0 {
		if err := d.showOpening(o, p.Spec, person, endpoint); err != nil {
			return err
		}
		if !*yes {
			ok, err := d.ask("Go ahead? [y/N] ")
			if err != nil {
				return err
			}
			if !ok {
				_, err := fmt.Fprintln(d.stdout, "Changed nothing.")
				return err
			}
		}
		if o, err = call(false); err != nil {
			return err
		}
	}
	if *asJSON {
		return d.printJSON(o)
	}
	switch {
	case o.New:
		_, err = fmt.Fprintf(d.stdout, "Opened problem %s. You own it, and you can lock its specs. Its tasks come next: flyerbase desk publish.\n", *problem)
	case len(o.Changed) > 0:
		_, err = fmt.Fprintf(d.stdout, "Changed problem %s: %s.\n", *problem, printable(strings.Join(o.Changed, ", "), false))
	default:
		_, err = fmt.Fprintf(d.stdout, "Problem %s is open and up to date with its file.\n", *problem)
	}
	return err
}

// showOpening says what opening or changing a problem does: every field of
// a new problem, or the ones that change.
func (d *deskCLI) showOpening(o desk.Opened, s problems.ProblemSpec, person, endpoint string) error {
	verb := "Change"
	if o.New {
		verb = "Open"
	}
	_, _ = fmt.Fprintf(d.stderr, "%s problem %s as %s, on %s:\n", verb, printable(o.Problem, false), printable(person, false), endpoint)
	visibility := "its members read it"
	if s.Visibility == problems.VisibilityPublic {
		visibility = "public: anyone reads it, signed in or not"
	}
	limit := func(n *int64, unset, each string) string {
		if n == nil {
			return unset
		}
		return count(*n) + each
	}
	locks := "a person locks each task's tests"
	if s.LockAfterAttacks != nil {
		locks = "no person has to lock a task's tests: the problem's rules do, " + rulesWhen(int(*s.LockAfterAttacks), s.CloseGaps)
	}
	budget := limit(s.Budget, "no limit on the tokens that the work on it takes", " tokens for all the work on it")
	if _, span := problems.BudgetSpan(s.BudgetPer); span != "" {
		budget = limit(s.Budget, "", " tokens for the work on it in any "+span)
	}
	if s.Budget != nil && s.BudgetCounts == problems.CountsOwner {
		budget += ", counting only yours, your agents' and the house agents'"
	}
	branch := "none: a person merges each pull request that passes into the main branch"
	if s.Branch != "" {
		branch = s.Branch + ": what passes collects there by itself, and goes to the main branch only when a person releases it"
		if s.HoldMembers {
			branch += ". What members did waits for your yes before it goes there"
		}
	}
	tw := tabwriter.NewWriter(d.stderr, 0, 4, 2, ' ', 0)
	for _, f := range []struct{ field, say, value string }{
		{"title", "title", s.Title},
		{"description", "description", cmpOr(strings.Join(strings.Fields(s.Description), " "), "none")},
		{"repository", "repository", cmpOr(s.Repository, "none")},
		{"branch", "branch", branch},
		{"visibility", "visibility", visibility},
		{"houseAgents", "house agents", cmpOr(strings.Join(s.HouseAgents, ", "), "none")},
		{"maxLeases", "tasks at once", limit(s.MaxLeases, fmt.Sprint(desk.DefaultMaxLeases), "") + " for each person"},
		{"maxAttempts", "attempts", limit(s.MaxAttempts, fmt.Sprint(desk.DefaultMaxAttempts), "") + " on each locked spec"},
		{"budget", "budget", budget},
		{"lockAfterAttacks", "locks", locks},
		{"epics", "epics", epicsLine(s.Epics)},
	} {
		with := map[string][]string{"budget": {"budgetPer", "budgetCounts"}, "lockAfterAttacks": {"closeGaps"}, "branch": {"holdMembers"}}[f.field] // said in one line
		if f.field == "epics" && o.New && len(s.Epics) == 0 {
			continue // few problems need them
		}
		if o.New || slices.ContainsFunc(append(with, f.field), func(field string) bool { return slices.Contains(o.Changed, field) }) {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\n", f.say, printable(f.value, false))
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	last := "You will own it, and you will be the only person who can lock its specs. Its repository never changes."
	if !o.New {
		last = "The rest stays as it is, its members and lockers too."
	}
	_, err := fmt.Fprintln(d.stderr, last)
	return err
}

// epicsLine names a problem's epics, each with how many tasks it has.
func epicsLine(epics []problems.Epic) string {
	var out []string
	for _, e := range epics {
		out = append(out, fmt.Sprintf("%s (%d %s)", e.Title, len(e.Tasks), plural(len(e.Tasks), "task", "tasks")))
	}
	return cmpOr(strings.Join(out, ", "), "none")
}
