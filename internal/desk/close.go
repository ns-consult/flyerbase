package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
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
}

// Close closes a task as person, whose credentials as carries, or opens a
// closed one again. Nobody gets a closed task or has to write its tests, and
// no release brings what passed on it. Whoever holds it learns with their next
// heartbeat that they don't any more. A task whose work is on the problem's own
// branch can be closed too, and then its work leaves that branch.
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
	path := "tasks/" + task
	var at uint64
	for range tries {
		t, err := d.Data.GetAt(ctx, path, at)
		if status(err) == 404 || err == nil && str(t.Data, "problem") != p.id {
			return Closed{}, fmt.Errorf("problem %s has no task %s", p.id, task)
		}
		if err != nil {
			return Closed{}, err
		}
		switch s := str(t.Data, "status"); {
		case s == out.Status:
			return out, nil
		case s == "done" && open:
			return Closed{}, fmt.Errorf("task %s is done, not closed; to have its work done again, turn it down with desk_reject", task)
		case s == "done" && (p.branch == "" || str(t.Data, "released") != ""):
			return Closed{}, fmt.Errorf("task %s is done, and %w: to take that back, revert its pull request, and close the task then", task, ErrOver)
		}
		res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: path, Data: map[string]any{"status": out.Status},
			UpdateMask: []string{"status"}, IfVersion: &t.Version})
		if of, v := conflict(err); of == path && v > 0 {
			at = v // something moved it meanwhile
			continue
		}
		if err != nil {
			return Closed{}, err
		}
		if !open {
			d.stop(ctx, p.id, task)
		}
		d.moved(p.id)
		out.Changed = true
		return out, d.shows(ctx, path, res)
	}
	return Closed{}, fmt.Errorf("task %s kept changing; try again", task)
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
