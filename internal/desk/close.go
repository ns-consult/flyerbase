package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Closing a task (#674). What a task asks for never changes, so an item that
// came out wrong, or that nobody wants any more, has to be taken off the desk.
// Only the problem's owner does that. Everything the task had stays on the
// record, and it can be opened again.

// ErrOver means that a task's work is on the main branch, where closing the
// task wouldn't take it back.
var ErrOver = errors.New("its work is on the main branch")

// Closed is a task that its problem's owner closed, or opened again.
type Closed struct {
	Problem string `json:"problem"`
	Task    string `json:"task"`
	// Status is what the task is now, closed or open.
	Status string `json:"status"`
	// Changed says that this call made it so. It was so already otherwise.
	Changed bool `json:"changed,omitempty"`
	// Parts are the tasks that it is made in and that this call closed with it, or
	// opened, if it is an item that was too big for one change.
	Parts []string `json:"parts,omitempty"`
}

// Close closes a task as person, whose credentials as carries, or opens a
// closed one again. Nobody gets a closed task or has to write its tests, and
// no release brings what passed on it. Whoever holds it learns with their next
// heartbeat that they don't any more. A task whose work is on the problem's own
// branch can be closed too, and then its work leaves that branch.
//
// An item that is made in parts takes along those that it can: closing it closes what
// isn't on the main branch yet, and opening it opens all of its closed parts.
func (d *Desk) Close(ctx context.Context, as Client, person, problemID, task string, open bool) (Closed, error) {
	if person == "" {
		return Closed{}, fmt.Errorf("%w: closing a task is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return Closed{}, err
	}
	if person != p.owner {
		return Closed{}, fmt.Errorf("%w: only the owner of problem %s closes its tasks and opens them again", ErrNotAllowed, p.id)
	}
	out := Closed{Problem: p.id, Task: task, Status: "closed"}
	if open {
		out.Status = "open"
	}
	// failed is err, with what this call has changed by then.
	failed := func(err error) (Closed, error) {
		if !out.Changed {
			return Closed{}, err
		}
		return out, err
	}
	for range tries {
		// What somebody has made of an item a moment ago is among them, and in the
		// end what this call has changed: the projection shows it then.
		docs, err := d.Data.QueryLatest(ctx, query.Query{Collection: "tasks", Where: []query.Filter{{Field: "problem", Op: query.OpEq, Value: p.id}}})
		if err != nil {
			return failed(err)
		}
		t := treeOf(docs)
		if _, ok := t.tasks[task]; !ok {
			return failed(fmt.Errorf("problem %s has no task %s", p.id, task))
		}
		moves, err := p.moves(t, task, open)
		if err != nil {
			return failed(err)
		}
		if len(moves) == 0 {
			return out, nil
		}
		var writes []dataapi.BatchWrite
		for _, id := range moves {
			writes = append(writes, dataapi.BatchWrite{Op: "update", Path: "tasks/" + id, Data: map[string]any{"status": out.Status},
				UpdateMask: []string{"status"}, IfVersion: ptr(t.tasks[id].Version)})
		}
		if _, err := as.Commit(ctx, writes...); err != nil {
			if of, _ := conflict(err); strings.HasPrefix(of, "tasks/") {
				continue // something moved it meanwhile
			}
			return failed(err)
		}
		for _, id := range moves {
			if !open {
				d.stop(ctx, p.id, id)
			}
			if id != task {
				out.Parts = append(out.Parts, id)
			}
		}
		d.moved(p.id)
		// Somebody can have said yes to more parts at that moment. Nobody can any more,
		// so the next look finds them all.
		out.Changed = true
	}
	return failed(fmt.Errorf("task %s kept changing; try again", task))
}

// moves are the tasks to close, or to open again, for a task: itself first, and those that
// it is made in.
func (p problem) moves(t tree, task string, open bool) ([]string, error) {
	is := func(id string) string { return str(t.tasks[id].Data, "status") }
	// done says that closing a task wouldn't take its work back.
	done := func(id string) bool {
		return is(id) == "done" && (p.branch == "" || str(t.tasks[id].Data, "released") != "")
	}
	parts := t.under(task, func(string) bool { return true })
	var out []string
	if open {
		if is(task) == "done" {
			return nil, fmt.Errorf("task %s is done, not closed; to have its work done again, turn it down with desk_reject", task)
		}
		for of := str(t.tasks[task].Data, "partOf"); of != ""; of = str(t.tasks[of].Data, "partOf") {
			if is(of) == "closed" && is(task) == "closed" {
				return nil, fmt.Errorf("task %s is a part of %s, which is closed too: open that one, and all of its parts are open again", task, of)
			}
		}
		for _, id := range append([]string{task}, parts...) {
			if is(id) == "closed" {
				out = append(out, id)
			}
		}
		return out, nil
	}
	if done(task) {
		return nil, fmt.Errorf("task %s is done, and %w: to take that back, revert its pull request, and close the task then", task, ErrOver)
	}
	for _, id := range parts {
		if is(id) != "closed" && !done(id) {
			out = append(out, id)
		}
	}
	if is(task) == "closed" {
		return out, nil
	}
	if len(out) == 0 && t.inParts(task) {
		return nil, fmt.Errorf("task %s is done with all of its parts, and %w: to take one back, revert its pull request, and close that part then", task, ErrOver)
	}
	return append([]string{task}, out...), nil
}

// stop ends the lease on a task that was closed just now, if there is one. If
// that fails, or somebody takes the task at the same moment, Sweep ends it.
func (d *Desk) stop(ctx context.Context, problemID, task string) {
	var at uint64
	var err error
	for range tries {
		var l Lease
		if l, err = d.leaseOn(ctx, task, at); err == nil {
			err = d.revoke(ctx, l, d.now())
		}
		path, v := conflict(err)
		if path != "leases/"+task || v == 0 {
			break
		}
		at = v // its holder has been heard from meanwhile, or gave it back
	}
	if err != nil && !errors.Is(err, ErrNotHolder) {
		slog.WarnContext(ctx, "closed, but the lease on it runs until the next sweep", "problem", problemID, "task", task, "err", err)
	}
}

// revoke ends the lease on a closed task. It is no try at the task.
func (d *Desk) revoke(ctx context.Context, l Lease, now time.Time) error {
	return d.end(ctx, l, ReasonRevoked, "", "The problem's owner closed the task.", 0, now)
}

// nobodyHolds says that nobody has a lease on a task, and to a caller whom the
// desk took theirs from, why.
func (d *Desk) nobodyHolds(ctx context.Context, c Caller, task string) error {
	if t, err := d.Data.Get(ctx, "tasks/"+task); err == nil && str(t.Data, "status") == "closed" {
		return fmt.Errorf("%w: the owner of its problem closed task %s, so stop working on it", ErrNotHolder, task)
	}
	if rs, err := d.graveyard(ctx, task); err == nil {
		for _, r := range slices.Backward(rs) {
			if r.Holder != c.holder() || r.Agent != c.Agent {
				continue
			}
			if r.Reason == ReasonRevoked && r.Note != "" {
				return fmt.Errorf("%w: the desk took task %s back, so stop working on it. %s", ErrNotHolder, task, r.Note)
			}
			break
		}
	}
	return fmt.Errorf("%w: nobody holds task %s", ErrNotHolder, task)
}
