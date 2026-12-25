package main

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// work takes whatever brings a problem on most of what the agent may do: an
// objection to judge, tests to attack, the parts of an item to judge, a change to read,
// a task whose change to make, or a task that needs tests. It prints what the command
// for only that would, which is judge, review, read, next or write, and with -dir writes
// what comes along. With -wait it stays until there is some. With -only it takes no more
// than these kinds.
func (d *deskCLI) work(args []string) error {
	set, cfgFlag := d.flags("work")
	asJSON := set.Bool("json", false, "print the tool's answer as JSON")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "write the spec file, its tests and the wrong fixes that come along to this new directory")
	wait := set.Duration("wait", 0, "wait up to this long for some when there is none")
	in := desk.WorkIn{}
	set.Func("only", "take only these kinds of work, of judge, attack, split, read, change and tests, such as -only attack,read", func(s string) error {
		in.Kinds = strings.Split(s, ",")
		return nil
	})
	set.Func("skip", "a spec whose tests not to give you to attack or judge, the parts of an item not to give you to judge, or a hand-in not to give you to read, such as one you couldn't (repeatable)", func(s string) error {
		in.Skip = append(in.Skip, s)
		return nil
	})
	if err := parseNoArgs(set, args); err != nil {
		return err
	}
	if *problem == "" {
		return errors.New("-problem is required")
	}
	// Before the desk is asked, so that no lease is taken for a directory that
	// can't be written.
	if *dir != "" {
		if err := emptyDir(*dir); err != nil {
			return err
		}
	}
	path, def, err := d.configPath(*cfgFlag)
	if err != nil {
		return err
	}
	in.Problem, in.Files = *problem, *dir != ""
	o, err := d.nextWork(path, in, *wait)
	if err != nil {
		return err
	}
	d.gotWork(path, o)
	config := configArg(path, def)
	switch {
	case o.Judge != nil:
		err = d.tookObjection(*o.Judge, *dir, config, !*asJSON)
	case o.Attack != nil:
		err = d.tookReview(*o.Attack, *dir, config, !*asJSON)
	case o.Split != nil:
		if !*asJSON {
			err = d.tookParts(*o.Split, config)
		}
	case o.Read != nil:
		err = d.tookRead(*o.Read, *dir, config, !*asJSON)
	case o.Change != nil:
		err = d.tookTask(*o.Change, *dir, config, !*asJSON)
	case o.Tests != nil:
		err = d.tookItem(*o.Tests, *dir, config, !*asJSON)
	default:
		err = fmt.Errorf("the desk gave you work of a kind that this flyerbase doesn't know (%s): install the newest one", printable(o.Kind, false))
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(o)
	}
	_, err = fmt.Fprintf(d.stdout, "\nWhen you are through with it, ask for more:\n  flyerbase desk work -problem %s -dir NEW_DIR%s\n", *problem, config)
	return err
}

// nextWork asks the desk for any kind of work, and waits up to wait for some.
func (d *deskCLI) nextWork(path string, in desk.WorkIn, wait time.Duration) (desk.WorkOut, error) {
	whatever := len(in.Kinds) == 0
	if whatever {
		in.Kinds = []string{desk.WorkJudge, desk.WorkAttack, desk.WorkSplit, desk.WorkRead, desk.WorkChange, desk.WorkTests}
	}
	ask := func() (desk.WorkOut, error) {
		return await[desk.WorkOut](d, path, "", wait, awaited{what: "some work", tool: desk.ToolWorkNext, problem: in.Problem,
			in: func(until time.Time) any { in.Until = until; return in },
			// A task may get tests to attack wherever it stands.
			mayBe:   func(desk.FeedTask) bool { return true },
			noneYet: []error{desk.ErrNoWork}})
	}
	o, err := ask()
	// An older desk has nobody judge the parts of an item, one before that nobody judge
	// an objection either, and the first ones nobody read a change.
	for whatever && len(in.Kinds) > 0 {
		unknown := slices.IndexFunc(in.Kinds, func(kind string) bool {
			return strings.Contains(refusal(err), "no work of kind "+strconv.Quote(kind))
		})
		switch {
		case unknown >= 0:
			in.Kinds = slices.Delete(in.Kinds, unknown, unknown+1)
		case strings.Contains(refusal(err), `additional properties ["kinds"]`):
			in.Kinds = nil
		default:
			return o, err
		}
		o, err = ask()
	}
	return o, err
}
