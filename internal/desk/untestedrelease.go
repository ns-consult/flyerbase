package desk

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Releases of a problem without locked tests. Whoever keeps its code merges a change on
// a branch where they collect, puts that online somewhere for people to try, and later
// releases all of it at once, or puts an earlier release back. Each time it tells the
// desk here where the two branches stand, and the board follows.

// Collect has the finished work of an untested problem wait on a branch for a release
// from now on. What is done by then counts as released once Stand has said so.
func (d *Desk) Collect(ctx context.Context, problemID, branch string) error {
	if err := problems.CheckBranch(branch); err != nil {
		return err
	}
	path := "problems/" + problemID
	have, err := d.Data.Get(ctx, path)
	if err != nil {
		return err
	}
	if untested, _ := have.Data["untested"].(bool); !untested {
		return fmt.Errorf("%w: the owner of problem %s names its branch", ErrNotAllowed, problemID)
	}
	if branchOf(have.Data) == branch {
		return nil
	}
	res, err := d.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: path, Data: map[string]any{"branch": branch}, UpdateMask: []string{"branch"}, IfVersion: &have.Version})
	if err != nil {
		return err
	}
	d.moved(problemID)
	return d.shows(ctx, path, res)
}

// Stand is where the branches of an untested problem are.
type Stand struct {
	// Beta is the newest commit of the branch that work collects on, and Main that of the
	// main one, which came there At.
	Beta, Main string
	At         time.Time
	// Has says which of these commits the release on the main branch has the work of.
	Has func(ctx context.Context, commits []string) (map[string]bool, error)
}

// Stand brings the board up to date with the branches: each item that is done counts as
// released if the main branch has its work, and waits for a release if not, also when it
// was released and an earlier release is back since. It writes with the desk's own
// credentials, which need the checker role. The same call again changes nothing.
func (d *Desk) Stand(ctx context.Context, problemID string, now Stand) error {
	for range tries {
		again, err := d.stand(ctx, problemID, now)
		if err != nil || !again {
			return err
		}
	}
	return fmt.Errorf("problem %s kept changing; try again", problemID)
}

func (d *Desk) stand(ctx context.Context, problemID string, now Stand) (again bool, err error) {
	p, err := d.problem(ctx, problemID)
	if err != nil {
		return false, err
	}
	if !p.untested || p.branch == "" {
		return false, fmt.Errorf("%w: the work on problem %s goes out in another way", ErrNotAllowed, problemID)
	}
	was, err := d.LastBranch(ctx, problemID)
	if err != nil {
		return false, err
	}
	all, err := d.Collected(ctx, problemID, time.Time{})
	if err != nil {
		return false, err
	}
	counts, heads := map[string]bool{}, []string{}
	passed := all[:0]
	for _, h := range all { // the first one that counts, as in passing
		if task := h.Task.Path; h.Rejected == nil && !counts[task] {
			counts[task] = true
			passed = append(passed, h)
			if c := str(h.Verdict.Data, "head"); c != "" {
				heads = append(heads, c)
			}
		}
	}
	has, err := now.Has(ctx, heads)
	if err != nil {
		return false, err
	}
	b := Branch{Problem: problemID, Branch: p.branch, Commit: now.Beta, Into: now.Main, Changes: []BranchChange{}, At: d.now()}
	for _, h := range passed {
		task, handin, head := lastSegment(h.Task.Path), lastSegment(h.Handin.Path), str(h.Verdict.Data, "head")
		// Work without a commit is from before there was a branch.
		out, marked := head == "" || has[head], str(h.Task.Data, "released") != ""
		if !out {
			b.Changes = append(b.Changes, BranchChange{Task: task, Handin: handin, Head: head})
		}
		if out == marked {
			continue
		}
		mark := dataapi.BatchWrite{Op: "update", Path: h.Task.Path, Data: map[string]any{}, UpdateMask: []string{"released", "releasedAt"}, IfVersion: &h.Task.Version}
		writes := []dataapi.BatchWrite{mark} // what the mask names and the data doesn't have goes
		if out {
			mark.Data["released"], mark.Data["releasedAt"] = now.Main, stamp(now.At)
		} else {
			writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "releaseApprovals/" + handin + "-" + now.Main, Data: map[string]any{
				"problem": problemID, "task": task, "handin": handin, "approved": false, "commit": now.Main, "createdAt": stamp(d.now())}})
		}
		if _, err := d.Data.Commit(ctx, writes...); status(err) == http.StatusConflict {
			return true, nil
		} else if err != nil {
			return false, fmt.Errorf("mark %s: %w", h.Task.Path, err)
		}
	}
	if was != nil && was.Branch == b.Branch && was.Commit == b.Commit && was.Into == b.Into && sameJSON(was.Changes, b.Changes) {
		return false, nil
	}
	if err := d.WriteBranch(ctx, was, b); status(err) == http.StatusConflict {
		return true, nil
	} else if err != nil {
		return false, err
	}
	d.moved(problemID)
	return false, nil
}
