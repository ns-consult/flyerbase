package checker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"reflect"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// Where a problem's hand-ins collect on a branch of their own until a release
// (issue #669), nobody merges them one by one. A job in the repository puts what
// passed on that branch, and leaves out what doesn't fit in with the rest. The
// checker does the other half: it reads from the branch's newest commit what is on
// it, and from the main branch what was released, and moves the problem's tasks
// along.

// branches are what a problem's branch and the main one have at one moment.
type branches struct {
	at   time.Time
	main string // the main branch's newest commit
	// name is the problem's branch, commit its newest commit, or "" while the
	// repository doesn't have it, and into the main branch's commit that it is
	// built on.
	name, commit, into string
	// changes are on it, in the order they went on, and out were left out.
	changes []beta.Change
	out     []beta.Out
	// releases says that the job which keeps it takes what the problem's owner
	// approves to the main branch.
	releases bool
	// unread is why nobody can tell what is on it, or nil.
	unread error
	// works are the hand-ins that passed on the problem, by their ids.
	works map[string]beta.Work
}

// ownBranch is the branch that a problem's hand-ins collect on until a release,
// or "" when they go straight to the one that the checker was given.
func (w *Worker) ownBranch(ctx context.Context, d *desk.Desk, problem string) (string, error) {
	b, err := d.CollectsOn(ctx, problem)
	if err != nil || b == w.Repo.branch() {
		return "", err
	}
	return b, nil
}

// repo is the repository as a problem's specs and hand-ins are checked against
// it: at the branch that these collect on, once there is one.
func (w *Worker) repo(ctx context.Context, problem string) (*Repo, error) {
	b, err := w.ownBranch(ctx, &desk.Desk{Data: w.Data}, problem)
	if err != nil {
		return nil, err
	}
	r, _, err := w.Repo.On(ctx, b)
	return r, err
}

// collected moves the tasks of a problem whose hand-ins collect on a branch along
// with their work, and returns how many it moved. A task is done once its work is
// on the branch, and open again when that has come off, or was left out, which goes
// on record with the reason. When a release has taken the work to the main branch,
// the task says with which commit. One that couldn't be looked at is logged and
// tried again later; the error is that of what the look needs for all of them.
func (w *Worker) collected(ctx context.Context, d *desk.Desk, problem, branch string) (int, error) {
	was, err := d.LastBranch(ctx, problem)
	if err != nil {
		return 0, err
	}
	passed, err := d.Collected(ctx, problem, w.now().Add(-Warranty))
	if err != nil {
		return 0, err
	}
	if len(passed) == 0 && was == nil {
		return 0, nil // nothing can be on it yet
	}
	b, err := w.look(ctx, problem, branch, passed)
	if err != nil {
		return 0, err
	}
	doc := "branches/" + problem
	if b.unread == nil {
		w.done(doc)
	} else if w.due(doc) {
		n := w.failed(doc)
		w.log().WarnContext(ctx, "can't tell what is on the branch", "problem", problem, "branch", branch, "commit", b.commit,
			"failures", n, "err", b.unread)
	}

	moved, stuck := 0, map[string]bool{}
	for _, hs := range byTask(passed) {
		task := hs[0].Task.Path
		stuck[path.Base(task)] = true
		if !w.due(task) {
			continue
		}
		ok, err := w.follow(ctx, b, was, hs)
		var e *desk.Error
		switch {
		case errors.As(err, &e) && e.Status == http.StatusConflict:
			continue // someone else moved it: the next look decides
		case err != nil:
			n := w.failed(task)
			w.log().WarnContext(ctx, "can't tell where a task's work is", "task", task, "failures", n, "err", err)
			continue
		}
		w.done(task)
		delete(stuck, path.Base(task))
		if ok {
			moved++
		}
	}

	news := b.unread == nil
	if news {
		b.changes = append(b.changes, w.still(ctx, b, passed, stuck)...)
		if news, err = b.note(ctx, d, problem, was, stuck); err != nil && ctx.Err() == nil {
			w.log().WarnContext(ctx, "what is on the branch isn't written down", "problem", problem, "branch", branch, "err", err)
		}
	}
	if moved > 0 || news {
		w.track(ctx, problem)
	}
	return moved, nil
}

// look finds out what a problem's branch and the main one have.
func (w *Worker) look(ctx context.Context, problem, branch string, passed []desk.Passed) (branches, error) {
	b := branches{at: w.now(), name: branch, works: map[string]beta.Work{}}
	for _, h := range passed {
		b.works[path.Base(h.Handin.Path)] = beta.Work{Base: str(h.Verdict.Data, "base"), Head: str(h.Verdict.Data, "head")}
	}
	var err error
	if b.main, err = w.Repo.Head(ctx); err != nil {
		return b, err
	}
	var lacks []string
	for _, h := range passed {
		if onBoard(h.Handin) {
			lacks = append(lacks, str(h.Handin.Data, "base"))
		} else {
			lacks = append(lacks, str(h.Verdict.Data, "head"))
		}
	}
	if err = w.Repo.bringAll(ctx, lacks); err != nil {
		return b, err
	}
	for _, h := range passed {
		if onBoard(h.Handin) { // which no fetch brings
			if _, err := w.workOf(ctx, w.Repo, h.Handin); err != nil {
				return b, err
			}
		}
	}
	repo, head, err := w.Repo.On(ctx, branch)
	if err != nil || head == "" {
		return b, err
	}
	b.commit = head
	message, err := repo.git(ctx, "log", "-1", "--format=%B", head)
	if err != nil {
		return b, err
	}
	state, err := beta.Parse(string(message))
	if err == nil && state.Problem != problem {
		err = fmt.Errorf("it is for problem %s", state.Problem)
	}
	if err != nil {
		b.unread = err
		return b, nil
	}
	b.into, b.changes, b.out, b.releases = state.Into, state.Changes, state.Out, state.Releases
	return b, nil
}

// has says whether the work of a hand-in is on the branch. Only the commit that
// passed the check counts, whatever else its pull request has by now.
func (b branches) has(h desk.Passed) bool {
	return slices.ContainsFunc(b.changes, func(c beta.Change) bool { return names(c, h) })
}

// leftOut is a hand-in as the branch leaves it out, or nil.
func (b branches) leftOut(h desk.Passed) *beta.Out {
	if i := slices.IndexFunc(b.out, func(o beta.Out) bool { return names(o.Change, h) }); i >= 0 {
		return &b.out[i]
	}
	return nil
}

func names(c beta.Change, h desk.Passed) bool {
	return c.Handin == path.Base(h.Handin.Path) && c.Head == str(h.Verdict.Data, "head")
}

// still are the changes that the main branch took back and that the problem's branch
// has all the same, for as long as it is built on a commit from before that. The next
// try would start from what didn't hold, so their tasks wait until it isn't there. A
// task that it can't tell this of is stuck.
func (w *Worker) still(ctx context.Context, b branches, passed []desk.Passed, stuck map[string]bool) []beta.Change {
	var out []beta.Change
	for _, h := range passed {
		task, id := path.Base(h.Task.Path), path.Base(h.Handin.Path)
		if b.into == "" || stuck[task] {
			continue
		}
		l, err := w.landed(ctx, b, h)
		if err == nil && (l == nil || l.Revert == nil || l.Revert.Changes > 1 && h.Rejected == nil) {
			continue
		}
		var at *Landing
		if err == nil {
			at, err = w.cached(h.Handin.Path+" on "+b.name, b.into, func() (*Landing, error) { return w.Repo.Stands(ctx, l.Commit, b.into) })
		}
		switch {
		case err != nil:
			stuck[task] = true
			w.log().WarnContext(ctx, "can't tell whether reverted work is still on the branch", "handin", h.Handin.Path, "branch", b.name, "err", err)
		case at != nil && at.Revert == nil:
			out = append(out, beta.Change{Task: task, Handin: id, Head: b.works[id].Head})
		}
	}
	return out
}

// note writes down what is on the branch, in place of was, and reports whether
// that is news. Of a task that this look got nowhere with, it keeps what was says:
// so the next look can tell that its work has come off since.
func (b branches) note(ctx context.Context, d *desk.Desk, problem string, was *desk.Branch, stuck map[string]bool) (bool, error) {
	now := desk.Branch{Problem: problem, Branch: b.name, Commit: b.commit, Into: b.into, Changes: []desk.BranchChange{}, Releases: b.releases, At: b.at}
	for _, c := range b.changes {
		if !stuck[c.Task] {
			now.Changes = append(now.Changes, desk.BranchChange{Task: c.Task, Handin: c.Handin, Head: c.Head, Needs: c.Needs, Held: c.Held})
		}
	}
	if was != nil {
		for _, c := range was.Changes {
			if stuck[c.Task] {
				now.Changes = append(now.Changes, c)
			}
		}
	}
	switch {
	case b.commit != "":
	case was == nil:
		return false, nil // there is no branch yet
	case len(now.Changes) == 0:
		return true, d.ForgetBranch(ctx, was)
	default:
		now.Commit, now.Into, now.Releases = was.Commit, was.Into, was.Releases
	}
	if was != nil && now.Branch == was.Branch && now.Commit == was.Commit && now.Into == was.Into && now.Releases == was.Releases &&
		slices.EqualFunc(now.Changes, was.Changes, func(x, y desk.BranchChange) bool { return reflect.DeepEqual(x, y) }) {
		return false, nil
	}
	return true, d.WriteBranch(ctx, was, now)
}

// byTask groups hand-ins by their tasks, in the order the first of each came.
func byTask(passed []desk.Passed) [][]desk.Passed {
	var out [][]desk.Passed
	at := map[string]int{}
	for _, h := range passed {
		i, ok := at[h.Task.Path]
		if !ok {
			i = len(out)
			at[h.Task.Path], out = i, append(out, nil)
		}
		out[i] = append(out[i], h)
	}
	return out
}

// follow moves one task along with the work of its hand-ins that passed, and
// reports whether there was anything to do. was is what the checker wrote down of
// the branch at an earlier look.
func (w *Worker) follow(ctx context.Context, b branches, was *desk.Branch, passed []desk.Passed) (bool, error) {
	task := passed[0].Task
	done, released := str(task.Data, "status") == "done", str(task.Data, "released")
	if done && released != "" {
		l, err := w.cached(released, b.main, func() (*Landing, error) { return w.Repo.Stands(ctx, released, b.main) })
		if err != nil || l != nil && l.Revert == nil {
			return false, err
		}
	}
	came := slices.ContainsFunc(passed, func(h desk.Passed) bool {
		// One that was reverted is there only until the branch is built anew.
		return was.Has(path.Base(h.Handin.Path)) && (h.Rejected == nil || h.Rejected.Commit == "")
	})
	// What passed tests that newer ones have replaced isn't what the task asks for
	// any more, wherever it is by now.
	passed = slices.DeleteFunc(slices.Clone(passed), func(h desk.Passed) bool { return h.Outdated })

	var writes, news []dataapi.BatchWrite
	note := []any{"task", task.Path, "branch", b.name, "commit", b.commit}
	for i := range passed {
		h := &passed[i]
		l, err := w.landed(ctx, b, *h)
		switch {
		case err != nil:
			return false, err
		case l == nil:
			continue
		case l.Revert == nil:
			at := b.at
			if done && released == "" && !came && task.UpdateTime != nil {
				at = *task.UpdateTime // it was there before the problem had a branch
			}
			return true, w.release(ctx, *h, l.Commit, at)
		}
		// A commit that took back several changes says of none that it was at
		// fault. They wait for the next release, unless a person turns them down, and
		// for a new approval.
		switch {
		case l.Revert.Changes <= 1 && (h.Rejected == nil || h.Rejected.Unfit()):
			writes = append(writes, w.reject(h, "", "commit", l.Revert.Commit, firstOf(l.Revert.Why, noWhy)))
			note = append(note, "revertedBy", l.Revert.Commit)
		case l.Revert.Changes > 1 && h.Rejected == nil:
			back, err := w.tookBack(ctx, *h, *l.Revert)
			if err != nil {
				return false, err
			}
			if news = append(news, back...); len(back) > 0 {
				note = append(note, "takenBackBy", l.Revert.Commit)
			}
		}
	}

	on := false
	for i := range passed {
		h := &passed[i]
		if h.Rejected != nil {
			continue
		}
		on = on || b.has(*h)
		// A task that its owner marked done stays so.
		if o := b.leftOut(*h); o != nil && (!done || came) {
			if len(o.Broke) > 0 {
				writes = append(writes, w.reject(h, "-broke", "broke", short(o.Broke), o.Why))
			} else {
				writes = append(writes, w.reject(h, "-conflict", "conflictsWith", b.commit, o.Why))
			}
			note = append(note, "leftOut", h.Handin.Path, "why", o.Why)
		}
	}

	status := "open"
	switch {
	case on, done && !came && released == "" && len(writes) == 0:
		status = "done"
	case done && b.unread != nil && released == "" && len(writes) == 0:
		return false, nil // it may be on the branch still
	}
	if done != (status == "done") || released != "" {
		u := dataapi.BatchWrite{Op: "update", Path: task.Path, Data: map[string]any{"status": status}, UpdateMask: []string{"status"},
			IfVersion: &task.Version}
		if released != "" { // what the mask names and the data doesn't have goes
			u.UpdateMask = append(u.UpdateMask, "released", "releasedAt")
		}
		writes = append(writes, u)
	}
	if writes = append(writes, news...); len(writes) == 0 {
		return false, nil
	}
	if _, err := w.Data.Commit(ctx, writes...); err != nil {
		return false, fmt.Errorf("move %s: %w", task.Path, err)
	}
	w.log().InfoContext(ctx, "moved with its work", append(note, "status", status)...)
	return true, nil
}

// reject is the write that has a hand-in that passed not count any more: what
// happened is under key, and suffix sets its path apart from others that the
// hand-in can have.
func (w *Worker) reject(h *desk.Passed, suffix, key string, what any, why string) dataapi.BatchWrite {
	id, now := path.Base(h.Handin.Path), w.now().UTC()
	h.Rejected = &desk.Rejected{Reason: reason(why), At: now}
	return dataapi.BatchWrite{Op: "create", Path: "rejections/" + id + suffix, Data: map[string]any{
		"problem": str(h.Handin.Data, "problem"), "task": path.Base(h.Task.Path), "handin": id, "specHash": str(h.Handin.Data, "specHash"),
		key: what, "reason": reason(why), "createdAt": now.Format(time.RFC3339Nano)}}
}

// tookBack is the write that has a hand-in wait for a new approval, since a commit of
// the main branch took back a release that had brought it with others: whoever did that
// wouldn't want the job in the repository to put it there again. It is none once that is
// on record.
func (w *Worker) tookBack(ctx context.Context, h desk.Passed, by Revert) ([]dataapi.BatchWrite, error) {
	id := path.Base(h.Handin.Path)
	doc := "releaseApprovals/" + id + "-" + by.Commit
	var e *desk.Error
	if _, err := w.Data.Get(ctx, doc); err == nil {
		return nil, nil
	} else if !errors.As(err, &e) || e.Status != http.StatusNotFound {
		return nil, err
	}
	data := map[string]any{"problem": str(h.Handin.Data, "problem"), "task": path.Base(h.Task.Path), "handin": id,
		"approved": false, "commit": by.Commit, "createdAt": w.now().UTC().Format(time.RFC3339Nano)}
	if by.Why != "" {
		data["reason"] = by.Why
	}
	return []dataapi.BatchWrite{{Op: "create", Path: doc, Data: data}}, nil
}

// short is what broke, cut to what a rejection has room for.
func short(broke []string) []string {
	const most, longest = 20, 200
	out := slices.Clone(broke[:min(len(broke), most)])
	for i, s := range out {
		if r := []rune(s); len(r) > longest {
			out[i] = string(r[:longest-1]) + "…"
		}
	}
	return out
}

// release marks a hand-in's task as released at a time, with a commit of the main
// branch. All that the checker finds there in one look gets the same time.
func (w *Worker) release(ctx context.Context, h desk.Passed, commit string, at time.Time) error {
	_, err := w.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: h.Task.Path, Data: map[string]any{"status": "done",
		"released": commit, "releasedAt": at.UTC().Format(time.RFC3339Nano)}, UpdateMask: []string{"status", "released", "releasedAt"},
		IfVersion: &h.Task.Version})
	if err != nil {
		return fmt.Errorf("mark %s released: %w", h.Task.Path, err)
	}
	w.log().InfoContext(ctx, "released", "task", h.Task.Path, "handin", h.Handin.Path, "commit", commit)
	return nil
}

// landed says what became of a hand-in's work on the main branch, or nil if it
// didn't get there.
func (w *Worker) landed(ctx context.Context, b branches, h desk.Passed) (*Landing, error) {
	return w.cached(h.Handin.Path, b.main, func() (*Landing, error) {
		on, err := w.workOf(ctx, w.Repo, h.Handin)
		if err != nil {
			return nil, err
		}
		id := path.Base(h.Handin.Path)
		work := b.works[id]
		from, err := w.Repo.since(ctx, work)
		if err != nil {
			return nil, err
		}
		if l, err := w.Repo.Landed(ctx, on.pull, work.Head, from, b.main); err != nil || l != nil {
			return l, err
		}
		return w.Repo.Released(ctx, id, b.works, b.main)
	})
}

// landedAt is what became of some work on the main branch, at one of its commits.
type landedAt struct {
	main    string
	landing *Landing
}

// cached is what find found out about key when the main branch was at main, and
// asks it only once.
func (w *Worker) cached(key, main string, find func() (*Landing, error)) (*Landing, error) {
	if at, ok := w.landings[key]; ok && at.main == main {
		return at.landing, nil
	}
	l, err := find()
	if err != nil {
		return nil, err
	}
	if w.landings == nil {
		w.landings = map[string]landedAt{}
	}
	w.landings[key] = landedAt{main: main, landing: l}
	return l, nil
}
