package checker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// onMain commits a file's new content, or its end if that is empty, to the
// remote's main, and returns the commit.
func onMain(t *testing.T, remote, name, body string) string {
	t.Helper()
	change(t, remote, name, body)
	return git(t, remote, "rev-parse", "main")
}

// change commits a file's new content to the branch the remote is on, or its
// end without any.
func change(t *testing.T, remote, name, body string) {
	t.Helper()
	if body == "" {
		git(t, remote, "rm", "-q", name)
	} else {
		writeFile(t, remote, name, body)
		git(t, remote, "add", "-A")
	}
	git(t, remote, "commit", "-q", "-m", "Change "+name)
}

// onPull commits a file's new content to pull request n, and returns its head.
func onPull(t *testing.T, remote string, n int, name, body string) string {
	t.Helper()
	git(t, remote, "checkout", "-q", fmt.Sprintf("pr-%d", n))
	change(t, remote, name, body)
	head := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "update-ref", fmt.Sprintf("refs/pull/%d/head", n), head)
	git(t, remote, "checkout", "-q", "main")
	return head
}

// git says whether a pull request merges, and else which files are in the
// way, by the names they have.
func TestRepoMerges(t *testing.T) {
	ctx := context.Background()
	const odd = "calc/a \"b\"\tc.txt"
	for _, c := range []struct {
		name string
		do   func(t *testing.T, remote string)
		ok   bool
		want []string
	}{
		{"nothing since", func(*testing.T, string) {}, true, nil},
		{"another file", func(t *testing.T, r string) { onMain(t, r, "calc/half.go", "package calc\n") }, true, nil},
		{"the same change", func(t *testing.T, r string) { onMain(t, r, "calc/double.go", rightDouble) }, true, nil},
		{"the same line", func(t *testing.T, r string) { onMain(t, r, "calc/double.go", otherRight) }, false, []string{"calc/double.go"}},
		{"it is gone", func(t *testing.T, r string) { onMain(t, r, "calc/double.go", "") }, false, []string{"calc/double.go"}},
		{"several files", func(t *testing.T, r string) {
			onPull(t, r, 2, "with a space.txt", "a\n")
			onPull(t, r, 2, "größer.txt", "a\n")
			onPull(t, r, 2, odd, "a\n")
			onMain(t, r, "with a space.txt", "b\n")
			onMain(t, r, "größer.txt", "b\n")
			onMain(t, r, odd, "b\n")
			onMain(t, r, "calc/double.go", otherRight)
		}, false, []string{`"calc/a \"b\"\tc.txt"`, "calc/double.go", "größer.txt", "with a space.txt"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t, map[int]string{2: rightDouble})
			c.do(t, remote)
			r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
			base, head, err := r.Fetch(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			ok, got, err := r.Merges(ctx, base, head)
			if slices.Sort(got); err != nil || ok != c.ok || !slices.Equal(got, c.want) {
				t.Errorf("%v, %q, %v; want %v, %q", ok, got, err, c.ok, c.want)
			}
			if ok, got, err := r.Merges(ctx, base, strings.Repeat("0", 39)+"1"); err == nil || ok || got != nil {
				t.Errorf("a commit nobody has: %v, %q, %v", ok, got, err)
			}
		})
	}
}

func TestConflictsIn(t *testing.T) {
	for _, c := range []struct {
		files []string
		want  string
	}{
		{nil, "It conflicts with main."},
		{[]string{"a.go"}, "It conflicts with main in a.go."},
		{[]string{"a.go", "b.go"}, "It conflicts with main in a.go and b.go."},
		{[]string{"a", "b", "c", "d", "e", "f"}, "It conflicts with main in a, b, c, d, e and f."},
		{[]string{"a", "b", "c", "d", "e", "f", "g"}, "It conflicts with main in a, b, c, d, e and 2 other files."},
		{[]string{strings.Repeat("é", maxReason)}, "It conflicts with main in " + strings.Repeat("é", maxReason-27) + "…"},
	} {
		before := slices.Clone(c.files)
		if got := conflictsIn("main", c.files); got != c.want || !slices.Equal(c.files, before) {
			t.Errorf("%d files: %q, want %q", len(c.files), got, c.want)
		}
	}
}

func (w *world) conflicting(want int) {
	w.t.Helper()
	n, err := w.worker.Conflicting(context.Background())
	if err != nil || n != want {
		w.t.Fatalf("Conflicting put %d hand-ins back, %v; want %d", n, err, want)
	}
}

// A hand-in that passed goes back once its pull request no longer merges, on
// the second look that finds nothing new in it. Nothing is wrong with its
// change, so the same one passes again as soon as it merges.
func TestCheckerPutsBackConflicts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	w.conflicting(0)
	if _, err := os.Stat(w.worker.Repo.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it fetched the branch with no hand-in to look at: %v", err)
	}
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.conflicting(0) // it waits for its check
	w.once(1)
	onMain(t, w.remote, "calc/half.go", "package calc\n")
	w.conflicting(0)
	w.conflicting(0)
	onMain(t, w.remote, "calc/double.go", otherRight)
	w.conflicting(0)
	onMain(t, w.remote, "calc/double.go", baseDouble)
	w.conflicting(0)
	onMain(t, w.remote, "calc/double.go", otherRight)
	w.conflicting(0) // the first look since it merged again
	onPull(t, w.remote, 1, "calc/triple.go", "package calc\n")
	w.conflicting(0) // someone is at it
	w.missing("rejections/h1-conflict")
	branch := onMain(t, w.remote, "calc/half.go", "")
	w.conflicting(1)
	want := map[string]any{"problem": "p1", "task": "t1", "handin": "h1", "specHash": sha(body), "conflictsWith": branch,
		"reason": "It conflicts with main in calc/double.go.", "createdAt": w.stamp(0)}
	if got := w.get("rejections/h1-conflict"); !maps.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	w.statusIs("t1", "open")
	if got := w.live("t1"); got != "verified open checker" {
		t.Fatalf("t1 is %q in the live feed", got)
	}
	w.conflicting(0)
	w.conflicting(0)

	git(t, w.remote, "revert", "--no-edit", "main~1")
	pullRequest(t, w.remote, 2, rightDouble)
	w.handin(bob, "h2", "t1", body, pr(2), 11)
	w.once(1)
	if v := w.get("verdicts/h2"); v["outcome"] != "pass" {
		t.Fatalf("the same change again: %v", v)
	}
	w.conflicting(0)
	w.conflicting(0)
	w.missing("rejections/h2-conflict")
	squash(t, w.remote, 2)
	w.merged(1)
	w.statusIs("t1", "done")
}

// Each hand-in is looked at by itself. Its task is done all the same when a
// person merges it with the conflict resolved, whether it had gone back or
// not, and that can be reverted like any other.
func TestCheckerPutsBackOnlyConflicts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 3: rightDouble, 4: rightDouble})
	git(t, w.remote, "branch", "pr-2")
	onPull(t, w.remote, 2, "calc/half.go", "package calc\n")
	w.passed(alice, "t2", 1)
	w.passedAs(bob, "refused", "t2", 1)
	w.write(olivia, create("rejections/refused", map[string]any{"problem": "p1", "task": "t2", "handin": "refused", "specHash": sha(specBody("t2", "")),
		"by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(20)}))
	w.get("rejections/refused")
	w.passedAs(bob, "merges", "t2", 2)
	w.passed(alice, "t3", 3)
	w.passed(bob, "t4", 4)
	onMain(t, w.remote, "calc/double.go", otherRight)
	w.conflicting(0)
	// Someone merges t3's by hand, before the checker has seen that.
	commit(t, w.remote, "Double doubles, by hand (#3)")
	w.conflicting(2)
	for id, back := range map[string]bool{"h-t2": true, "refused": false, "merges": false, "h-t3": false, "h-t4": true} {
		if !back {
			w.missing("rejections/" + id + "-conflict")
		} else if r := w.get("rejections/" + id + "-conflict"); r["conflictsWith"] != git(t, w.remote, "rev-parse", "main") {
			t.Errorf("%s: %v", id, r)
		}
	}
	w.merged(1)
	w.statusIs("t3", "done")
	commit(t, w.remote, "Double doubles, by hand (#4)")
	w.merged(1)
	w.statusIs("t4", "done")
	w.takeOut("It broke sign-in.", "")
	w.reverted(1)
	w.statusIs("t4", "open")
	if r := w.get("rejections/h-t4"); r["reason"] != "It broke sign-in." || r["commit"] != git(t, w.remote, "rev-parse", "main") {
		t.Fatalf("the revert's record is %v", r)
	}
	w.reverted(0)
}

// One that it can't look at doesn't hold up the others, and keeps what the
// last look saw. A problem that it can't read is an error.
func TestCheckerCantLookForConflicts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: rightDouble})
	w.passed(alice, "t2", 1)
	w.passed(bob, "t3", 2)
	onMain(t, w.remote, "calc/double.go", otherRight)
	w.conflicting(0)
	git(t, w.remote, "update-ref", "-d", "refs/pull/1/head")
	w.conflicting(1)
	w.missing("rejections/h-t2-conflict")
	git(t, w.remote, "update-ref", "refs/pull/1/head", "pr-1")
	w.worker.Repo.URL = "https://github.com/acme/new"
	w.conflicting(0)
	w.worker.Repo.URL = repoURL

	ctx := context.Background()
	un, err := (&desk.Desk{Data: w.worker.Data}).Unmerged(ctx, "p1")
	if err != nil || len(un) != 2 || un[0].Rejected != nil || un[1].Rejected == nil {
		t.Fatalf("unmerged %+v, %v", un, err)
	}
	head := git(t, w.remote, "rev-parse", "pr-1")
	w.write(olivia, update("tasks/t2", map[string]any{"status": "closed"}))
	if h, ok, err := w.worker.conflicting(ctx, un[0], head); err == nil || !strings.Contains(err.Error(), "put tasks/t2 back") || h != "" || ok {
		t.Fatalf("a task its owner closed: %q, %v, %v", h, ok, err)
	}
	w.write(olivia, update("tasks/t2", map[string]any{"status": "open"}))
	w.conflicting(1)
	if h, ok, err := w.worker.conflicting(ctx, un[0], head); err != nil || h != "" || ok {
		t.Fatalf("one that was put back meanwhile: %q, %v, %v", h, ok, err)
	}
	w.worker.Data = desk.Client{URL: w.url + "/nope"}
	if n, err := w.worker.Conflicting(ctx); err == nil || !strings.Contains(err.Error(), "problem p1") || n != 0 {
		t.Fatalf("no Data API: %d, %v", n, err)
	}
}
