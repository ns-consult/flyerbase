package checker

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

func (w *world) reverted(want int) {
	w.t.Helper()
	n, err := w.worker.Reverted(context.Background())
	if err != nil || n != want {
		w.t.Fatalf("Reverted found %d tasks, %v; want %d", n, err, want)
	}
}

// takeOut reverts the last commit on the remote's main and returns the
// revert's id. When date isn't empty, that is when it says it was made.
func (w *world) takeOut(why, date string) string {
	w.t.Helper()
	id := git(w.t, w.remote, "rev-parse", "main")
	subject := git(w.t, w.remote, "show", "-s", "--format=%s", id)
	git(w.t, w.remote, "revert", "--no-commit", id)
	w.t.Setenv("GIT_COMMITTER_DATE", date)
	commit(w.t, w.remote, `Revert "`+subject+"\"\n\nThis reverts commit "+id+".\n\n"+why)
	w.t.Setenv("GIT_COMMITTER_DATE", "")
	return git(w.t, w.remote, "rev-parse", "main")
}

// Work that the branch reverts takes its task back to the desk, with the
// reason the revert gives. The same change can't pass again, but the branch
// can take it back in. A person who marks the task done after the revert has
// the last word.
func TestCheckerTakesBackReverted(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	w.reverted(0)
	if _, err := os.Stat(w.worker.Repo.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it fetched the branch with no hand-in to look for: %v", err)
	}
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.once(1)
	w.reverted(0)
	squash(t, w.remote, 1)
	w.merged(1)
	w.statusIs("t1", "done")
	w.reverted(0)
	w.missing("rejections/h1")

	// Someone made the revert an hour ago, and pushed it only now, after the
	// task was marked done.
	revert := w.takeOut("Guests couldn't sign in.", time.Now().Add(-time.Hour).Format(time.RFC3339))
	w.reverted(1)
	w.statusIs("t1", "open")
	want := map[string]any{"problem": "p1", "task": "t1", "handin": "h1", "specHash": sha(body), "commit": revert,
		"reason": "Guests couldn't sign in.", "createdAt": w.stamp(0)}
	if got := w.get("rejections/h1"); !maps.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if got := w.live("t1"); got != "merged open checker" {
		t.Fatalf("t1 is %q in the live feed", got)
	}
	w.reverted(0)
	w.merged(0)
	w.write(olivia, update("tasks/t1", map[string]any{"status": "done"}))
	w.reverted(0)
	w.statusIs("t1", "done")
	w.write(olivia, update("tasks/t1", map[string]any{"status": "open"}))

	w.handin(bob, "h2", "t1", body, pr(2), 11)
	w.once(1)
	v := w.get("verdicts/h2")
	if passed, detail := checks(t, v); v["outcome"] != "fail" || passed[CheckKnownFake] ||
		detail[CheckKnownFake] != "this change was merged before, and then reverted: Guests couldn't sign in." {
		t.Fatalf("the same change again: %v, %v", passed, detail)
	}
	git(t, w.remote, "revert", "--no-edit", "HEAD")
	w.reverted(0)
	w.merged(1)
	w.statusIs("t1", "done")
	w.takeOut("Still no guests.", "")
	w.reverted(1)
	w.statusIs("t1", "open")
	if got := w.get("rejections/h1"); !maps.Equal(got, want) {
		t.Fatalf("the first revert's record is now %v", got)
	}
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// A task stays done as long as the work of one of its hand-ins stands. One
// that never merged does nothing for that.
func TestCheckerTakesBackWhatIsGone(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble, 3: rightDouble})
	w.passed(alice, "t2", 1)
	w.passedAs(bob, "second", "t2", 2)
	w.passedAs(bob, "third", "t2", 3)
	git(t, w.remote, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
	commit(t, w.remote, "Double doubles (#1)")
	w.merged(1)
	w.statusIs("t2", "done")
	w.takeOut("", "")
	w.reverted(1)
	w.reverted(0)
	w.statusIs("t2", "done")
	if r := w.get("rejections/h-t2"); r["reason"] != "The commit that reverted it doesn't say why." {
		t.Fatalf("the first one's record %v", r)
	}
	w.missing("rejections/second")
	git(t, w.remote, "revert", "--no-edit", "-m", "1", "main~2")
	w.reverted(1)
	w.statusIs("t2", "open")
	if r := w.get("rejections/second"); r["commit"] != git(t, w.remote, "rev-parse", "main") {
		t.Fatalf("the second one's record %v", r)
	}
	w.missing("rejections/third")
}

// Work reverted before anyone marked its task done never counts. A person's
// no from before the merge stays as they wrote it, and the task goes back
// all the same.
func TestCheckerTakesBackAfterANo(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble})
	w.passed(alice, "t2", 1)
	w.passed(bob, "t3", 2)
	squash(t, w.remote, 1)
	w.takeOut("Too slow.", "")
	w.merged(0)
	w.reverted(1)
	w.statusIs("t2", "open")
	if r := w.get("rejections/h-t2"); r["reason"] != "Too slow." {
		t.Fatalf("the record %v", r)
	}

	w.write(olivia, create("rejections/h-t3", map[string]any{"problem": "p1", "task": "t3", "handin": "h-t3", "specHash": sha(specBody("t3", "")),
		"by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(20)}))
	squash(t, w.remote, 2)
	w.merged(1)
	w.reverted(0)
	w.statusIs("t3", "done")
	w.takeOut("As I said.", "")
	w.reverted(1)
	w.statusIs("t3", "open")
	if r := w.get("rejections/h-t3"); r["by"] != "olivia" || r["reason"] != "it only suits the tests" || r["commit"] != nil {
		t.Fatalf("olivia's no is now %v", r)
	}
	w.reverted(0)
}

// After the warranty, a task that is done stays done, and so does one that
// its owner closed. One that nobody marked done has no such end.
func TestCheckerWarranty(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble, 3: rightDouble})
	w.passed(alice, "t2", 1)
	w.passed(alice, "t3", 2)
	w.passed(alice, "t4", 3)
	for n := 1; n <= 3; n++ {
		commit(t, w.remote, "Double doubles (#"+string(rune('0'+n))+")")
	}
	w.write(olivia, update("tasks/t3", map[string]any{"status": "closed"}))
	w.merged(2)
	w.write(olivia, update("tasks/t4", map[string]any{"status": "open"}))
	for n := 1; n <= 3; n++ {
		commit(t, w.remote, "Take it out\n\nReverts #"+string(rune('0'+n)))
	}
	w.advance(time.Since(w.now()) + Warranty + time.Minute)
	w.reverted(1)
	w.statusIs("t2", "done")
	w.statusIs("t3", "closed")
	w.missing("rejections/h-t2")
	w.missing("rejections/h-t3")
	if r := w.get("rejections/h-t4"); r["reason"] != "Take it out" {
		t.Fatalf("t4's record %v", r)
	}
	w.advance(-time.Hour)
	w.reverted(1)
	w.statusIs("t2", "open")
	w.missing("rejections/h-t3")
}

// A task that changed since it was read waits for the next look, and so does
// one with a hand-in that was turned down since.
func TestCheckerTakesBackOnlyWhatItRead(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	ctx := context.Background()
	w.passed(alice, "t2", 1)
	squash(t, w.remote, 1)
	w.merged(1)
	w.statusIs("t2", "done")
	w.takeOut("Too slow.", "")
	read, err := (&desk.Desk{Data: w.worker.Data}).Passed(ctx, "p1", w.now())
	if err != nil || len(read) != 1 || read[0].Rejected != nil {
		t.Fatalf("passed %+v, %v", read, err)
	}
	branch, err := w.worker.Repo.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.write(olivia, update("tasks/t2", map[string]any{"title": "Double, renamed"}))
	if ok, err := w.worker.reverted(ctx, read, branch); err != nil || ok {
		t.Fatalf("took back a task that changed since: %v, %v", ok, err)
	}
	w.missing("rejections/h-t2")
	w.reverted(1)
	w.statusIs("t2", "open")
	if w.get("tasks/t2")["title"] != "Double, renamed" {
		t.Fatalf("t2 lost its new title: %v", w.get("tasks/t2"))
	}
	if ok, err := w.worker.reverted(ctx, read, branch); err != nil || ok {
		t.Fatalf("recorded a revert twice: %v, %v", ok, err)
	}
}

// A hand-in it can't look at puts its task off, and doesn't hold up the
// others. A branch it can't fetch, or a problem it can't read, is an error.
func TestCheckerCantLookForReverts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble})
	commit(t, w.remote, "Gone with the next push")
	w.passed(alice, "t2", 1)
	git(t, w.remote, "reset", "-q", "--hard", "HEAD~1")
	w.passed(alice, "t3", 2)
	squash(t, w.remote, 2)
	w.takeOut("Too slow.", "")
	waits := func(t2, t3 int) {
		t.Helper()
		if l := w.worker.later; l["tasks/t2"].failures != t2 || l["tasks/t3"].failures != t3 || len(l) != min(t2, 1)+min(t3, 1) {
			t.Fatalf("waiting on %v; want %d and %d failures", l, t2, t3)
		}
	}
	// Both are on the repository the problem had before.
	w.worker.Repo.URL = "https://github.com/acme/new"
	w.reverted(0)
	w.reverted(0)
	waits(1, 1)
	w.worker.Repo.URL = repoURL
	w.advance(time.Minute)
	w.reverted(1)
	w.statusIs("t3", "open")
	waits(2, 0)
	w.advance(time.Hour)
	remote := w.worker.Repo.Remote
	w.worker.Repo.Remote = filepath.Join(t.TempDir(), "gone")
	if n, err := w.worker.Reverted(context.Background()); err == nil || n != 0 {
		t.Fatalf("no remote: %d, %v", n, err)
	}
	w.worker.Repo.Remote = remote
	w.worker.Data = desk.Client{URL: w.url + "/nope"}
	if n, err := w.worker.Reverted(context.Background()); err == nil || !strings.Contains(err.Error(), "problem p1") || n != 0 {
		t.Fatalf("no Data API: %d, %v", n, err)
	}
}
