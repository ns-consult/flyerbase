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

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// jobWorld has the job that keeps the branch beside the checker and the desk, all as
// they are, with a stand-in for GitHub alone.
type jobWorld struct {
	*world
	hub  *githubtest.Hub
	job  job.Job
	said []string
}

// newJobWorld is one whose CI fails these tests on a commit with some files. Nobody can
// tell from the changes that they do.
func newJobWorld(t *testing.T, fails func(files string) []string) *jobWorld {
	t.Helper()
	w := &jobWorld{world: newWorld(t, nil)}
	w.collects()
	run := func(args ...string) string { return git(t, w.remote, args...) }
	w.hub = &githubtest.Hub{Name: "acme/calc", Token: "secret", Now: w.now, Git: run,
		Fails: func(commit string) []string { return fails(run("ls-tree", "-r", "--name-only", commit)) }}
	w.hub.Test("push", "main", run("rev-parse", "main"))
	api := httptest.NewServer(w.hub)
	t.Cleanup(api.Close)
	clone := filepath.Join(t.TempDir(), "clone")
	run("clone", "-q", ".", clone)
	w.job = job.Job{Problem: "p1", Repository: w.hub.Name, Dir: clone, Remote: w.remote, Main: "main", CI: "ci.yml", API: api.URL, Token: w.hub.Token,
		Every: 6 * time.Hour, Now: w.now, Say: func(line string) { w.said = append(w.said, line) },
		Changes: func(ctx context.Context) (desk.Changes, error) {
			w.latest("tasks") // the desk may be a moment behind what the checker wrote
			return (&desk.Desk{Data: w.reader, Now: w.now}).Changes(ctx, as(w.url, alice), desk.Caller{Person: "alice"}, "p1")
		},
		Diff: func(ctx context.Context, handin string) (beta.Diff, error) {
			return (&desk.Desk{Data: w.reader, Now: w.now}).Diff(ctx, as(w.url, alice), handin)
		}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the job said last:\n%s", strings.Join(w.said, "\n"))
		}
	})
	return w
}

// settle lets the CI, the checker and the job take turns until nothing moves.
func (w *jobWorld) settle() {
	w.t.Helper()
	ctx := context.Background()
	for range 20 {
		w.hub.Finish()
		n, err := w.worker.Merged(ctx)
		if err != nil {
			w.t.Fatal(err)
		}
		w.advance(time.Minute)
		main, was := git(w.t, w.remote, "rev-parse", "main"), slices.Clone(w.said)
		w.said = nil
		if _, err := w.job.Run(ctx); err != nil {
			w.t.Fatalf("the job: %v", err)
		}
		if now := git(w.t, w.remote, "rev-parse", "main"); now != main {
			w.hub.Test("push", "main", now)
		} else if n == 0 && !w.hub.Busy() && slices.Equal(w.said, was) {
			return
		}
	}
	w.t.Fatal("it never settles")
}

// opened has pull request n pass on a commit, for a task of its own.
func (w *jobWorld) opened(n int, on, name, body string) {
	w.t.Helper()
	task := fmt.Sprintf("t%d", n)
	work := offer(w.t, w.remote, n, on, name, body)
	w.ready(task)
	w.passedOn(alice, "h"+task, task, n, on)
	w.hub.Open(n, "pr-"+task, work.Head, "Work on "+task)
}

// rejected fails the test unless a hand-in is back with its agent for this.
func (w *jobWorld) rejected(path string, want map[string]any) {
	w.t.Helper()
	got := maps.Clone(w.get("rejections/" + path))
	maps.DeleteFunc(got, func(k string, _ any) bool {
		return !slices.Contains([]string{"reason", "broke", "conflictsWith", "commit"}, k)
	})
	if at := str(got, "conflictsWith"); at != "" && git(w.t, w.remote, "merge-base", at, "beta") == at {
		got["conflictsWith"] = "beta"
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		w.t.Fatalf("rejections/%s says\n%v\nwant\n%v", path, got, want)
	}
}

// The job, the desk and the checker together: what passed gets on the branch and out
// with a release, and what can't be there is back with its agent, with the reason.
func TestCheckerAndTheJob(t *testing.T) {
	t.Parallel()
	w := newJobWorld(t, func(files string) []string { // these two don't go together
		if strings.Contains(files, "half.go") && strings.Contains(files, "quarter.go") {
			return []string{"TestHalf"}
		}
		return nil
	})
	hub := w.hub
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

	// The checker's own verdict on the first, and what it would say of the others.
	head := pullRequest(t, w.remote, 2, rightDouble)
	w.ready("t2")
	w.handin(alice, "ht2", "t2", specBody("t2", ""), pr(2), 12)
	w.once(1)
	hub.Open(2, "pr-t2", head, "Work on t2")
	w.opened(3, "main", "calc/half.go", halfDouble)
	w.settle()
	w.tasksAre("done done")
	w.branchHas("ht2 ht3")
	request("t2 t3")

	// One doesn't merge with what is there, one breaks it, and one builds on it.
	w.opened(4, "main", "calc/double.go", otherRight)
	w.opened(5, "main", "calc/quarter.go", "package calc\n\nfunc Quarter(n int) int { return n / 4 }\n")
	w.opened(6, "beta", "calc/double.go", thirdRight)
	w.settle()
	w.tasksAre("done done open open done")
	w.branchHas("ht2 ht3 ht6")
	w.rejected("ht4-conflict", map[string]any{"reason": "It conflicts with the change for t2 (#2) in calc/double.go.", "conflictsWith": "beta"})
	w.rejected("ht5-broke", map[string]any{"reason": "With it on beta this fails: Go tests: TestHalf. Without it, that passes.", "broke": []any{"Go tests: TestHalf"}})
	if c := w.latest("branches")["p1"]["changes"].([]any)[2].(map[string]any); fmt.Sprint(c["needs"]) != "[t2]" {
		t.Fatalf("t6 needs %v", c["needs"])
	}

	// A person has t2 wait, and with it what builds on it. The rest is released.
	p := request("t2 t3 t6")
	p.Body = strings.Replace(p.Body, "- [x] **Double, again** (#2)", "- [ ] **Double, again** (#2)", 1)
	w.settle()
	request("t3")
	releases["rebase"](t, w.remote, "beta-release")
	hub.Merged(p)
	half := git(t, w.remote, "rev-parse", "main")
	w.settle()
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
	w.settle()
	w.tasksAre("released released open open released")
	w.branchHas("")
	revert(t, w.remote, half)
	w.merged(1)
	w.tasksAre("released open open open released")
	w.branchHas("ht3") // as long as it is built on what has that
	hub.Test("push", "main", git(t, w.remote, "rev-parse", "main"))
	w.settle()
	w.branchHas("")
	w.rejected("ht3", map[string]any{"reason": noWhy, "commit": git(t, w.remote, "rev-parse", "main")})
	offer(t, w.remote, 7, "beta", "calc/half.go", halfDouble+"\nfunc AlsoHalf(n int) int { return Half(n) }\n")
	w.passedOn(bob, "h3b", "t3", 7, "beta")
	hub.Open(7, "pr-7", git(t, w.remote, "rev-parse", "refs/pull/7/head"), "Again")
	w.settle()
	w.tasksAre("released done open open released")
	w.branchHas("h3b")
}

// Where the job releases by itself, what the problem's owner approves on the desk gets to
// the main branch, and nothing else does. What can't go out yet says why, and what is
// taken back there is back with its agent, alone or with all of its release.
func TestCheckerAndTheJobThatReleases(t *testing.T) {
	t.Parallel()
	ctx, w := context.Background(), newJobWorld(t, func(files string) []string { // nobody can tell that one needs the other
		if strings.Contains(files, "quarter.go") && !strings.Contains(files, "half.go") {
			return []string{"TestQuarter"}
		}
		return nil
	})
	git(t, w.remote, "config", "receive.denyCurrentBranch", "updateInstead") // it has the main branch checked out
	w.job.Releases = true
	d := &desk.Desk{Data: as(w.url, deskToken), Now: w.now}
	// sees gives the changes that wait for a release as the problem's owner sees them, by
	// their tasks.
	sees := func() map[string]desk.Change {
		t.Helper()
		w.latest("tasks")
		cs, err := d.Changes(ctx, as(w.url, olivia), desk.Caller{Person: "olivia"}, "p1")
		if err != nil || !cs.Releases || !cs.CanApprove {
			t.Fatalf("the owner sees %+v, %v", cs, err)
		}
		by := map[string]desk.Change{}
		for _, c := range cs.Changes {
			by[c.Task] = c
		}
		return by
	}
	approve := func(tasks ...string) {
		t.Helper()
		var seen []desk.Seen
		for is, i := sees(), 0; i < len(tasks); i++ {
			seen = append(seen, desk.Seen{Handin: is[tasks[i]].Handin, View: is[tasks[i]].View})
		}
		if _, err := d.Approve(ctx, as(w.url, olivia), "olivia", "p1", seen, false); err != nil {
			t.Fatal(err)
		}
	}
	// released fails the test unless the main branch has these files besides the first
	// one, and its newest commit is the job's, which brought these hand-ins.
	released := func(files, handins string) string {
		t.Helper()
		at := git(t, w.remote, "rev-parse", "main")
		if got := strings.Fields(git(t, w.remote, "ls-tree", "--name-only", at, "calc/")); strings.Join(got, " ") != files {
			t.Fatalf("main has %q, want %q", got, files)
		}
		got := strings.Fields(git(t, w.remote, "log", "--reverse", "--format=%(trailers:key=Flyerbase-Change,valueonly)", at+"^1.."+at))
		if strings.Join(got, " ") != handins || !strings.HasPrefix(git(t, w.remote, "log", "-1", "--format=%s", at), "Release ") {
			t.Fatalf("main's newest commit brought %q, want %q:\n%s", got, handins, git(t, w.remote, "log", "-1", at))
		}
		return at
	}

	w.opened(2, "main", "calc/double.go", rightDouble)
	w.opened(3, "main", "calc/half.go", halfDouble)
	w.opened(4, "main", "calc/third.go", "package calc\n\nfunc Third(n int) int { return n / 3 }\n")
	w.settle()
	w.tasksAre("done done done")
	w.branchHas("ht2 ht3 ht4")
	before := git(t, w.remote, "ls-tree", "--name-only", "main", "calc/")
	approve("t2", "t4")
	w.settle()
	w.tasksAre("released done released")
	w.branchHas("ht3")
	first := released(strings.Join(strings.Fields(before), " ")+" calc/third.go", "ht2 ht4")
	for n, want := range map[int]string{2: "closed", 3: "open", 4: "closed"} {
		if got := w.hub.Pulls[n].State; got != want {
			t.Fatalf("pull request %d is %s, want %s", n, got, want)
		}
	}
	change := func(handin string) string {
		t.Helper()
		return git(t, w.remote, "log", "--format=%H", "--grep=^Flyerbase-Change: "+handin+"$", first)
	}
	for _, task := range []string{"t2", "t4"} {
		if got, want := w.get("tasks/" + task)["released"], change("h"+task); got != want {
			t.Fatalf("%s was released with %v, want %s", task, got, want)
		}
	}

	// One that was made on top of another doesn't pass without it. The owner reads that,
	// and approves both.
	w.opened(5, "beta", "calc/quarter.go", "package calc\n\nfunc Quarter(n int) int { return Half(n) / 2 }\n")
	w.settle()
	w.branchHas("ht3 ht5")
	approve("t5")
	w.settle()
	w.tasksAre("released done released done")
	const why = "With only what is approved, this fails: Go tests: TestQuarter. It was made on top of the change for t3 (#3), which may have to go out with it."
	if is := sees(); is["t5"].Held != why || is["t3"].Held != "" {
		t.Fatalf("the change for t5 is held back for %q, want %q, and the one for t3 for %q", is["t5"].Held, why, is["t3"].Held)
	}
	approve("t3")
	w.settle()
	w.tasksAre("released released released released")
	w.branchHas("")
	second := released(strings.Join(strings.Fields(before), " ")+" calc/half.go calc/quarter.go calc/third.go", "ht3 ht5")

	// A person takes one change of the first release back, and then all of the second.
	revert(t, w.remote, change("ht4"))
	w.merged(1)
	w.tasksAre("released released open released")
	w.rejected("ht4", map[string]any{"reason": noWhy, "commit": git(t, w.remote, "rev-parse", "main")})
	revert(t, w.remote, "-m", "1", second)
	w.merged(2)
	w.tasksAre("released open open open")
	w.merged(0)

	// Whoever did that says of neither that it is at fault. Both are on the branch again,
	// and the job doesn't put them right back: the yes to them had its turn.
	at := git(t, w.remote, "rev-parse", "main")
	w.hub.Test("push", "main", at)
	w.settle()
	w.tasksAre("released done open done")
	w.branchHas("ht3 ht5")
	if now := git(t, w.remote, "rev-parse", "main"); now != at {
		t.Fatalf("the job put on main again what a person had taken back:\n%s", git(t, w.remote, "log", "-1", now))
	}
	for task, c := range sees() {
		if c.Approved != nil || c.TakenBack == nil || c.TakenBack.Commit != at || c.TakenBack.Reason != "" {
			t.Fatalf("the owner reads of the change for %s that it is approved %+v and taken back %+v", task, c.Approved, c.TakenBack)
		}
	}
	approve("t3", "t5")
	w.settle()
	w.tasksAre("released released open released")
	released(strings.Join(strings.Fields(before), " ")+" calc/half.go calc/quarter.go", "ht3 ht5")
}
