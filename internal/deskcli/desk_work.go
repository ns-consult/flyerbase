package deskcli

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
// a task whose change to make, a task that needs tests, or an idea to draft. It prints what the command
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
	set.Func("only", "take only these kinds of work, of judge, attack, split, read, change, tests and idea, such as -only attack,read", func(s string) error {
		in.Kinds = strings.Split(s, ",")
		return nil
	})
	set.Func("skip", "a spec whose tests not to give you to attack or judge, the parts of an item not to give you to judge, a hand-in not to give you to read, or an idea not to give you to draft, such as one you couldn't (repeatable)", func(s string) error {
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
	o, err := d.nextWork(path, in, nil, *wait)
	if err != nil {
		return err
	}
	u, err := unitOf(o)
	if err != nil {
		return err
	}
	d.got(path, u.key, u.lease.ClaimedAt)
	config := configArg(path, def)
	if err := d.tookWork(o, *dir, config, !*asJSON); err != nil {
		return err
	}
	if *asJSON {
		return d.printJSON(o)
	}
	_, err = fmt.Fprintf(d.stdout, "\nWhen you are through with it, ask for more:\n  flyerbase desk work -problem %s -dir NEW_DIR%s\n", *problem, config)
	return err
}

// unit is one piece of work, of whatever kind.
type unit struct {
	kind, task string
	// id is what the desk passes it over by: a spec, a hand-in or an item's parts. A
	// task that the agent holds has a lease instead.
	id    string
	lease desk.Lease
	// key is what this machine's own list of work calls it (atWork).
	key string
	// branch is where the problem's work collects, if the desk says so.
	branch string
}

// unitOf is the work that the desk gave.
func unitOf(o desk.WorkOut) (unit, error) {
	u := unit{kind: o.Kind}
	switch {
	case o.Judge != nil:
		u.task, u.id = o.Judge.Objection.Task, o.Judge.Objection.Spec
		u.key = onObjection(u.id)
	case o.Attack != nil:
		u.task, u.id, u.branch = o.Attack.Review.Task, o.Attack.Review.Spec, o.Attack.Review.Branch
		u.key = onAttack(u.id)
	case o.Split != nil:
		u.task, u.id = o.Split.Item.Task, o.Split.Item.Split
		u.key = onSplit(u.id)
	case o.Read != nil:
		u.task, u.id = o.Read.Change.Task, o.Read.Change.Handin
		u.key = onChange(u.id)
	case o.Idea != nil:
		u.id = o.Idea.Idea.Idea
		u.key = onIdea(u.id)
	case o.Change != nil:
		u.lease, u.branch = o.Change.Lease, o.Change.Branch
		u.task, u.key = u.lease.Task, onTask(u.lease.Task)
	case o.Tests != nil:
		u.lease, u.branch = o.Tests.Lease, o.Tests.Branch
		u.task, u.key = u.lease.Task, onTask(u.lease.Task)
	default:
		return u, fmt.Errorf("the desk gave you work of a kind that this flyerbase doesn't know (%s): install the newest one", printable(o.Kind, false))
	}
	return u, nil
}

// tookWork writes the files that came with some work into dir if there is one, and if
// says prints what to do with it.
func (d *deskCLI) tookWork(o desk.WorkOut, dir, config string, says bool) error {
	switch {
	case o.Judge != nil:
		return d.tookObjection(*o.Judge, dir, config, says)
	case o.Attack != nil:
		return d.tookReview(*o.Attack, dir, config, says)
	case o.Split != nil && says:
		return d.tookParts(*o.Split, config)
	case o.Read != nil:
		return d.tookRead(*o.Read, dir, config, says)
	case o.Idea != nil && says:
		return d.tookIdea(*o.Idea, config)
	case o.Change != nil:
		return d.tookTask(*o.Change, dir, config, says)
	case o.Tests != nil:
		return d.tookItem(*o.Tests, dir, config, says)
	}
	return nil
}

// nextWork asks the desk for any kind of work, and waits up to wait for some, also while
// the desk refuses for one of these other reasons.
func (d *deskCLI) nextWork(path string, in desk.WorkIn, skips func() []string, wait time.Duration, others ...error) (desk.WorkOut, error) {
	whatever := len(in.Kinds) == 0
	if whatever {
		in.Kinds = []string{desk.WorkJudge, desk.WorkAttack, desk.WorkSplit, desk.WorkRead, desk.WorkChange, desk.WorkTests, desk.WorkIdea}
	}
	ask := func() (desk.WorkOut, error) {
		return await[desk.WorkOut](d, path, "", wait, awaited{what: "some work", tool: desk.ToolWorkNext, problem: in.Problem,
			in: func(until time.Time) any {
				if in.Until = until; skips != nil {
					in.Skip = skips()
				}
				return in
			},
			// A task may get tests to attack wherever it stands.
			mayBe:   func(string, desk.FeedTask) bool { return true },
			noneYet: append([]error{desk.ErrNoWork}, others...)})
	}
	o, err := ask()
	// An older desk has nobody draft ideas, one before that nobody judge the parts of an
	// item, then nobody judge an objection either, and the first ones nobody read a change.
	// An agent that makes no changes names its kinds, and ideas may be among them.
	for (whatever || len(in.Kinds) > 1) && len(in.Kinds) > 0 {
		unknown := slices.IndexFunc(in.Kinds, func(kind string) bool {
			return strings.Contains(refusal(err), "no work of kind "+strconv.Quote(kind))
		})
		switch {
		case unknown >= 0 && (whatever || in.Kinds[unknown] == desk.WorkIdea):
			in.Kinds = slices.Delete(in.Kinds, unknown, unknown+1)
		case whatever && strings.Contains(refusal(err), `additional properties ["kinds"]`):
			in.Kinds = nil
		default:
			return o, err
		}
		o, err = ask()
	}
	return o, err
}
