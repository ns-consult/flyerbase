package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// uphold says that a task's locked tests are right after all: as the agent that called
// them wrong, or with a person's own token as an owner of the problem.
func (d *deskCLI) uphold(args []string) error {
	set, cfgFlag := d.flags("uphold")
	task := set.String("task", "", "the task that was given back with spec_seems_wrong")
	why := set.String("why", "", "why its tests are right after all; whoever takes the task next reads this")
	tokenFile := set.String("token-file", "", "your own Flyerbase token, - for stdin, if you own the problem and didn't call its tests wrong yourself")
	deskURL := set.String("desk", "", "the desk, with -token-file (default: the one your agent signed in to)")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	in := desk.UpholdIn{Task: *task, Reason: strings.TrimSpace(*why)}
	switch {
	case in.Task == "":
		return errors.New("-task is required")
	case in.Reason == "":
		return errors.New("say why its tests are right, with -why: whoever takes the task next reads it")
	case *deskURL != "" && *tokenFile == "":
		return errors.New("-desk goes with -token-file: your agent asks the desk that it signed in to")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var out desk.TestsUpheld
	if *tokenFile == "" {
		err = d.callDesk(ctx, path, "", desk.ToolUphold, in, &out)
	} else {
		var endpoint, token string
		if endpoint, err = d.lockingDesk(path, *deskURL); err != nil {
			return err
		}
		if token, _, err = d.ownToken("uphold", *tokenFile, true); err != nil {
			return err
		}
		err = d.callAs(ctx, endpoint, token, desk.ToolUphold, in, &out)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	name, problem := printable(out.Task, false), printable(out.Problem, false)
	_, err = fmt.Fprintf(d.stdout, "The tests hold. Task %s goes back to the agents with them. To take it: flyerbase desk next -problem %s -task %s\n", name, problem, name)
	return err
}
