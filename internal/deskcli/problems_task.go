package deskcli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// pullTask prints the spec file of the task that a pull request's body names, or
// nothing when it names none. What counts is the version that is locked on the desk,
// if the command is given one, and the repository needn't have the task then: a
// person can add it on the board, and an agent write its tests there.
func (d *deskCLI) pullTask(args []string) error {
	fs := flag.NewFlagSet("problems task", flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(d.stderr, problemsHelp("task")) }
	bodyFile := fs.String("body", "-", "pull request body, - for stdin")
	repo := fs.String("repo", ".", "git repository")
	guest := fs.String("guest", "", "take the spec that is locked on the desk at this URL, as a guest")
	dir := fs.String("dir", "", "write the desk's spec and its tests to this new directory")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if (*guest == "") != (*dir == "") {
		return errors.New("-guest and -dir go together: the spec that the desk has goes to that directory")
	}
	if *guest != "" {
		if _, err := deskEndpoint(*guest); err != nil {
			return err
		}
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	body, err := d.pullBody(*bodyFile)
	if err != nil {
		return err
	}
	task, err := problems.TaskFromBody(body)
	if err != nil || task == "" {
		return err
	}
	if *guest != "" {
		if err = d.lockedSpec(*guest, task, *dir); err == nil {
			_, err = fmt.Fprintln(d.stdout, filepath.Join(*dir, filepath.FromSlash(task), problems.SpecFile))
			return err
		}
	}
	noDesk := err
	if _, err := problems.LoadTaskDir(*repo, task); err != nil {
		if noDesk != nil {
			return fmt.Errorf("no spec to check against: from the desk, %w; from the repository, %w", noDesk, err)
		}
		return err
	}
	if noDesk != nil {
		_, _ = fmt.Fprintf(d.stderr, "The desk has no spec for %s that this can check against: %v. So this takes the one in the repository.\n", task, noDesk)
	}
	_, err = fmt.Fprintln(d.stdout, path.Join(task, problems.SpecFile))
	return err
}

func (d *deskCLI) pullBody(file string) (string, error) {
	if file != "-" {
		b, err := os.ReadFile(file)
		return string(b), err
	}
	b, err := io.ReadAll(io.LimitReader(d.stdin, 1<<20))
	return string(b), err
}

// While the desk is restarting, lockedSpec asks it again every specAgain, and
// specTries times at most.
const (
	specAgain = 20 * time.Second
	specTries = 4
)

// lockedSpec writes the spec of a task that is locked on the desk at guest, with its
// tests, to where a repository at dir would have it. A guest reads public problems
// only.
func (d *deskCLI) lockedSpec(guest, task, dir string) error {
	ctx, stop := d.interrupted()
	defer stop()
	var o desk.BriefOut
	for n := 1; ; n++ {
		err := func() error {
			ctx, cancel := context.WithTimeout(ctx, callTime)
			defer cancel()
			return d.look(ctx, "", guest, desk.ToolBrief, desk.TaskIn{Problem: path.Base(path.Dir(task)), Task: path.Base(task), Files: true}, &o)
		}()
		if err == nil {
			break
		}
		if !unanswered(err) || n == specTries || d.sleep(ctx, specAgain) != nil {
			return err
		}
	}
	if err := d.writeSpec(filepath.Join(dir, filepath.FromSlash(task)), o.Files); err != nil {
		return err
	}
	_, err := problems.LoadTaskDir(dir, task)
	return err
}
