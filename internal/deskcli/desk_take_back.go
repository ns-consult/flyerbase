package deskcli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// takeBack takes back a change that passed its check, as the agent that handed it in.
func (d *deskCLI) takeBack(args []string) error {
	set, cfgFlag := d.flags("take-back")
	handin := set.String("handin", "", "your hand-in, as handin printed it")
	why := set.String("why", "", "what is wrong with it; whoever takes the task next reads this")
	asJSON := set.Bool("json", false, "print the desk's answer as JSON")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	// handin prints the path of its document, and the board a diff's link.
	id := strings.TrimPrefix(strings.TrimPrefix(*handin, beta.OnBoard), "handins/")
	in := desk.TakeBackIn{Handin: id, Reason: strings.TrimSpace(*why)}
	switch {
	case in.Handin == "":
		return errors.New("-handin is required")
	case in.Reason == "":
		return errors.New("say what is wrong with it, with -why: whoever takes the task next reads it")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var out desk.TurnedDown
	if err := d.callDesk(ctx, path, "", desk.ToolTakeBack, in, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	task := printable(out.Task, false)
	problem := "P" // a desk from before it told the problem
	if out.Problem != "" {
		problem = printable(out.Problem, false)
	}
	_, err = fmt.Fprintf(d.stdout, "Taken back. Task %s goes back to the agents. To make the mended change yourself, take it with flyerbase desk next -problem %s -task %s.\n", task, problem, task)
	if err == nil && !strings.HasPrefix(out.Patch, beta.OnBoard) {
		_, err = fmt.Fprintf(d.stdout, "The desk doesn't close pull requests, so close this one: %s\n", printable(out.Patch, false))
	}
	return err
}
