package desk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Adding an item (#674): a person says what a problem still needs, in their
// own words, and the desk makes a task of it that waits for someone to write
// its tests. The words never change after that: whoever writes the tests,
// attacks them or approves the change that passes them reads what the person
// wrote.

// ErrTaken means that the desk has a task of that name for something else.
var ErrTaken = errors.New("the name is taken")

// Added is an item on the desk.
type Added struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
	Title   string `json:"title"`
	// New says that the item was added. The desk had it already otherwise.
	New bool `json:"new,omitempty"`
}

// maxSameNames is how many tasks may have a name made of the same title.
const maxSameNames = 50

// Add makes a task of an item, as c, whose credentials as carries. The task
// gets a name made of the item's title, or the one that name says. The same
// words again add nothing, so a call whose answer was lost can be repeated.
func (d *Desk) Add(ctx context.Context, as Client, c Caller, problemID, name string, it problems.Item) (Added, error) {
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return Added{}, err
	}
	if !p.plans(c) {
		return Added{}, mayNotAdd(c, "to problem "+p.id)
	}
	if name != "" {
		if err := problems.CheckTaskName(name); err != nil {
			return Added{}, err
		}
		return d.add(ctx, as, c, p, name, it, false)
	}
	made := problems.TaskName(it.Title)
	for i := 1; i <= maxSameNames; i++ {
		name := made
		if i > 1 {
			name = fmt.Sprintf("%s-%d", made, i)
		}
		out, err := d.add(ctx, as, c, p, name, it, true)
		if !errors.Is(err, ErrTaken) {
			return out, err
		}
	}
	return Added{}, fmt.Errorf("the desk has %d tasks whose title gives the name %s: say more in the title, or name the task yourself", maxSameNames, made)
}

// add is Add with a name for the task, unless a task has it that is for
// something else. A name that the desk made counts as taken by a task that is
// over, too: who asks for the same thing again wants it again.
func (d *Desk) add(ctx context.Context, as Client, c Caller, p problem, name string, it problems.Item, made bool) (Added, error) {
	path := "tasks/" + name
	var at uint64
	for range tries {
		t, err := d.Data.GetAt(ctx, path, at)
		switch {
		case err == nil:
			return d.added(ctx, t, p, name, it, made)
		case status(err) != 404:
			return Added{}, err
		}
		sum := sha256.Sum256([]byte(it.Wants))
		data := map[string]any{"problem": p.id, "title": it.Title, "wants": it.Wants, "contentHash": hex.EncodeToString(sum[:]),
			"status": "open", "createdAt": stamp(d.now())}
		if c.Agent != "" {
			data["lead"] = c.Agent
		}
		if c.Person != "" {
			data["by"] = c.Person
		}
		if it.Idea != "" {
			data["askedBy"], data["idea"] = it.AskedBy, it.Idea
		}
		res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: data})
		if of, v := conflict(err); of == path {
			at = v // added a moment ago, before the projection showed it
			continue
		}
		if status(err) == 403 {
			return Added{}, mayNotAdd(c, "to problem "+p.id)
		}
		if err != nil {
			return Added{}, err
		}
		d.moved(p.id)
		return Added{Problem: p.id, Task: name, Title: it.Title, New: true}, d.shows(ctx, path, res)
	}
	return Added{}, fmt.Errorf("task %s kept changing; try again", name)
}

// added is the answer for an item whose name a task has.
func (d *Desk) added(ctx context.Context, t dataapi.Doc, p problem, name string, it problems.Item, made bool) (Added, error) {
	wants, status := str(t.Data, "wants"), str(t.Data, "status")
	if made && status == "open" && wants == it.Wants {
		// Nobody marks an item done that is made in parts: it is once those are.
		tasks, err := d.byProblem(ctx, "tasks", p.id)
		if err != nil {
			return Added{}, err
		}
		if t := treeOf(tasks); t.inParts(name) && t.over(name) {
			status = "done"
		}
	}
	switch {
	case str(t.Data, "problem") != p.id:
		return Added{}, fmt.Errorf("%w: a task of another problem on this desk is called %s", ErrTaken, name)
	case made && status != "open":
		return Added{}, fmt.Errorf("%w: task %s is %s", ErrTaken, name, status)
	case wants == it.Wants, wants == "" && !made: // published with its tests, before its item
		return Added{Problem: p.id, Task: name, Title: str(t.Data, "title")}, nil
	}
	return Added{}, fmt.Errorf("%w: task %s asks for something else, and what a task asks for never changes, since somebody may be working by it. Ask for this under another name", ErrTaken, name)
}

// mayNotAdd refuses to add what c has no right to add.
func mayNotAdd(c Caller, what string) error {
	return fmt.Errorf("%w: %s can't add %s: its owner adds tasks, and so do its product owners, its house agents, and those people's own agents that have the problems:plan scope", ErrNotAllowed, c, what)
}
