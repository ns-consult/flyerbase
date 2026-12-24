package checker

import (
	"context"
	"fmt"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta/job"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// The job that keeps the branch, the desk and the checker, all as they are, with a
// stand-in for GitHub alone: what passed gets on the branch and out with a release, and
// what can't be there is back with its agent, with the reason.
func TestCheckerAndTheJob(t *testing.T) {
	t.Parallel()
	ctx, w := context.Background(), newWorld(t, nil)
	w.collects()

	hub := &githubtest.Hub{Name: "acme/calc", Token: "secret", Now: w.now, Git: func(args ...string) string { return git(t, w.remote, args...) },
		Fails: func(commit string) []string { // nobody can tell from the files that these two don't go together
			if has := git(t, w.remote, "ls-tree", "-r", "--name-only", commit); strings.Contains(has, "half.go") && strings.Contains(has, "quarter.go") {
				return []string{"TestHalf"}
			}
			return nil
		}}
	hub.Test("push", "main", git(t, w.remote, "rev-parse", "main"))
	api := httptest.NewServer(hub)
	defer api.Close()
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, w.remote, "clone", "-q", ".", clone)
	var said []string
	j := job.Job{Problem: "p1", Repository: hub.Name, Dir: clone, Remote: w.remote, Main: "main", CI: "ci.yml", API: api.URL, Token: hub.Token,
		Every: 6 * time.Hour, Now: w.now, Say: func(line string) { said = append(said, line) },
		Changes: func(ctx context.Context) (desk.Changes, error) {
			w.latest("tasks") // the desk may be a moment behind what the checker wrote
			return (&desk.Desk{Data: w.reader, Now: w.now}).Changes(ctx, as(w.url, alice), desk.Caller{Person: "alice"}, "p1")
		}}
	defer func() {
		if t.Failed() {
			t.Logf("the job said last:\n%s", strings.Join(said, "\n"))
		}
	}()
	// settle lets the CI, the checker and the job take turns until nothing moves.
	settle := func() {
		t.Helper()
		for range 20 {
			hub.Finish()
			n, err := w.worker.Merged(ctx)
			if err != nil {
				t.Fatal(err)
			}
			w.advance(time.Minute)
			was := slices.Clone(said)
			said = nil
			if _, err := j.Run(ctx); err != nil {
				t.Fatalf("the job: %v", err)
			}
			if n == 0 && !hub.Busy() && slices.Equal(said, was) {
				return
			}
		}
		t.Fatal("it never settles")
	}
	// passed has pull request n pass on a commit, for a task of its own.
	passed := func(n int, on, name, body string) {
		t.Helper()
		task := fmt.Sprintf("t%d", n)
		work := offer(t, w.remote, n, on, name, body)
		w.ready(task)
		w.passedOn(alice, "h"+task, task, n, on)
		hub.Open(n, "pr-"+task, work.Head, "Work on "+task)
	}
	// request is the open release request, which has to bring these tasks' changes.
	request := func(tasks string) *githubtest.Pull {
		t.Helper()
		var got []string
		for l := range strings.Lines(git(t, w.remote, "log", "--reverse", "--format=%(trailers:key=Flyerbase-Change,valueonly)", "main..beta-release")) {
			if l = strings.TrimSpace(l); l != "" {
				got = append(got, strings.TrimPrefix(l, "h"))
			}
		}
		for _, p := range hub.Pulls {
			if p.Head.Ref == "beta-release" && p.State == "open" && !p.Draft && strings.Join(got, " ") == tasks {
				return p
			}
		}
		t.Fatalf("no release request is ready for %q, only for %q", tasks, got)
		return nil
	}
	rejected := func(path string, want map[string]any) {
		t.Helper()
		got := maps.Clone(w.get("rejections/" + path))
		maps.DeleteFunc(got, func(k string, _ any) bool {
			return !slices.Contains([]string{"reason", "broke", "conflictsWith", "commit"}, k)
		})
		if at := str(got, "conflictsWith"); at != "" && git(t, w.remote, "merge-base", at, "beta") == at {
			got["conflictsWith"] = "beta"
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("rejections/%s says\n%v\nwant\n%v", path, got, want)
		}
	}

	// The checker's own verdict on the first, and what it would say of the others.
	head := pullRequest(t, w.remote, 2, rightDouble)
	w.ready("t2")
	w.handin(alice, "ht2", "t2", specBody("t2", ""), pr(2), 12)
	w.once(1)
	hub.Open(2, "pr-t2", head, "Work on t2")
	passed(3, "main", "calc/half.go", halfDouble)
	settle()
	w.tasksAre("done done")
	w.branchHas("ht2 ht3")
	request("t2 t3")

	// One doesn't merge with what is there, one breaks it, and one builds on it.
	passed(4, "main", "calc/double.go", otherRight)
	passed(5, "main", "calc/quarter.go", "package calc\n\nfunc Quarter(n int) int { return n / 4 }\n")
	passed(6, "beta", "calc/double.go", thirdRight)
	settle()
	w.tasksAre("done done open open done")
	w.branchHas("ht2 ht3 ht6")
	rejected("ht4-conflict", map[string]any{"reason": "It conflicts with the change for t2 (#2) in calc/double.go.", "conflictsWith": "beta"})
	rejected("ht5-broke", map[string]any{"reason": "With it on beta this fails: Go tests: TestHalf. Without it, that passes.", "broke": []any{"Go tests: TestHalf"}})
	if c := w.latest("branches")["p1"]["changes"].([]any)[2].(map[string]any); fmt.Sprint(c["needs"]) != "[t2]" {
		t.Fatalf("t6 needs %v", c["needs"])
	}

	// A person has t2 wait, and with it what builds on it. The rest is released.
	p := request("t2 t3 t6")
	p.Body = strings.Replace(p.Body, "- [x] **Double, again** (#2)", "- [ ] **Double, again** (#2)", 1)
	settle()
	request("t3")
	releases["rebase"](t, w.remote, "beta-release")
	hub.Merged(p)
	half := git(t, w.remote, "rev-parse", "main")
	settle()
	w.tasksAre("done released open open done")
	w.branchHas("ht2 ht6")
	if got := w.get("tasks/t3")["released"]; got != half {
		t.Fatalf("t3 was released with %v, want %s", got, half)
	}
	if hub.Pulls[3].State != "closed" || hub.Pulls[2].State != "open" {
		t.Fatalf("pull request 3 is %s, and 2 is %s", hub.Pulls[3].State, hub.Pulls[2].State)
	}

	// The next release brings the rest. The first one is taken back, and made again.
	p = request("t2 t6")
	releases["squash"](t, w.remote, "beta-release")
	hub.Merged(p)
	settle()
	w.tasksAre("released released open open released")
	w.branchHas("")
	revert(t, w.remote, half)
	w.merged(1)
	w.tasksAre("released open open open released")
	w.branchHas("ht3") // as long as it is built on what has that
	hub.Test("push", "main", git(t, w.remote, "rev-parse", "main"))
	settle()
	w.branchHas("")
	rejected("ht3", map[string]any{"reason": noWhy, "commit": git(t, w.remote, "rev-parse", "main")})
	offer(t, w.remote, 7, "beta", "calc/half.go", halfDouble+"\nfunc AlsoHalf(n int) int { return Half(n) }\n")
	w.passedOn(bob, "h3b", "t3", 7, "beta")
	hub.Open(7, "pr-7", git(t, w.remote, "rev-parse", "refs/pull/7/head"), "Again")
	settle()
	w.tasksAre("released done open open released")
	w.branchHas("h3b")
}
