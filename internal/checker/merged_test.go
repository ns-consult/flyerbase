package checker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// commit makes an empty commit with the message on the remote's main.
func commit(t *testing.T, remote, message string) {
	t.Helper()
	git(t, remote, "commit", "-q", "--allow-empty", "-m", message)
}

// squash merges pull request n into the remote's main as GitHub's squash
// merge does: one commit, whose subject ends with the number.
func squash(t *testing.T, remote string, n int) {
	t.Helper()
	git(t, remote, "merge", "-q", "--squash", fmt.Sprintf("pr-%d", n))
	commit(t, remote, fmt.Sprintf("Double doubles (#%d)", n))
}

// A pull request has merged when the branch has its commit, or a commit of
// the branch's own that says it is the pull request. One that has is
// checked against the commit it merged into.
func TestRepoMerged(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		do   func(t *testing.T, remote string)
		want bool
		base string // what Fetch checks it against after that
	}{
		{"nothing since", func(*testing.T, string) {}, false, "main"},
		{"other work", func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			commit(t, r, "Quadruple (#22)")
			commit(t, r, "Halve (#20)")
		}, false, "main"},
		{"a squash merge", func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			squash(t, r, 2)
			commit(t, r, "More")
		}, true, "main~2"},
		{"a merge", func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
			commit(t, r, "More")
		}, true, "main~2"},
		{"a merge after more commits on it", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "pr-2")
			commit(t, r, "A comment")
			git(t, r, "update-ref", "refs/pull/2/head", "pr-2")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
		}, true, "main~1"},
		// Nothing says where the branch was before, so it changes nothing.
		{"a fast forward", func(t *testing.T, r string) { git(t, r, "merge", "-q", "--ff-only", "pr-2") }, true, "main"},
		{"named in passing", func(t *testing.T, r string) {
			commit(t, r, "Follow up on (#2) with a test")
			commit(t, r, "Triple (#12)\n\nAfter (#2)")
			commit(t, r, `Revert "Double doubles (#2)"`)
		}, false, "main"},
		{"pushed over with another history", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "--orphan", "new")
			commit(t, r, "Start over (#2)")
			git(t, r, "update-ref", "refs/pull/2/head", "new")
			git(t, r, "checkout", "-q", "main")
		}, false, "main"},
		{"another repository's", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "-b", "theirs")
			commit(t, r, "Theirs (#2)")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Take in theirs", "theirs")
		}, false, "main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t, map[int]string{2: rightDouble})
			r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
			from, head, err := r.Fetch(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			c.do(t, remote)
			// A mirror that never had the pull request can tell as well.
			for _, r := range []*Repo{r, {URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}} {
				to, err := r.Head(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := r.Merged(ctx, 2, head, from, to); err != nil || got != c.want {
					t.Errorf("%v, %v; want %v", got, err, c.want)
				}
				if got, err := r.Merged(ctx, 2, head, to, to); err != nil || got {
					t.Errorf("since the branch's head: %v, %v", got, err)
				}
				base, _, err := r.Fetch(ctx, 2)
				if want := git(t, remote, "rev-parse", c.base); err != nil || base != want {
					t.Errorf("checked against %s, %v; want %s", base, err, want)
				}
			}
			if got, err := r.Merged(ctx, 2, head, strings.Repeat("0", 39)+"1", from); err == nil || got {
				t.Errorf("since a commit nobody has: %v, %v", got, err)
			}
		})
	}
}

func (w *world) merged(want int) {
	w.t.Helper()
	n, err := w.worker.Merged(context.Background())
	if err != nil || n != want {
		w.t.Fatalf("Merged marked %d tasks, %v; want %d", n, err, want)
	}
}

// statusIs waits until the projection shows the task's status.
func (w *world) statusIs(task, want string) {
	w.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got := w.get("tasks/" + task)
		if got["status"] == want {
			if got["title"] == "" || got["problem"] != "p1" {
				w.t.Fatalf("task %s lost its fields: %v", task, got)
			}
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("task %s is %v, want %s", task, got["status"], want)
		}
	}
}

func update(path string, data map[string]any) dataapi.BatchWrite {
	var mask []string
	for k := range data {
		mask = append(mask, k)
	}
	return dataapi.BatchWrite{Op: "update", Path: path, Data: data, UpdateMask: mask}
}

// passed records a hand-in on a new task, whose spec has no holdout, and
// the checker's verdict that it passed on the head of main.
func (w *world) passed(who caller.Claims, task string, n int) {
	w.t.Helper()
	body := specBody(task, "")
	w.write(olivia, create("tasks/"+task, map[string]any{"problem": "p1", "title": "Double, again", "contentHash": sha(task),
		"status": "open", "createdAt": w.stamp(4)}))
	w.spec(task, "s-"+task, body)
	w.lock(task, "s-"+task, body)
	w.passedAs(who, "h-"+task, task, n)
}

// passedAs records another hand-in on a task that passed made.
func (w *world) passedAs(who caller.Claims, id, task string, n int) {
	w.t.Helper()
	body := specBody(task, "")
	w.handin(who, id, task, body, pr(n), 10+n)
	w.write(checkerToken, create("verdicts/"+id, map[string]any{"problem": "p1", "task": task, "handin": id,
		"specHash": sha(body), "outcome": "pass", "author": who.Sub, "base": git(w.t, w.remote, "rev-parse", "main"),
		"head": git(w.t, w.remote, "rev-parse", fmt.Sprintf("refs/pull/%d/head", n)), "createdAt": w.stamp(10 + n)}),
		update("handins/"+id, map[string]any{"verified": true}))
}

// Once a hand-in that passed has merged, the checker marks its task done.
// A hand-in that failed leaves its task open, though it merged.
func TestCheckerMarksMerged(t *testing.T) {
	w := newWorld(t, map[int]string{1: wrongDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	w.merged(0)
	if _, err := os.Stat(w.worker.Repo.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it fetched the branch with no hand-in to look for: %v", err)
	}
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.once(1)
	squash(t, w.remote, 1)
	w.merged(0)
	w.statusIs("t1", "open")

	pullRequest(t, w.remote, 2, rightDouble)
	w.handin(bob, "h2", "t1", body, pr(2), 11)
	w.once(1)
	w.merged(0)
	w.statusIs("t1", "open")
	squash(t, w.remote, 2)
	w.merged(1)
	w.statusIs("t1", "done")
	w.merged(0)
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// The branch has the last word: a hand-in that a person turned down leaves
// its task open until its pull request merges all the same.
func TestCheckerMarksMergedAfterANo(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.passed(alice, "t2", 1)
	w.write(olivia, create("rejections/h-t2", map[string]any{"problem": "p1", "task": "t2", "handin": "h-t2", "specHash": sha(specBody("t2", "")),
		"by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(20)}))
	w.merged(0)
	w.statusIs("t2", "open")
	squash(t, w.remote, 1)
	w.merged(1)
	w.statusIs("t2", "done")
}

// A pull request that merged before its check is checked against the commit
// it merged into, so work that is done isn't handed out again.
func TestCheckerChecksWhatMerged(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	before := git(t, w.remote, "rev-parse", "main")
	squash(t, w.remote, 1)
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)
	if v := w.get("verdicts/h1"); v["outcome"] != "pass" || v["base"] != before {
		t.Fatalf("outcome %v on %v, want a pass on %s: %v", v["outcome"], v["base"], before, v["checks"])
	}
	w.merged(1)
	w.statusIs("t1", "done")
}

// A task its owner closed stays closed, and one that changed since it was
// read waits for the next look.
func TestCheckerMarksOnlyWhatItRead(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble, 3: rightDouble})
	ctx := context.Background()
	for i, task := range []string{"t2", "t3", "t4"} {
		w.passed(alice, task, i+1)
	}
	squash(t, w.remote, 1)
	squash(t, w.remote, 2)
	git(t, w.remote, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-3")
	w.write(olivia, update("tasks/t2", map[string]any{"status": "closed"}))

	read, err := (&desk.Desk{Data: w.worker.Data}).Unmerged(ctx, "p1")
	if err != nil || len(read) != 2 || read[0].Task.Path != "tasks/t3" || read[1].Task.Path != "tasks/t4" {
		t.Fatalf("unmerged %+v, %v", read, err)
	}
	branch, err := w.worker.Repo.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("tasks/t3", map[string]any{"title": "Double, renamed"}))
	if ok, err := w.worker.merged(ctx, read[0], branch); err != nil || ok {
		t.Fatalf("marked a task that changed since: %v, %v", ok, err)
	}
	w.statusIs("t3", "open")
	w.merged(2)
	w.statusIs("t2", "closed")
	w.statusIs("t3", "done")
	w.statusIs("t4", "done")
	if w.get("tasks/t3")["title"] != "Double, renamed" {
		t.Fatalf("t3 lost its new title: %v", w.get("tasks/t3"))
	}
}

// A hand-in it can't look at, such as one on the repository the problem
// had before, is tried again later, and doesn't hold up the others. A
// branch it can't fetch, or a problem it can't read, is an error.
func TestCheckerCantLookForMerges(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.passed(alice, "t2", 1)
	w.worker.Repo.URL = "https://github.com/acme/new"
	tries := func(want int) {
		t.Helper()
		w.merged(0)
		if n := w.worker.later["handins/h-t2"].failures; n != want {
			t.Fatalf("%d tries, want %d", n, want)
		}
	}
	tries(1)
	tries(1)
	w.advance(time.Minute)
	tries(2)
	w.worker.Repo.URL = repoURL
	w.advance(time.Hour)
	w.merged(0)
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
	squash(t, w.remote, 1)
	remote := w.worker.Repo.Remote
	w.worker.Repo.Remote = filepath.Join(t.TempDir(), "gone")
	if n, err := w.worker.Merged(context.Background()); err == nil || n != 0 {
		t.Fatalf("no remote: %d, %v", n, err)
	}
	w.worker.Repo.Remote = remote
	data := w.worker.Data
	w.worker.Data = desk.Client{URL: w.url + "/nope"}
	if n, err := w.worker.Merged(context.Background()); err == nil || !strings.Contains(err.Error(), "problem p1") || n != 0 {
		t.Fatalf("no Data API: %d, %v", n, err)
	}
	w.worker.Data = data
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, err := w.worker.Merged(ctx); err == nil || n != 0 {
		t.Fatalf("stopped: %d, %v", n, err)
	}
	w.merged(1)
}
