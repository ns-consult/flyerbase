package deskcli

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// write takes a task that needs tests, prints what to write them for, and with
// -dir writes the spec file to start from there, with the tests that the task
// has and the wrong fixes that the next ones have to catch. With -wait it stays
// until there is one.
func (d *deskCLI) write(args []string) error {
	set, cfgFlag := d.flags("write")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	task := set.String("task", "", "the task to write tests for, if you were told which one; the desk picks if empty")
	dir := set.String("dir", "", "write the spec file to start from, its tests and the wrong fixes to catch to this new directory")
	wait := set.Duration("wait", 0, "wait up to this long for a task when none needs tests")
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	// Before the desk is asked, as for a task to make its change.
	if *dir != "" {
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	o, err := d.nextToWrite(path, desk.WriteIn{Problem: *problem, Task: *task, Files: *dir != ""}, *wait)
	if err != nil {
		return err
	}
	d.got(path, onTask(o.Lease.Task), o.Lease.ClaimedAt)
	if err := d.tookItem(o, *dir, configArg(path, def), !*asJSON); err != nil || !*asJSON {
		return err
	}
	return d.printJSON(o)
}

// tookItem writes what a task that the agent now holds, to write its tests,
// starts from into dir if there is one, and if says prints what to do.
func (d *deskCLI) tookItem(o desk.WriteOut, dir, config string, says bool) error {
	task := printable(o.Lease.Task, false)
	err := d.writeSpec(dir, o.Files)
	var fakes []string
	if err == nil && dir != "" && len(o.Fakes) > 0 {
		fakes, err = d.saveFakes(filepath.Join(dir, "fakes"), o.Fakes)
	}
	if err != nil {
		return fmt.Errorf("you hold task %s, but %w", task, err)
	}
	if !says {
		return nil
	}
	holds, keeps := d.leaseSays(o.Lease, config)
	_, _ = fmt.Fprintf(d.stdout, "You hold task %s of problem %s, to write its tests. %s\n\n%s\n\n%s\n%s",
		task, printable(o.Lease.Problem, false), holds, printable(o.Brief, true), printable(o.Then, true), keeps)
	spec, catch := "DIR/"+desk.SpecFile, ""
	if dir != "" {
		spec = filepath.Join(dir, desk.SpecFile)
		wrote, more := "a spec file to fill in", ""
		if n := len(o.Files) - 1; n > 0 {
			wrote = "the last spec file and its " + plural(n, "test", "tests")
		}
		if n := len(fakes); n > 0 {
			more = fmt.Sprintf(", and the %s to catch to %s", plural(n, "wrong fix", "wrong fixes"), filepath.Dir(fakes[0]))
		}
		_, _ = fmt.Fprintf(d.stdout, "\nWrote %s to %s%s.\n", wrote, dir, more)
	}
	for _, f := range fakes {
		catch += " -fake " + f
	}
	_, err = fmt.Fprintf(d.stdout, `
Once your tests are beside the spec file, put their hashes into it:
  flyerbase problems pin -spec %[1]s
Check them in the repository, as it is and with your right change:
  flyerbase problems spec-check -spec %[1]s -base origin/%[2]s%[3]s
  flyerbase problems check -spec %[1]s -base origin/%[2]s -patch RIGHT.diff
  flyerbase problems weak-spots -spec %[1]s -base origin/%[2]s -fix RIGHT.diff -mistakes
Then publish them:
  flyerbase desk publish -problem %[4]s -spec %[1]s -says 'WHAT IS NEW IN THEM'%[5]s
If it is too big for one change, list the parts that you would make it in, each with title, wants and after, and give it back with those:
  flyerbase desk release -task %[6]s -parts PARTS.yaml -note WHY%[5]s
`, spec, cmp.Or(printable(o.Branch, false), "main"), catch, printable(o.Lease.Problem, false), config, task)
	return err
}

// nextToWrite asks the desk for a task that needs tests, or for the one that in
// names, and waits up to wait for it.
func (d *deskCLI) nextToWrite(path string, in desk.WriteIn, wait time.Duration) (desk.WriteOut, error) {
	what := "a task that needs tests"
	if in.Task != "" {
		what = "task " + printable(in.Task, false) + " to need tests"
	}
	return await[desk.WriteOut](d, path, "", wait, awaited{what: what, tool: desk.ToolWriteNext, problem: in.Problem,
		in: func(until time.Time) any { in.Until = until; return in },
		mayBe: func(task string, t desk.FeedTask) bool {
			return t.Turn == desk.TurnWriter && (in.Task == "" || in.Task == task)
		},
		noneYet: []error{desk.ErrNoItem, desk.ErrAtLimit}})
}
