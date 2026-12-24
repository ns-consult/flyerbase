package checker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// A hand-in that passed waits for a person to merge its pull request. Others
// merge meanwhile, and then it may conflict with what they changed. That is
// work for the agents, so its task goes back to them, before the person finds
// out on the forge (issue #646).

// Merges says whether git can merge head into base by itself, and in which
// files it can't. It works that out in the mirror, with no checkout, so
// nothing of either runs.
func (r *Repo) Merges(ctx context.Context, base, head string) (ok bool, conflicts []string, err error) {
	_, conflicts, ok, err = r.merge(ctx, base, head)
	return ok, conflicts, err
}

// merge merges two commits in the mirror, which git merge-tree gets as its
// last arguments, and returns the tree that makes. It isn't ok if they
// conflict, in these files.
func (r *Repo) merge(ctx context.Context, commits ...string) (tree string, conflicts []string, ok bool, err error) {
	out, err := r.git(ctx, append([]string{"merge-tree", "--write-tree", "--name-only", "--no-messages"}, commits...)...)
	tree, files, _ := strings.Cut(string(out), "\n")
	if err == nil {
		return tree, nil, true, nil
	}
	// Status 1 is a merge with conflicts, which prints the tree it got to,
	// then the files. A conflict between renamed directories can have none.
	// A commit that git can't find ends in status 1 too, and prints nothing.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || tree == "" {
		return "", nil, false, err
	}
	for file := range strings.Lines(files) {
		conflicts = append(conflicts, strings.TrimSuffix(file, "\n"))
	}
	return tree, conflicts, false, nil
}

// Conflicting puts back the work whose pull request no longer merges into
// the branch, because the branch has changed since it passed, and returns
// how many hand-ins that were. Each gets a rejection, with the branch's
// commit and the files in the way, so its task is open again, unless another
// hand-in on it still merges. Someone may be at the conflict already, so it
// has to be there on two looks in a row, with nothing new in the pull request
// between them. One that couldn't be looked at is logged, and the next look
// tries again; the error is the first problem that couldn't be read at all.
func (w *Worker) Conflicting(ctx context.Context) (int, error) {
	back, now := 0, map[string]string{}
	d := &desk.Desk{Data: w.Data}
	for _, p := range w.Problems {
		handins, err := d.Unmerged(ctx, p)
		if err != nil {
			return back, fmt.Errorf("problem %s: %w", p, err)
		}
		for _, h := range handins {
			if h.Rejected != nil {
				continue
			}
			before := w.conflicts[h.Handin.Path]
			head, ok, err := w.conflicting(ctx, h, before)
			if err != nil {
				w.log().WarnContext(ctx, "can't tell whether a hand-in still merges", "handin", h.Handin.Path, "err", err)
				head = before
			}
			if head != "" {
				now[h.Handin.Path] = head
			}
			if ok {
				back++
				w.track(ctx, p)
			}
		}
	}
	w.conflicts = now
	return back, nil
}

// conflicting puts a hand-in's work back if its pull request conflicts with
// the branch and had the same head, before, when it did at the last look. It
// returns the head if the next look has to decide, and whether it put the
// work back.
func (w *Worker) conflicting(ctx context.Context, h desk.Passed, before string) (string, bool, error) {
	n, err := w.Repo.PullRequest(str(h.Handin.Data, "patch"))
	if err != nil {
		return "", false, err
	}
	branch, head, into, err := w.Repo.fetch(ctx, n)
	if err != nil || into != "" {
		return "", false, err // Merged marks the task of one that has merged
	}
	ok, files, err := w.Repo.Merges(ctx, branch, head)
	if err != nil || ok {
		return "", false, err
	}
	if head != before {
		return head, false, nil
	}
	// It has a path of its own: a person can still turn the hand-in down, and
	// if one resolves the conflict and merges it, that can be reverted.
	id := path.Base(h.Handin.Path)
	_, err = w.Data.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: "rejections/" + id + "-conflict", Data: map[string]any{
		"problem": str(h.Handin.Data, "problem"), "task": path.Base(h.Task.Path), "handin": id, "specHash": str(h.Handin.Data, "specHash"),
		"conflictsWith": branch, "reason": conflictsIn(w.Repo.branch(), files), "createdAt": w.now().UTC().Format(time.RFC3339Nano)}})
	var e *desk.Error
	if errors.As(err, &e) && e.Status == http.StatusConflict {
		return "", false, nil // another checker was first
	}
	if err != nil {
		return "", false, fmt.Errorf("put %s back: %w", h.Task.Path, err)
	}
	w.log().InfoContext(ctx, "no longer merges", "task", h.Task.Path, "handin", h.Handin.Path, "pull", n, "conflictsWith", branch, "files", files)
	return "", true, nil
}

// conflictsIn says in which files a pull request conflicts with the branch.
// It names the first few: whoever merges the two sees them all.
func conflictsIn(branch string, files []string) string {
	const most = 5
	if n := len(files) - most; n > 1 {
		files = append(slices.Clone(files[:most]), fmt.Sprintf("%d other files", n))
	}
	text := "It conflicts with " + branch
	if n := len(files) - 1; n > 0 {
		text += " in " + strings.Join(files[:n], ", ") + " and " + files[n]
	} else if n == 0 {
		text += " in " + files[0]
	}
	return reason(text + ".")
}
