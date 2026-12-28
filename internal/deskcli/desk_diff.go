package deskcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// diff prints a change that was handed in without a pull request, so that git apply takes
// it, and says on what it goes.
func (d *deskCLI) diff(args []string) error {
	set, cfgFlag := d.flags("diff")
	guest := set.String("guest", "", "read the desk at this URL as a guest, sending no token")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	handin := set.String("handin", "", "the hand-in, as in board:ID")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *handin == "" {
		return errors.New("-handin is required")
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var out beta.Diff
	if err := d.look(ctx, path, *guest, desk.ToolDiff, desk.DiffIn{Handin: *handin}, &out); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(out)
	}
	_, _ = fmt.Fprintf(d.stderr, "This goes on commit %s, with git apply.\n", printable(out.Base, false))
	// A diff is somebody else's: on a terminal it can't be given as it is, and in a file it
	// has to be.
	if f, ok := d.stdout.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		out.Diff = printable(out.Diff, true)
	}
	_, err = io.WriteString(d.stdout, strings.TrimSuffix(out.Diff, "\n")+"\n")
	return err
}
