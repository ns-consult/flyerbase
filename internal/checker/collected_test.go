package checker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// collects has olivia name beta as the branch that p1's work collects on.
func (w *world) collects() {
	w.t.Helper()
	w.write(olivia, update("problems/p1", map[string]any{"branch": "beta"}))
}

// work has alice hand in pull request n on a new task, t followed by the same
// number. It gives a file this content, starts from what is on the branch, and
// passes there.
func (w *world) work(n int, name, body string) {
	w.t.Helper()
	on := "main"
	if git(w.t, w.remote, "for-each-ref", "refs/heads/beta") != "" {
		on = "beta"
	}
	offer(w.t, w.remote, n, on, name, body)
	task := fmt.Sprintf("t%d", n)
	w.ready(task)
	w.passedOn(alice, "h"+task, task, n, on)
}

// did is what a hand-in brings, by the records of the desk.
func (w *world) did(id string) passedWork {
	w.t.Helper()
	h, v := w.get("handins/"+id), w.get("verdicts/"+id)
	n, err := strconv.Atoi(path.Base(str(h, "patch")))
	if err != nil && !strings.HasPrefix(str(h, "patch"), beta.OnBoard) {
		w.t.Fatal(err)
	}
	return passedWork{id, n, beta.Work{Base: str(v, "base"), Head: str(v, "head")}}
}

func (w *world) dids(ids string) []passedWork {
	w.t.Helper()
	var out []passedWork
	for _, id := range strings.Fields(ids) {
		out = append(out, w.did(id))
	}
	return out
}

// build makes beta anew, as the job in the repository does: on the main branch,
// with these hand-ins, and without the ones that were left out. It returns the
// newest commit.
func (w *world) build(ids string, out ...beta.Out) string {
	w.t.Helper()
	s := beta.State{Problem: "p1", Into: git(w.t, w.remote, "rev-parse", "main"), Out: out}
	for _, x := range w.dids(ids) {
		s.Changes = append(s.Changes, beta.Change{Task: str(w.get("handins/"+x.id), "task"), Handin: x.id, Head: x.Head})
	}
	line, err := s.Line()
	if err != nil {
		w.t.Fatal(err)
	}
	return w.says(ids, "What is on it\n\n"+line)
}

// says makes beta anew with these hand-ins, and with this message on the newest
// commit.
func (w *world) says(ids, message string) string {
	w.t.Helper()
	ctx, run := context.Background(), (&Repo{Dir: w.remote}).with
	parents := strings.Fields("main " + git(w.t, w.remote, "for-each-ref", "--format=%(objectname)", "refs/heads/beta"))
	at, err := problems.CommitTree(ctx, run, "main^{tree}", "beta, built anew", parents...)
	if err != nil {
		w.t.Fatal(err)
	}
	at = lineUp(w.t, w.remote, at, w.dids(ids)...)
	if at, err = problems.CommitTree(ctx, run, at+"^{tree}", message, at); err != nil {
		w.t.Fatal(err)
	}
	git(w.t, w.remote, "update-ref", "refs/heads/beta", at)
	return at
}

// release merges a release with these hand-ins into the main branch.
func (w *world) release(way, ids string) {
	w.t.Helper()
	releases[way](w.t, w.remote, lineUp(w.t, w.remote, "main", w.dids(ids)...))
}

// latest are p1's documents in a collection, by their ids, once the projection
// shows everything written so far.
func (w *world) latest(collection string) map[string]map[string]any {
	w.t.Helper()
	docs, err := w.reader.QueryLatest(context.Background(), query.Query{Collection: collection,
		Where: []query.Filter{{Field: "problem", Op: "==", Value: "p1"}}})
	if err != nil {
		w.t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, d := range docs {
		out[path.Base(d.Path)] = d.Data
	}
	return out
}

// tasksAre fails the test unless p1's tasks from t2 on have these statuses: open,
// done, closed, or released, which is done and on the main branch.
func (w *world) tasksAre(want string) {
	w.t.Helper()
	var got []string
	tasks := w.latest("tasks")
	for i := range strings.Fields(want) {
		t := tasks[fmt.Sprintf("t%d", i+2)]
		s := str(t, "status")
		switch released, at := str(t, "released"), str(t, "releasedAt"); {
		case (released == "") != (at == ""), released != "" && s != "done":
			s += fmt.Sprintf("(released with %q at %q)", released, at)
		case released != "":
			s = "released"
		}
		got = append(got, s)
	}
	if got := strings.Join(got, " "); got != want {
		w.t.Fatalf("the tasks are %q, want %q", got, want)
	}
}

// branchHas fails the test unless what the checker wrote down of beta is its
// newest commit, with these hand-ins on it.
func (w *world) branchHas(ids string) {
	w.t.Helper()
	b := w.latest("branches")["p1"]
	changes, _ := b["changes"].([]any)
	var got []string
	for _, c := range changes {
		c := c.(map[string]any)
		if id := str(c, "handin"); str(c, "head") != w.did(id).Head || str(c, "task") != str(w.get("handins/"+id), "task") {
			w.t.Fatalf("the branch has %v", c)
		}
		got = append(got, str(c, "handin"))
	}
	if got, commit := strings.Join(got, " "), git(w.t, w.remote, "rev-parse", "beta"); got != ids || b["branch"] != "beta" || b["commit"] != commit {
		w.t.Fatalf("the branch has %q, want %q at %s: %v", got, ids, commit, b)
	}
}

// A task is done while its work is on the branch, and only then. A release marks
// it as released, and a revert of that puts it back, with the reason.
func TestCheckerFollowsTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.merged(0)
	if _, err := os.Stat(w.worker.Repo.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("it fetched the branch with no hand-in to look for: %v", err)
	}
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.merged(0)
	w.tasksAre("open open")
	w.missing("branches/p1")
	w.worker.track(context.Background(), "p1")

	into := git(t, w.remote, "rev-parse", "main")
	w.build("ht2")
	w.merged(1)
	w.tasksAre("done open")
	w.branchHas("ht2")
	w.work(4, "calc/double.go", otherRight) // on top of what t2 brought
	w.build("ht2 ht3 ht4")
	w.merged(2)
	w.tasksAre("done done done")
	w.branchHas("ht2 ht3 ht4")
	was := w.get("branches/p1")
	if was["into"] != into || was["at"] != w.stamp(0) {
		t.Fatalf("what it wrote down: %v", was)
	}
	if got := w.live("t2"); got != "verified merged " {
		t.Fatalf("t2 is %q in the live feed", got)
	}
	w.advance(time.Minute)
	w.merged(0)
	if now := w.get("branches/p1"); !reflect.DeepEqual(now, was) {
		t.Fatalf("with nothing new, it is now %v", now)
	}

	// A release takes two of them, and the branch is built anew without these.
	w.release("merge", "ht2 ht3")
	w.merged(2)
	w.tasksAre("released released done")
	for task, commit := range map[string]string{"t2": "main^2~1", "t3": "main^2"} {
		if got := w.get("tasks/" + task); got["released"] != git(t, w.remote, "rev-parse", commit) || got["releasedAt"] != w.stamp(0) {
			t.Fatalf("%s was released with %v at %v", task, got["released"], got["releasedAt"])
		}
	}
	w.build("ht4")
	w.merged(0)
	w.tasksAre("released released done")
	w.branchHas("ht4")

	// One of them is taken back.
	w.advance(time.Hour)
	revert(t, w.remote, "main^2")
	w.merged(1)
	w.tasksAre("released open done")
	want := map[string]any{"problem": "p1", "task": "t3", "handin": "ht3", "specHash": sha(specBody("t3", "")),
		"commit": git(t, w.remote, "rev-parse", "main"), "reason": noWhy, "createdAt": w.stamp(0)}
	if got := w.get("rejections/ht3"); !maps.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if got := w.live("t3"); got != "merged open checker" {
		t.Fatalf("t3 is %q in the live feed", got)
	}
	// The branch has it all the same until it is built anew, so nobody starts there.
	w.branchHas("ht4 ht3")
	w.merged(0)
	w.write(olivia, update("tasks/t3", map[string]any{"status": "done"}))
	w.merged(0)
	w.tasksAre("released done done")
	w.write(olivia, update("tasks/t3", map[string]any{"status": "open"}))
	w.build("ht4")
	w.merged(0)
	w.tasksAre("released open done")
	w.branchHas("ht4")
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// left is a hand-in that the branch leaves out, for what it breaks there, or else
// for a conflict.
func (w *world) left(id, why string, broke ...string) beta.Out {
	w.t.Helper()
	return beta.Out{Change: beta.Change{Task: str(w.get("handins/"+id), "task"), Handin: id, Head: w.did(id).Head}, Broke: broke, Why: why}
}

// What the branch can't have goes back to its agent with the reason, whether it
// was on the branch before or not. It isn't a fake: once the rest has changed, the
// same change may be right.
func TestCheckerPutsBackWhatIsLeftOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/double.go", otherRight)
	at := w.build("ht2", w.left("ht3", "It conflicts with what t2 did in calc/double.go."))
	w.merged(2)
	w.tasksAre("done open")
	hash := sha(specBody("t3", ""))
	want := map[string]any{"problem": "p1", "task": "t3", "handin": "ht3", "specHash": hash, "conflictsWith": at,
		"reason": "It conflicts with what t2 did in calc/double.go.", "createdAt": w.stamp(0)}
	if got := w.get("rejections/ht3-conflict"); !maps.Equal(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	w.merged(0)

	// It is brought up to date and handed in again, and then other checks of the
	// repository find what goes wrong with both.
	offer(t, w.remote, 3, "beta", "calc/half.go", halfDouble)
	w.passedOn(bob, "ht3b", "t3", 3, "beta")
	w.build("ht2 ht3b")
	w.merged(1)
	w.tasksAre("done done")
	long := strings.Repeat("é", 300)
	broke := []string{"Go build, test and lint", "TestHalf/of_nothing", long}
	for i := range 30 {
		broke = append(broke, fmt.Sprintf("Test%d", i))
	}
	w.build("ht2", w.left("ht3b", "With it, TestHalf fails.\n"+strings.Repeat("a", 2*maxReason), broke...))
	w.merged(1)
	w.tasksAre("done open")
	w.branchHas("ht2")
	r := w.get("rejections/ht3b-broke")
	got, _ := r["broke"].([]any)
	if len(got) != 20 || got[0] != broke[0] || got[1] != broke[1] || got[2] != long[:2*199]+"…" || got[19] != "Test16" {
		t.Fatalf("it broke %q", got)
	}
	if why := str(r, "reason"); !strings.HasPrefix(why, "With it, TestHalf fails.\n") || len([]rune(why)) != maxReason || r["commit"] != nil || r["conflictsWith"] != nil || r["by"] != nil {
		t.Fatalf("the record %v", r)
	}
	w.merged(0)
}

// A hand-in is checked against the branch, once there is one. If its pull request
// is on it already, that is against what was there before. A change that only
// didn't go with the others may pass again.
func TestCheckerChecksOnTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[int]string{1: rightDouble, 4: rightDouble, 5: rightDouble})
	w.collects()
	body := specBody("t1", sha(holdoutBody("t1")))
	checked := func(id string, n int, base string) {
		t.Helper()
		w.handin(alice, id, "t1", body, pr(n), 10+n)
		w.once(1)
		v := w.get("verdicts/" + id)
		if v["outcome"] != "pass" || v["base"] != git(t, w.remote, "rev-parse", base) {
			t.Fatalf("%s: %v on %v: %v", id, v["outcome"], v["base"], v["checks"])
		}
	}
	checked("h1", 1, "main")
	w.work(2, "calc/half.go", halfDouble)
	w.build("ht2")
	onMain(t, w.remote, "calc/triple.go", "package calc\n")
	checked("h4", 4, "beta")
	w.build("ht2 h4")
	w.merged(2)
	w.statusIs("t1", "done")
	w.build("ht2", w.left("h4", "With it, TestHalf fails.", "TestHalf"))
	w.merged(1)

	checked("h5", 5, "beta")
	w.build("h5 ht2")
	w.merged(1)
	onPull(t, w.remote, 5, "calc/README.md", "Twice.\n")
	w.write(olivia, update("tasks/t1", map[string]any{"status": "open"}))
	checked("h5b", 5, "beta~3")
}

// However a release is merged, the tasks of what it brought say which commit did.
// A commit that takes several changes back out says of none that it was at fault:
// they are on the branch again as soon as the job in the repository has put them
// there, for the next release.
func TestCheckerFollowsEachRelease(t *testing.T) {
	for way, c := range map[string]struct {
		commits []string // of t2 and t3
		revert  []string // of all that it brought
		blames  bool     // whether that says of each that it was at fault
		no      string   // one that a person turns down after that
		on      string   // what goes on the branch again
		then    string   // and what the tasks are then
	}{
		"merge":  {commits: []string{"main^2~1", "main^2"}, revert: []string{"-m", "1", "HEAD"}, on: "ht2 ht3 ht4", then: "done done done"},
		"squash": {commits: []string{"main", "main"}, revert: []string{"HEAD"}, no: "ht2", on: "ht3 ht4", then: "open done done"},
		"rebase": {commits: []string{"main~1", "main"}, revert: []string{"HEAD", "HEAD~1"}, blames: true, on: "ht4", then: "open open done"},
	} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, nil)
			w.collects()
			w.work(2, "calc/double.go", rightDouble)
			w.work(3, "calc/half.go", halfDouble)
			w.work(4, "calc/triple.go", "package calc\n")
			w.build("ht2 ht3 ht4")
			w.merged(3)
			onMain(t, w.remote, "calc/other.go", "package calc\n")
			w.release(way, "ht2 ht3")
			w.merged(2)
			w.tasksAre("released released done")
			for i, commit := range c.commits {
				if got, want := str(w.get(fmt.Sprintf("tasks/t%d", i+2)), "released"), git(t, w.remote, "rev-parse", commit); got != want {
					t.Errorf("t%d was released with %s, want %s", i+2, got, want)
				}
			}

			w.build("ht4")
			w.merged(0)
			revert(t, w.remote, c.revert...)
			w.merged(2)
			w.tasksAre("open open done")
			if c.blames { // the branch has them until it is built anew
				w.branchHas("ht4 ht2 ht3")
				for i, id := range []string{"ht2", "ht3"} {
					if got, want := w.get("rejections/" + id)["commit"], git(t, w.remote, "rev-parse", fmt.Sprintf("main~%d", i)); got != want {
						t.Errorf("%s was reverted with %v, want %s", id, got, want)
					}
				}
			} else { // what counts goes back on by itself
				w.branchHas("ht4")
				w.missing("rejections/ht2")
				w.missing("rejections/ht3")
			}
			if c.no != "" {
				task := strings.TrimPrefix(c.no, "h")
				w.write(olivia, create("rejections/"+c.no, map[string]any{"problem": "p1", "task": task, "handin": c.no,
					"specHash": sha(specBody(task, "")), "by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(0)}))
				w.merged(0)
				w.branchHas("ht4 " + c.no) // so nobody starts from it either
			}
			w.build(c.on)
			w.merged(strings.Count(c.then, "done") - 1)
			w.tasksAre(c.then)
			w.branchHas(c.on)
		})
	}
}

// A problem gets a branch when some of its work is merged already: that counts as
// released when its task was done. What its owner marked done themselves stays so,
// whatever became of a hand-in on it.
func TestCheckerFollowsABranchThatCameLater(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.work(4, "calc/half.go", "package calc\n")
	w.work(5, "calc/triple.go", "package calc\n")
	squash(t, w.remote, 2)
	w.merged(1)
	w.write(olivia, update("tasks/t3", map[string]any{"status": "done"}))
	w.write(olivia, update("tasks/t4", map[string]any{"status": "closed"}))
	w.collects()
	w.merged(1)
	w.tasksAre("released done closed open")
	if t2 := w.get("tasks/t2"); t2["released"] != git(t, w.remote, "rev-parse", "main") || t2["releasedAt"] == w.stamp(0) {
		t.Fatalf("t2 was released with %v at %v", t2["released"], t2["releasedAt"])
	}
	w.build("ht5", w.left("ht3", "It conflicts with a.go."))
	w.merged(1)
	w.tasksAre("released done closed done")
	w.missing("rejections/ht3-conflict")

	// One that a person marks as open has to be on the branch or the main one.
	w.write(olivia, update("tasks/t3", map[string]any{"status": "open"}))
	w.merged(1)
	w.tasksAre("released open closed done")
	if why := w.get("rejections/ht3-conflict")["reason"]; why != "It conflicts with a.go." {
		t.Fatalf("t3 is back for %q", why)
	}
	w.merged(0)

	// After the warranty, what is out stays released.
	revert(t, w.remote, "HEAD")
	w.advance(time.Since(w.now()) + Warranty + time.Minute)
	w.merged(0)
	w.tasksAre("released open closed done")
	w.advance(-time.Hour)
	w.merged(1)
	w.tasksAre("open open closed done")
}

// Nobody knows what is on a branch whose newest commit the job didn't make. Then
// what the checker knew stays, but a release still counts.
func TestCheckerCantReadTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.work(4, "calc/triple.go", "package calc\n")
	w.build("ht2 ht3")
	w.merged(2)
	was := w.get("branches/p1")
	theirs, err := beta.State{Problem: "p2", Into: git(t, w.remote, "rev-parse", "main")}.Line()
	if err != nil {
		t.Fatal(err)
	}
	for i, message := range []string{"Someone pushed this", theirs, "Flyerbase-Beta: {}"} {
		w.says("ht4", message)
		w.advance(time.Hour)
		w.merged(0)
		w.merged(0)
		if n := w.worker.later["branches/p1"].failures; n != i+1 {
			t.Fatalf("%q: %d failures", message, n)
		}
	}
	w.tasksAre("done done open")
	w.release("squash", "ht2")
	w.merged(1)
	w.tasksAre("released done open")
	if now := w.get("branches/p1"); !reflect.DeepEqual(now, was) {
		t.Fatalf("what it wrote down is now %v", now)
	}
	w.write(olivia, create("rejections/ht3", map[string]any{"problem": "p1", "task": "t3", "handin": "ht3", "specHash": sha(specBody("t3", "")),
		"by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(0)}))
	w.build("ht4")
	w.merged(2)
	w.tasksAre("released open done")
	w.branchHas("ht4")
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// Once the branch is gone, nothing is on it. The owner may name another one then.
func TestCheckerForgetsTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.build("ht2 ht3")
	w.merged(2)
	w.release("rebase", "ht3")
	w.merged(1)
	git(t, w.remote, "update-ref", "-d", "refs/heads/beta")
	w.merged(1)
	w.tasksAre("open released")
	w.missing("branches/p1")
	w.missing("rejections/ht2")
	w.merged(0)
	w.build("ht2")
	git(t, w.remote, "branch", "-m", "beta", "next")
	w.write(olivia, update("problems/p1", map[string]any{"branch": "next"}))
	w.merged(1)
	w.tasksAre("done released")
	if b := w.get("branches/p1"); b["branch"] != "next" {
		t.Fatalf("the branch is %v", b)
	}
}

// One task that it can't look at, or that someone moves at the same moment, doesn't
// hold up the others. What was on the branch for it stays written down, so that the
// next look knows whether its work has come off since.
func TestCheckerFollowsTheRest(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.build("ht2 ht3")

	// Olivia renames t2 right before the checker writes to it.
	auth, name := w.worker.Data.Auth, "Double, renamed"
	w.worker.Data.Auth = func(r *http.Request) error {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/batch" && name != "" {
			w.write(olivia, update("tasks/t2", map[string]any{"title": name}))
			name = ""
		}
		return auth(r)
	}
	w.merged(1)
	w.tasksAre("open done")
	w.branchHas("ht3")
	if name != "" || len(w.worker.later) != 0 {
		t.Fatalf("t2 is still to be renamed %q, waiting on %v", name, w.worker.later)
	}
	w.merged(1)
	w.tasksAre("done done")
	w.branchHas("ht2 ht3")

	// Both are off the branch, but t2 is put off.
	w.build("")
	w.worker.failed("tasks/t2")
	w.merged(1)
	w.tasksAre("done open")
	if b := w.get("branches/p1"); b["commit"] != git(t, w.remote, "rev-parse", "beta") || len(b["changes"].([]any)) != 1 {
		t.Fatalf("what it wrote down is now %v", b)
	}
	w.merged(0)
	w.advance(time.Hour)
	w.merged(1)
	w.tasksAre("open open")
	w.branchHas("")

	// This one's pull request is on a repository that the problem had before.
	w.work(4, "calc/triple.go", "package calc\n")
	w.write(alice, create("handins/hx", map[string]any{"problem": "p1", "task": "t4", "specHash": sha(specBody("t4", "")),
		"patch": "https://github.com/acme/old/pull/4", "author": "alice", "createdAt": w.stamp(9)}))
	v := w.get("verdicts/ht4")
	v["handin"] = "hx"
	w.write(checkerToken, create("verdicts/hx", v), update("handins/hx", map[string]any{"verified": true}))
	w.build("ht2 ht4")
	w.merged(1)
	w.tasksAre("done open open")
	w.branchHas("ht2")
	if n := w.worker.later["tasks/t4"].failures; n != 1 {
		t.Fatalf("%d failures", n)
	}

	// She does it again right before the checker marks t2 as released.
	w.release("squash", "ht2")
	name = "Double, renamed again"
	w.merged(0)
	w.tasksAre("done open open")
	w.merged(1)
	w.tasksAre("released open open")
	if got := w.get("tasks/t2")["title"]; got != "Double, renamed again" {
		t.Fatalf("t2 is now %q", got)
	}
}

// Work that the main branch took back is on the branch until that is built anew.
// Where the checker can't tell which it is, what it wrote down before stays, so that
// nobody starts from that work. A branch that isn't there has none.
func TestCheckerCantTellWhatIsStillThere(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	var log strings.Builder
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.build("ht2")
	w.merged(1)
	w.release("squash", "ht2")
	w.merged(1)
	w.build("")
	w.merged(0)
	revert(t, w.remote, "HEAD")
	w.merged(1)
	w.tasksAre("open")

	still := func(times int) {
		t.Helper()
		w.merged(0)
		w.branchHas("ht2")
		if n := strings.Count(log.String(), "can't tell whether reverted work is still on the branch"); n != times {
			t.Fatalf("it said so %d times, want %d:\n%s", n, times, log.String())
		}
	}
	still(0)
	line, err := beta.State{Problem: "p1", Into: strings.Repeat("1", 40)}.Line()
	if err != nil {
		t.Fatal(err)
	}
	w.says("", line)
	still(1)
	w.worker.failed("tasks/t2")
	still(1) // it looks at t2 again when that is due
	w.advance(time.Hour)
	still(2)

	git(t, w.remote, "update-ref", "-d", "refs/heads/beta")
	w.merged(0)
	w.missing("branches/p1")
}

// Without a way to the repository or the Data API nothing moves, and the error says
// for which problem.
func TestCheckerCantFollow(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	ctx := context.Background()
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.build("ht2")
	remote, data := w.worker.Repo.Remote, w.worker.Data
	fails := func(what string) {
		t.Helper()
		if n, err := w.worker.Merged(ctx); err == nil || !strings.Contains(err.Error(), "problem p1") || n != 0 {
			t.Errorf("%s: %d, %v", what, n, err)
		}
	}
	w.worker.Repo.Remote = filepath.Join(t.TempDir(), "gone")
	fails("no remote")
	w.worker.Repo.Remote = remote
	w.worker.Data = desk.Client{URL: w.url + "/nope"}
	fails("no Data API")
	for _, look := range []func(context.Context) (int, error){w.worker.Reverted, w.worker.Conflicting} {
		if n, err := look(ctx); err == nil || !strings.Contains(err.Error(), "problem p1") || n != 0 {
			t.Errorf("no Data API: %d, %v", n, err)
		}
	}
	w.worker.Data = data
	w.merged(1)

	// What no longer fits, and what is reverted, is up to Merged alone.
	w.release("squash", "ht2")
	w.merged(1)
	revert(t, w.remote, "HEAD")
	onMain(t, w.remote, "calc/double.go", otherRight)
	for range 2 {
		w.reverted(0)
		w.conflicting(0)
	}
	w.tasksAre("released")
	w.merged(1)
	w.tasksAre("open")
}

// A hand-in that a person turns down doesn't count from then on, though the branch
// has it until it is built anew. If a release brings it all the same, the main
// branch has the last word, and that person's reason stays after a revert.
func TestCheckerFollowsANo(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.build("ht2 ht3")
	w.merged(2)
	no := map[string]any{"problem": "p1", "task": "t2", "handin": "ht2", "specHash": sha(specBody("t2", "")), "by": "olivia",
		"reason": "it only suits the tests", "createdAt": w.stamp(0)}
	w.write(olivia, create("rejections/ht2", no))
	w.merged(1)
	w.tasksAre("open done")
	w.branchHas("ht2 ht3")
	w.release("rebase", "ht3 ht2")
	w.merged(2)
	w.tasksAre("released released")
	revert(t, w.remote, "HEAD")
	w.merged(1)
	w.tasksAre("open released")
	if got := w.latest("rejections"); len(got) != 1 || !maps.Equal(got["ht2"], no) {
		t.Fatalf("the records %v", got)
	}
	w.merged(0)
}

// Newer tests that get locked while a task's change waits for a release ask for more
// than it does. The task isn't done then, whatever becomes of the change, and nor is
// it if the desk couldn't say so. One that its owner marked done stays that way.
func TestCheckerFollowsNewerTests(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.work(4, "calc/four.go", "package calc\n")
	w.work(5, "calc/five.go", "package calc\n")
	newer := map[string]string{}
	for _, task := range []string{"t2", "t3", "t4", "t5"} {
		newer[task] = strings.Replace(specBody(task, ""), "timeout: 2m", "timeout: 3m", 1)
		w.spec(task, "s-"+task+"-newer", newer[task])
	}
	locks := func(task string) { w.lockAt(task, "s-"+task+"-newer", sha(newer[task]), 30) }
	w.build("ht2 ht3 ht5")
	w.merged(3)
	w.write(olivia, update("tasks/t4", map[string]any{"status": "done"}))
	w.tasksAre("done done done done")
	locks("t2")
	locks("t3")
	locks("t4")
	w.release("squash", "ht3") // before anybody could look
	w.merged(2)
	w.tasksAre("open open done done")
	w.branchHas("ht2 ht3 ht5")
	w.merged(0)
	w.build("ht5")
	w.merged(0)
	w.tasksAre("open open done done")
	w.branchHas("ht5")

	// What a release has taken stays, also when newer tests are locked, until the
	// main branch takes it back.
	w.release("squash", "ht5")
	w.merged(1)
	locks("t5")
	w.merged(0)
	w.tasksAre("open open done released")
	revert(t, w.remote, "HEAD")
	w.merged(1)
	w.tasksAre("open open done open")
	if got := w.latest("rejections"); len(got) != 0 {
		t.Fatalf("the records %v", got)
	}
}

// The branch says whether the job that keeps it takes what the problem's owner
// approves to the main branch, and the checker tells the desk.
func TestCheckerSaysWhoReleases(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	says := func(releases bool, held string, moved int) {
		t.Helper()
		did := w.did("ht2")
		line, err := beta.State{Problem: "p1", Into: git(t, w.remote, "rev-parse", "main"), Releases: releases,
			Changes: []beta.Change{{Task: "t2", Handin: "ht2", Head: did.Head, Held: held}}}.Line()
		if err != nil {
			t.Fatal(err)
		}
		w.says("ht2", line)
		w.merged(moved)
	}
	known := func(want bool, held any) {
		t.Helper()
		b := w.latest("branches")["p1"]
		if got := b["releases"]; got != want {
			t.Fatalf("what is approved gets released: %v, want %v", got, want)
		}
		if got := b["changes"].([]any)[0].(map[string]any)["held"]; got != held {
			t.Fatalf("the change is held back for %v, want %v", got, held)
		}
		w.branchHas("ht2")
	}
	const why = "It doesn't merge with only what is approved."
	says(false, "", 1)
	known(false, nil)
	says(true, "", 0)
	known(true, nil)
	// A checker from before that wrote down the same commit without it.
	w.write(checkerToken, update("branches/p1", map[string]any{"releases": false}))
	w.merged(0)
	known(true, nil)
	says(true, why, 0)
	known(true, why)
	says(false, "", 0)
	known(false, nil)

	// The branch goes while the task can't be looked at. What it wrote down stays, this
	// too.
	says(true, why, 0)
	git(t, w.remote, "update-ref", "-d", "refs/heads/beta")
	w.worker.failed("tasks/t2")
	w.merged(0)
	if b := w.latest("branches")["p1"]; b["releases"] != true || len(b["changes"].([]any)) != 1 || b["changes"].([]any)[0].(map[string]any)["held"] != why {
		t.Fatalf("what it wrote down is now %v", b)
	}
}

// Only the commit that passed the check counts. Whatever else the branch has for a
// hand-in isn't its work.
func TestCheckerFollowsWhatPassed(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	main := git(t, w.remote, "rev-parse", "main")
	line, err := beta.State{Problem: "p1", Into: main, Changes: []beta.Change{{Task: "t2", Handin: "ht2", Head: main}},
		Out: []beta.Out{{Change: beta.Change{Task: "t3", Handin: "ht3", Head: main}, Why: "It conflicts."}}}.Line()
	if err != nil {
		t.Fatal(err)
	}
	w.says("", line)
	w.merged(0)
	w.tasksAre("open open")
	w.missing("rejections/ht3-conflict")
}

// A problem may name the branch that the checker was given. Then a person merges
// each pull request, as without one.
func TestCheckerFollowsItsOwnBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.worker.Repo.Branch = "beta"
	w.work(2, "calc/double.go", rightDouble)
	git(t, w.remote, "checkout", "-q", "-b", "beta")
	squash(t, w.remote, 2)
	git(t, w.remote, "checkout", "-q", "main")
	w.merged(1)
	w.tasksAre("done")
	w.missing("branches/p1")
}

// The checker looks every few seconds. It works out what became of a hand-in once
// for each new commit of the main branch, not every time.
func TestCheckerFollowsOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	log := filepath.Join(t.TempDir(), "log")
	w.worker.Repo.Git = filepath.Join(filepath.Dir(log), "git")
	if err := os.WriteFile(w.worker.Repo.Git, []byte("#!/bin/sh\necho \"$*\" >> '"+log+"'\nexec git \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	looked := func(want bool) {
		t.Helper()
		b, err := os.ReadFile(log)
		if err != nil || strings.Contains(string(b), " log -z ") != want {
			t.Fatalf("looked at the main branch: want %v, %v\n%s", want, err, b)
		}
		if err := os.Truncate(log, 0); err != nil {
			t.Fatal(err)
		}
	}
	w.release("rebase", "ht2")
	w.build("ht3")
	w.merged(2)
	w.merged(0)
	w.tasksAre("released done")
	looked(true)
	w.build("")
	w.merged(1)
	w.merged(0)
	looked(false)
	onMain(t, w.remote, "calc/other.go", "package calc\n")
	w.merged(0)
	looked(true)
}

// When one commit of the main branch takes back a release of several changes, each of them
// waits for a new approval. That goes on record once, with what the commit says about why,
// also if nobody could look in between. One that is taken back alone is back with its
// agent, and one that a person turned down before stays that.
func TestCheckerTakesApprovalsBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	for n, name := range []string{"double", "half", "third", "fourth", "fifth", "sixth"} {
		w.work(n+2, "calc/"+name+".go", fmt.Sprintf("package calc\n\n// Number %d.\n", n))
	}
	back := func(want map[string]map[string]any) {
		t.Helper()
		if got := w.latest("releaseApprovals"); !reflect.DeepEqual(got, want) {
			t.Fatalf("on record is\n%v\nwant\n%v", got, want)
		}
	}
	says := map[string]map[string]any{}
	takes := func(n int, commit, why string) {
		says[fmt.Sprintf("ht%d-%s", n, commit)] = map[string]any{"problem": "p1", "task": fmt.Sprintf("t%d", n), "handin": fmt.Sprintf("ht%d", n),
			"approved": false, "commit": commit, "createdAt": w.stamp(0)}
		if why != "" {
			says[fmt.Sprintf("ht%d-%s", n, commit)]["reason"] = why
		}
	}
	w.build("ht2 ht3 ht4 ht5 ht6 ht7")
	w.merged(6)
	w.release("merge", "ht2 ht3")
	w.merged(2)
	w.tasksAre("released released done done done done")
	back(says)
	w.advance(time.Hour)
	revert(t, w.remote, "-m", "1", "main")
	at := git(t, w.remote, "rev-parse", "main")
	takes(2, at, "")
	takes(3, at, "")
	w.merged(2)
	w.tasksAre("done done done done done done") // the branch still has them
	back(says)
	w.advance(time.Hour)
	w.merged(0)
	back(says)

	// The next release is taken back before anybody could look. A person turned one of its
	// changes down, and marked the task of another done, which wasn't on the branch.
	w.work(8, "calc/seventh.go", "package calc\n\n// Number 7.\n")
	w.write(olivia, update("tasks/t8", map[string]any{"status": "done"}))
	d := &desk.Desk{Data: as(w.url, deskToken), Now: w.now}
	if _, err := d.Reject(context.Background(), as(w.url, olivia), "olivia", "p1", "ht6", "Not like this."); err != nil {
		t.Fatal(err)
	}
	w.release("rebase", "ht4 ht5 ht6 ht8")
	ids := strings.Fields(git(t, w.remote, "log", "-4", "--format=%H"))
	git(t, w.remote, append([]string{"revert", "--no-commit"}, ids...)...)
	commit(t, w.remote, "Take them out\n\nThey slow the page down.\n\nThis reverts commits:\nThis reverts commit "+strings.Join(ids, ".\nThis reverts commit ")+".")
	at = git(t, w.remote, "rev-parse", "main")
	takes(4, at, "Take them out\n\nThey slow the page down.\n\nThis reverts commits:")
	takes(5, at, "Take them out\n\nThey slow the page down.\n\nThis reverts commits:")
	takes(8, at, "Take them out\n\nThey slow the page down.\n\nThis reverts commits:")
	w.merged(3)
	w.tasksAre("done done done done open done done")
	back(says)
	w.advance(time.Hour)
	w.merged(0)
	back(says)

	// One alone is back with its agent.
	w.release("squash", "ht7")
	w.merged(1)
	revert(t, w.remote, "main")
	w.merged(1)
	w.tasksAre("done done done done open open done")
	back(says)
}

// The looks at what the main branch took back and at what conflicts with it are for
// problems without a branch of their own. Here a commit that takes back two changes
// says of neither that it was at fault, and a conflict is for whoever builds the
// branch.
func TestCheckerFollowsInOneLook(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.collects()
	w.work(2, "calc/double.go", rightDouble)
	w.work(3, "calc/half.go", halfDouble)
	w.release("rebase", "ht2 ht3")
	w.merged(2)
	w.work(4, "calc/triple.go", "package calc\n")
	first, second := git(t, w.remote, "rev-parse", "HEAD~1"), git(t, w.remote, "rev-parse", "HEAD")
	git(t, w.remote, "revert", "--no-commit", second, first)
	commit(t, w.remote, "Take both out\n\nThis reverts commit "+first+".\nThis reverts commit "+second+".")
	onMain(t, w.remote, "calc/triple.go", "package calc\n\n// Triple isn't here yet.\n")
	for range 2 {
		w.reverted(0)
		w.conflicting(0)
	}
	w.tasksAre("released released open")
	if got := w.latest("rejections"); len(got) != 0 {
		t.Fatalf("rejections: %v", got)
	}
}

// A checker can be told of a problem before anyone opens it. That is nothing to stop
// at, on its way to the next one.
func TestCheckerFollowsPastNoProblem(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil)
	w.worker.Problems = []string{"later", "p1"}
	w.work(2, "calc/double.go", rightDouble)
	w.conflicting(0)
	squash(t, w.remote, 2)
	w.merged(1)
	w.tasksAre("done")
	revert(t, w.remote, "HEAD")
	w.reverted(1)
	w.tasksAre("open")
}
