package checker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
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

// rebase merges pull request n into the remote's main as GitHub's "Rebase and
// merge" does, each of its commits by itself.
func rebase(t *testing.T, remote string, n int) {
	t.Helper()
	pick(t, remote, fmt.Sprintf("main..pr-%d", n))
}

// pick makes commits once more, by their authors and with their messages, but
// with another committer and so with other ids, even within the same second.
func pick(t *testing.T, remote, commits string) {
	t.Helper()
	cmd := exec.Command("git", "-C", remote, "-c", "commit.gpgsign=false", "cherry-pick", commits)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cherry-pick %s: %v\n%s", commits, err, out)
	}
}

// squashAs merges pull request n into the remote's main as one commit with
// this message.
func squashAs(t *testing.T, remote string, n int, message string) {
	t.Helper()
	git(t, remote, "merge", "-q", "--squash", fmt.Sprintf("pr-%d", n))
	commit(t, remote, message)
}

// pushOver has pull request n start over from another commit, with these on
// it.
func pushOver(t *testing.T, remote string, n int, from string, commits ...string) {
	t.Helper()
	git(t, remote, "checkout", "-q", "--detach", from)
	for _, c := range commits {
		pick(t, remote, c)
	}
	head := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "update-ref", fmt.Sprintf("refs/pull/%d/head", n), head)
	git(t, remote, "branch", "-q", "-f", fmt.Sprintf("pr-%d", n), head)
	git(t, remote, "checkout", "-q", "main")
}

// A pull request has merged when the branch has its commit, or a commit of
// the branch's own that says it is the pull request, or all that it changes.
// One that has is checked against the commit it merged into.
func TestRepoMerged(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		pull func(t *testing.T, remote string) // what the pull request has besides, when it is checked
		do   func(t *testing.T, remote string) // what happens after that
		want bool
		base string // what Fetch checks it against after that
	}{
		{"nothing since", nil, func(*testing.T, string) {}, false, "main"},
		{"other work", nil, func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			commit(t, r, "Quadruple (#22)")
			commit(t, r, "Halve (#20)")
		}, false, "main"},
		{"a squash merge", nil, func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			squash(t, r, 2)
			commit(t, r, "More")
		}, true, "main~2"},
		{"a merge", nil, func(t *testing.T, r string) {
			commit(t, r, "Triple (#12)")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
			commit(t, r, "More")
		}, true, "main~2"},
		{"a merge after more commits on it", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "pr-2")
			commit(t, r, "A comment")
			git(t, r, "update-ref", "refs/pull/2/head", "pr-2")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
		}, true, "main~1"},
		// Nothing says where the branch was before, so it changes nothing.
		{"a fast forward", nil, func(t *testing.T, r string) { git(t, r, "merge", "-q", "--ff-only", "pr-2") }, true, "main"},
		{"named in passing", nil, func(t *testing.T, r string) {
			commit(t, r, "Follow up on (#2) with a test")
			commit(t, r, "Triple (#12)\n\nAfter (#2)")
			commit(t, r, `Revert "Double doubles (#2)"`)
		}, false, "main"},
		{"pushed over with another history", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "--orphan", "new")
			commit(t, r, "Start over (#2)")
			git(t, r, "update-ref", "refs/pull/2/head", "new")
			git(t, r, "checkout", "-q", "main")
		}, false, "main"},
		{"another repository's", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "-b", "theirs")
			commit(t, r, "Theirs (#2)")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Take in theirs", "theirs")
		}, false, "main"},
		// A release's commits say what they are, but that may be anyone's.
		{"another repository's, with a line of a release", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "-b", "theirs")
			commit(t, r, "Theirs (#2)\n\n"+beta.ChangeLine("h2"))
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Take in theirs", "theirs")
		}, false, "main"},
		{"a rebase", nil, func(t *testing.T, r string) { rebase(t, r, 2) }, true, "main~1"},
		{"a rebase onto other work, and more since", func(t *testing.T, r string) {
			onPull(t, r, 2, "calc/half.go", "package calc\n")
			onPull(t, r, 2, "calc/third.go", "package calc\n")
		}, func(t *testing.T, r string) {
			onMain(t, r, "calc/triple.go", "package calc\n")
			rebase(t, r, 2)
			onMain(t, r, "calc/triple.go", "")
			onMain(t, r, "calc/half.go", "")
		}, true, "main~5"},
		{"a rebase, and the same line changed since", nil, func(t *testing.T, r string) {
			rebase(t, r, 2)
			onMain(t, r, "calc/double.go", otherRight)
		}, true, "main~2"},
		// The number of an issue, or of whatever else.
		{"a rebase of a commit with a number", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "pr-2")
			git(t, r, "commit", "-q", "--amend", "-m", "Double doubles (#7)")
			git(t, r, "update-ref", "refs/pull/2/head", "pr-2")
			git(t, r, "checkout", "-q", "main")
		}, func(t *testing.T, r string) { rebase(t, r, 2) }, true, "main~1"},
		{"a rebase whose last commit takes some of it back", func(t *testing.T, r string) {
			onPull(t, r, 2, "calc/half.go", "package calc\n")
			onPull(t, r, 2, "calc/half.go", "")
		}, func(t *testing.T, r string) { rebase(t, r, 2) }, true, "main~3"},
		{"a rebase of a file named like a pattern", func(t *testing.T, r string) { onPull(t, r, 2, ":(glob)calc/[a].txt", "a\n") },
			func(t *testing.T, r string) { rebase(t, r, 2) }, true, "main~2"},
		{"a rebase of a great many files", func(t *testing.T, r string) {
			for i := range maxPaths {
				writeFile(t, r, fmt.Sprintf("calc/testdata/%d.txt", i), "a\n")
			}
			onPull(t, r, 2, "calc/half.go", "package calc\n")
		}, func(t *testing.T, r string) { rebase(t, r, 2) }, true, "main~2"},
		{"a rebase of only some of it", func(t *testing.T, r string) { onPull(t, r, 2, "calc/half.go", "package calc\n") }, func(t *testing.T, r string) {
			pick(t, r, "pr-2~1")
		}, false, "main"},
		// Merging it would leave that file as the branch has it, in conflict.
		{"some of it, and a new version of the file that the rest deletes", func(t *testing.T, r string) { onPull(t, r, 2, "go.mod", "") }, func(t *testing.T, r string) {
			pick(t, r, "pr-2~1")
			onMain(t, r, "go.mod", "module example.com/calc\n\ngo 1.25\n")
		}, false, "main"},
		{"a rebase by hand, and then a merge", nil, func(t *testing.T, r string) {
			onMain(t, r, "calc/triple.go", "package calc\n")
			git(t, r, "checkout", "-q", "-b", "newer")
			rebase(t, r, 2)
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "newer")
		}, true, "main~1"},
		{"a squash merge under a title of its own", func(t *testing.T, r string) { onPull(t, r, 2, "calc/half.go", "package calc\n") }, func(t *testing.T, r string) {
			squashAs(t, r, 2, "Twice a number is that number and itself")
			commit(t, r, "More")
		}, true, "main~2"},
		{"a commit of it, and a squash merge of the rest", func(t *testing.T, r string) { onPull(t, r, 2, "calc/half.go", "package calc\n") }, func(t *testing.T, r string) {
			pick(t, r, "pr-2~1")
			squashAs(t, r, 2, "Halve, too")
		}, true, "main~2"},
		{"a rebase after more commits on it", nil, func(t *testing.T, r string) {
			onPull(t, r, 2, "calc/double.go", otherRight)
			rebase(t, r, 2)
		}, true, "main~2"},
		{"a squash merge under a title of its own, after more commits on it", nil, func(t *testing.T, r string) {
			onPull(t, r, 2, "calc/half.go", "package calc\n")
			squashAs(t, r, 2, "Twice a number is that number and itself")
		}, true, "main~1"},
		{"a rebase of what it was pushed over with", nil, func(t *testing.T, r string) {
			onMain(t, r, "calc/triple.go", "package calc\n")
			pushOver(t, r, 2, "main", "pr-2")
			onMain(t, r, "calc/triple.go", "")
			rebase(t, r, 2)
		}, true, "main~1"},
		{"a merge of what it was pushed over with", nil, func(t *testing.T, r string) {
			pushOver(t, r, 2, "main")
			onPull(t, r, 2, "calc/double.go", otherRight)
			git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #2 from al/double", "pr-2")
		}, true, "main~1"},
		{"a rebase, and it is gone", nil, func(t *testing.T, r string) {
			rebase(t, r, 2)
			git(t, r, "update-ref", "-d", "refs/pull/2/head")
		}, true, ""},
		// Its work isn't on the branch, whatever its agent makes of it now.
		{"pushed over with a copy of what the branch got", nil, func(t *testing.T, r string) {
			onMain(t, r, "calc/triple.go", "package calc\n")
			pushOver(t, r, 2, "main~1", "main")
		}, false, "main~1"},
		{"the same change, in another pull request", nil, func(t *testing.T, r string) { squashAs(t, r, 2, "Double doubles (#12)") }, false, "main"},
		{"the same change, in another pull request, gone and back", nil, func(t *testing.T, r string) {
			squashAs(t, r, 2, "Double doubles (#12)")
			onMain(t, r, "calc/double.go", otherRight)
			git(t, r, "revert", "--no-edit", "HEAD")
			git(t, r, "revert", "--no-edit", "HEAD")
			git(t, r, "revert", "--no-edit", "HEAD")
		}, false, "main"},
		{"the same change, in someone's merge", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "-b", "theirs")
			squashAs(t, r, 2, "Double, my way")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Take in theirs", "theirs")
			// What touches the same file afterwards isn't it, either.
			onMain(t, r, "calc/double.go", "// Package calc calculates.\n"+rightDouble)
		}, false, "main"},
		{"the same change, taken out and in again by its title", nil, func(t *testing.T, r string) {
			squashAs(t, r, 2, "Double doubles (#12)")
			for _, message := range []string{`Revert "Double doubles"`, `Reapply "Double doubles"`} {
				git(t, r, "revert", "--no-commit", "HEAD")
				commit(t, r, message)
			}
		}, false, "main"},
		{"the same change, in a history of its own", nil, func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "--orphan", "new", "pr-2")
			commit(t, r, "Start over")
			onMain(t, r, "calc/double.go", otherRight)
			git(t, r, "merge", "-q", "--allow-unrelated-histories", "-s", "ours", "-m", "Take in the old one", "main")
			git(t, r, "branch", "-f", "main", "new")
			git(t, r, "checkout", "-q", "main")
		}, false, "main"},
		{"nothing in it", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "pr-2")
			git(t, r, "reset", "-q", "--hard", "main")
			commit(t, r, "Nothing")
			git(t, r, "update-ref", "refs/pull/2/head", "pr-2")
			git(t, r, "checkout", "-q", "main")
		}, func(t *testing.T, r string) { commit(t, r, "More") }, false, "main"},
		{"it is gone", nil, func(t *testing.T, r string) {
			git(t, r, "update-ref", "-d", "refs/pull/2/head")
			commit(t, r, "More")
		}, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t, map[int]string{2: rightDouble})
			if c.pull != nil {
				c.pull(t, remote)
			}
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
				if c.base == "" {
					if !errors.Is(err, ErrNoPullRequest) {
						t.Errorf("checked against %s, %v", base, err)
					}
					continue
				}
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

// A commit that a pull request was pushed over with another may be gone. Then
// nothing can tell whether the branch has its work, unless the branch says so.
func TestRepoMergedGone(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, map[int]string{2: rightDouble})
	from := git(t, remote, "rev-parse", "main")
	commit(t, remote, "More")
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	gone := strings.Repeat("0", 39) + "1"
	merged := func(want bool) {
		t.Helper()
		to, err := r.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := r.Merged(ctx, 2, gone, from, to); err != nil || got != want {
			t.Fatalf("%v, %v; want %v", got, err, want)
		}
	}
	merged(false)
	squash(t, remote, 2)
	merged(true)
	// Any other trouble is tried again.
	onMain(t, remote, "calc/triple.go", "package calc\n")
	to, err := r.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.Remote = filepath.Join(t.TempDir(), "nowhere")
	if got, err := r.Merged(ctx, 3, gone, from, to); err == nil || got {
		t.Fatalf("with no way to the repository: %v, %v", got, err)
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
	w.ready(task)
	w.passedAs(who, "h-"+task, task, n)
}

// ready makes a new task with a locked spec that has no holdout.
func (w *world) ready(task string) {
	w.t.Helper()
	body := specBody(task, "")
	w.write(olivia, create("tasks/"+task, map[string]any{"problem": "p1", "title": "Double, again", "contentHash": sha(task),
		"status": "open", "createdAt": w.stamp(4)}))
	w.spec(task, "s-"+task, body)
	w.lock(task, "s-"+task, body)
}

// passedAs records another hand-in on a task that passed made.
func (w *world) passedAs(who caller.Claims, id, task string, n int) {
	w.t.Helper()
	w.passedOn(who, id, task, n, "main")
}

// passedOn records a hand-in on a task that ready made, and that it passed on a
// commit.
func (w *world) passedOn(who caller.Claims, id, task string, n int, on string) {
	w.t.Helper()
	body := specBody(task, "")
	w.handin(who, id, task, body, pr(n), 10+n)
	v := map[string]any{"problem": "p1", "task": task, "handin": id, "specHash": sha(body), "outcome": "pass", "author": who.Sub, "createdAt": w.stamp(10 + n)}
	if err := verdictFields(v, &problems.Verdict{Problem: "p1", Task: task, Passed: true, Base: git(w.t, w.remote, "rev-parse", on),
		Head: git(w.t, w.remote, "rev-parse", fmt.Sprintf("refs/pull/%d/head", n)), Runner: problems.Runner{Kind: "local"}}); err != nil {
		w.t.Fatal(err)
	}
	w.write(checkerToken, create("verdicts/"+id, v), update("handins/"+id, map[string]any{"verified": true}))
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

// A person who rebases a pull request onto the branch merges it like any
// other. It isn't one that no longer merges, though a later change to the
// same lines is in its way, and its work can be reverted.
func TestCheckerMarksRebased(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	onPull(t, w.remote, 1, "calc/half.go", "package calc\n")
	w.passed(alice, "t2", 1)
	w.merged(0)
	rebase(t, w.remote, 1)
	onMain(t, w.remote, "calc/double.go", otherRight)
	w.conflicting(0)
	w.conflicting(0)
	w.missing("rejections/h-t2-conflict")
	w.statusIs("t2", "open")
	w.merged(1)
	w.statusIs("t2", "done")
	w.takeOut("The other way was fine.", "")
	w.reverted(0)
	git(t, w.remote, "revert", "--no-edit", "main~2", "main~3")
	w.reverted(1)
	w.statusIs("t2", "open")
	if r := w.get("rejections/h-t2"); r["commit"] != git(t, w.remote, "rev-parse", "main") {
		t.Fatalf("the record %v", r)
	}
}

// The checker looks at a pull request once for each new commit of the
// branch, not on every round, and fetches what it checked if a new mirror
// doesn't have it.
func TestCheckerLooksOnce(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble})
	w.passed(alice, "t2", 1)
	log := filepath.Join(t.TempDir(), "log")
	w.worker.Repo.Git = filepath.Join(filepath.Dir(log), "git")
	if err := os.WriteFile(w.worker.Repo.Git, []byte("#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec git \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fetched := regexp.MustCompile(`(?m) fetch .* [0-9a-f]{40}$`)
	so := func(looks, fetches, merges int) {
		t.Helper()
		w.merged(0)
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		said := string(b)
		if l, f, m := strings.Count(said, " diff-tree "), len(fetched.FindAllString(said, -1)), strings.Count(said, " merge-tree "); l != looks || f != fetches || m != merges {
			t.Fatalf("so far %d looks, %d fetches and %d merges, want %d, %d and %d:\n%s", l, f, m, looks, fetches, merges, said)
		}
	}
	so(0, 0, 0) // the branch has nothing since the check
	commit(t, w.remote, "More")
	so(1, 1, 0)
	so(1, 1, 0)
	w.passed(bob, "t3", 2)
	so(1, 1, 0)
	// Only this one touches a file that the pull requests change.
	onMain(t, w.remote, "calc/double.go", otherRight)
	commit(t, w.remote, "And more")
	so(3, 2, 2)
	so(3, 2, 2)
}

// A pull request that merged before its check is checked against the commit
// it merged into, so work that is done isn't handed out again.
func TestCheckerChecksWhatMerged(t *testing.T) {
	for name, merge := range map[string]func(*testing.T, string, int){"squashed": squash, "rebased": rebase} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, map[int]string{1: rightDouble})
			before := git(t, w.remote, "rev-parse", "main")
			merge(t, w.remote, 1)
			w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
			w.once(1)
			if v := w.get("verdicts/h1"); v["outcome"] != "pass" || v["base"] != before {
				t.Fatalf("outcome %v on %v, want a pass on %s: %v", v["outcome"], v["base"], before, v["checks"])
			}
			w.merged(1)
			w.statusIs("t1", "done")
		})
	}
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
