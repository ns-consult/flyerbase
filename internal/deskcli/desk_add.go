package deskcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// add says what a problem still needs, as the person whose token it takes:
// it shows them their words, which never change after that, and asks first.
func (d *deskCLI) add(args []string) error {
	set, cfgFlag := d.flags("add")
	problem := set.String("problem", "", "the problem")
	title := set.String("title", "", "what you want, in a few words")
	wants := set.String("wants", "", "what should be true once it is done, in your own words")
	file := set.String("file", "", "read both from this file, or from standard input for -: the title on the first line, and what you want below it")
	task := set.String("task", "", "a name for the task (default: one made from the title)")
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
	case *file != "" && (*title != "" || *wants != ""), *file == "" && (*title == "" || *wants == ""):
		return errors.New("say what you want with -title and -wants, or give a file that has both with -file")
	case *file == "-" && d.tokenFromStdin(*tokenFile):
		return errors.New("your token would come from stdin too: give it with -token-file or $FLYERBASE_TOKEN")
	case *file == "-" && !*yes:
		return errors.New("what you want comes from stdin, where add asks before it acts: pass -yes, or give a file")
	}
	it, err := d.item(*title, *wants, *file)
	if err != nil {
		return err
	}
	if *task != "" {
		if err := problems.CheckTaskName(*task); err != nil {
			return err
		}
	}
	path, _, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	endpoint, err := d.lockingDesk(path, *deskURL)
	if err != nil {
		return err
	}
	token, person, err := d.ownToken("add", *tokenFile, *yes)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	var list desk.ProblemsOut
	if err := d.callAs(ctx, endpoint, token, desk.ToolProblems, struct{}{}, &list); err != nil {
		return err
	}
	i := slices.IndexFunc(list.Problems, func(p desk.ProblemInfo) bool { return p.ID == *problem })
	if i < 0 {
		return fmt.Errorf("%w: %w", errDeskRefused, desk.NoProblem(*problem))
	}
	readers := "its members read them"
	if list.Problems[i].Visibility == problems.VisibilityPublic {
		readers = "anyone reads them, signed in or not"
	}
	_, _ = fmt.Fprintf(d.stderr, "Add to problem %s as %s, on %s:\n  %s\n\n  %s\n\nIt becomes a task that waits for someone to write its tests. Your words never change after that, and %s.\n",
		*problem, printable(person, false), endpoint, printable(it.Title, false), strings.ReplaceAll(printable(it.Wants, true), "\n", "\n  "), readers)
	if !*yes {
		ok, err := d.ask("Go ahead? [y/N] ")
		if err != nil {
			return err
		}
		if !ok {
			_, err := fmt.Fprintln(d.stdout, "Added nothing.")
			return err
		}
	}
	var a desk.Added
	if err := d.callAs(ctx, endpoint, token, desk.ToolAdd, desk.AddIn{Problem: *problem, Title: it.Title, Wants: it.Wants, Task: *task}, &a); err != nil {
		return err
	}
	switch {
	case *asJSON:
		err = d.printJSON(a)
	case a.New:
		_, err = fmt.Fprintf(d.stdout, "Added it as task %s.\n", printable(a.Task, false))
	default:
		_, err = fmt.Fprintf(d.stdout, "The desk has it already, as task %s.\n", printable(a.Task, false))
	}
	return err
}

// item is what a person wants, as the flags say it or as a file does.
func (d *deskCLI) item(title, wants, file string) (problems.Item, error) {
	if file == "" {
		return problems.NewItem(title, wants)
	}
	b, err := d.readText(file)
	if err != nil {
		return problems.Item{}, err
	}
	name := file
	if file == "-" {
		name = "stdin"
	}
	return problems.ParseItem(name, b)
}

// readText reads a file that a person or an agent wrote, or standard input
// for "-".
func (d *deskCLI) readText(file string) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(d.stdin)
	}
	return os.ReadFile(file)
}
