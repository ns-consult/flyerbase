package checker

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/caller"
)

// diffOf is what pull request n would be as a diff: on main, or on another commit.
func (w *world) diffOf(n int, on string) beta.Diff {
	w.t.Helper()
	base := git(w.t, w.remote, "rev-parse", on)
	return beta.Diff{Base: base, Diff: git(w.t, w.remote, "diff", "--binary", base, "pr-"+string(rune('0'+n))) + "\n"}
}

// sends has somebody hand in a diff.
func (w *world) sends(who caller.Claims, id, task, body string, d beta.Diff, m int) {
	w.t.Helper()
	h := map[string]any{"problem": "p1", "task": task, "specHash": sha(body), "patch": beta.OnBoard + id, "createdAt": w.stamp(m)}
	if who.Sub != "" {
		h["author"] = who.Sub
	}
	if d.Diff != "" {
		h["diff"] = d.Diff
	}
	if d.Base != "" {
		h["base"] = d.Base
	}
	w.write(who, create("handins/"+id, h))
}

// A change that comes as a diff is checked like the same one in a pull request. What can't
// be checked says why, and runs nothing.
func TestCheckerTakesDiffs(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[int]string{1: rightDouble, 2: wrongDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	right := w.diffOf(1, "main")
	w.sends(olivia, "d1", "t1", body, right, 10)
	w.sends(olivia, "d2", "t1", body, w.diffOf(2, "main"), 11)
	w.once(2)
	v := w.get("verdicts/d1")
	if v["outcome"] != "pass" || v["base"] != right.Base || w.get("handins/d1")["verified"] != true {
		t.Fatalf("the right change: %v", v)
	}
	// Whoever puts it on a branch makes the same commit.
	if head, err := right.Commit(context.Background(), (&Repo{Dir: w.remote}).with); err != nil || v["head"] != head {
		t.Fatalf("it passed as %v, and the diff makes %s, %v", v["head"], head, err)
	}
	if git(t, w.remote, "rev-parse", v["head"].(string)+"^{tree}") != git(t, w.remote, "rev-parse", "pr-1^{tree}") {
		t.Error("the diff makes other files than the pull request")
	}
	v = w.get("verdicts/d2")
	if passed, _ := checks(t, v); v["outcome"] != "fail" || passed["must-pass"] {
		t.Fatalf("the wrong change: %v", v)
	}

	ran := w.runner.count()
	w.sends(bob, "d3", "t1", body, right, 13)
	w.sends(olivia, "d4", "t1", body, beta.Diff{Base: strings.Repeat("0a", 20), Diff: right.Diff}, 14)
	w.sends(olivia, "d5", "t1", body, beta.Diff{Base: right.Base, Diff: strings.ReplaceAll(right.Diff, "-func", "-fun")}, 15)
	w.sends(olivia, "d6", "t1", body, beta.Diff{Base: right.Base}, 16)
	w.sends(olivia, "d7", "t1", body, beta.Diff{Base: "main", Diff: right.Diff}, 17)
	w.write(olivia, create("handins/d8", map[string]any{"problem": "p1", "task": "t1", "specHash": sha(body), "patch": beta.OnBoard + "d1",
		"diff": right.Diff, "base": right.Base, "author": "olivia", "createdAt": w.stamp(18)}))
	w.once(6)
	for id, want := range map[string]string{
		"d3": "only the problem's owners", "d4": "has no commit 0a0a", "d5": "doesn't apply to its base", "d6": "the diff is empty",
		"d7": "isn't the whole id of a commit", "d8": "not itself",
	} {
		refused(t, w.get("verdicts/"+id), CheckHandin, want)
	}
	if n := w.runner.count(); n != ran {
		t.Errorf("%d checks ran for what can't be checked", n-ran)
	}
}

// Such a change goes on the problem's branch and into a release like any other, and a
// checker that starts with an empty clone finds it again.
func TestCheckerFollowsDiffs(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[int]string{1: rightDouble})
	w.collects()
	right := w.diffOf(1, "main")
	w.sends(olivia, "d1", "t1", specBody("t1", sha(holdoutBody("t1"))), right, 10)
	w.once(1)
	if v := w.get("verdicts/d1"); v["outcome"] != "pass" {
		t.Fatal(v)
	}
	anew := func(name string) { w.worker.Repo.Dir = filepath.Join(t.TempDir(), name) }
	if _, err := right.Commit(context.Background(), (&Repo{Dir: w.remote}).with); err != nil { // as the job does
		t.Fatal(err)
	}
	w.work(2, "calc/half.go", halfDouble)
	w.build("d1 ht2")
	anew("second")
	w.merged(2)
	w.statusIs("t1", "done")
	w.release("merge", "d1 ht2")
	anew("third")
	w.merged(2)
	if r := w.get("tasks/t1")["released"]; r == nil {
		t.Error("the release brought it, and its task doesn't say so")
	}
}

// One that no longer fits on the branch goes back, as a pull request's does.
func TestCheckerSeesDiffsConflict(t *testing.T) {
	t.Parallel()
	w := newWorld(t, map[int]string{1: rightDouble})
	w.sends(olivia, "d1", "t1", specBody("t1", sha(holdoutBody("t1"))), w.diffOf(1, "main"), 10)
	w.once(1)
	onMain(t, w.remote, "calc/double.go", strings.Replace(baseDouble, "return", "return 7 +", 1))
	for range 2 { // the second look decides
		if _, err := w.worker.Conflicting(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if r := w.get("rejections/d1-conflict"); !strings.Contains(str(r, "reason"), "calc/double.go") {
		t.Error(r)
	}
}

// The job, the desk and the checker together take a diff all the way: to the branch, into
// the release request, and out with that. No pull request is made or closed for it.
func TestCheckerAndTheJobTakeDiffs(t *testing.T) {
	t.Parallel()
	w := newJobWorld(t, func(string) []string { return nil })
	pullRequest(t, w.remote, 1, rightDouble)
	d := w.diffOf(1, "main")
	git(t, w.remote, "branch", "-q", "-D", "pr-1")
	git(t, w.remote, "update-ref", "-d", "refs/pull/1/head")
	w.sends(olivia, "d1", "t1", specBody("t1", sha(holdoutBody("t1"))), d, 10)
	w.once(1)
	w.opened(2, "main", "calc/half.go", halfDouble)
	w.settle()
	w.branchHas("d1 ht2")
	if got := git(t, w.remote, "show", "beta:calc/double.go"); got != strings.TrimSpace(rightDouble) {
		t.Errorf("the branch has\n%s", got)
	}
	log := git(t, w.remote, "log", "--format=%s", "main..beta")
	if strings.Contains(log, "#0") || !strings.Contains(log, "(#2)") {
		t.Errorf("the branch's commits are\n%s", log)
	}
	request := slices.IndexFunc(w.said, func(l string) bool { return strings.Contains(l, "#0") })
	if request >= 0 {
		t.Errorf("the job says %q", w.said[request])
	}
	var release *githubtest.Pull
	for _, p := range w.hub.Pulls {
		if p.Head.Ref == "beta-release" && p.State == "open" {
			release = p
		}
	}
	if release == nil || strings.Contains(release.Body, "#0") || !strings.Contains(release.Body, "<!-- change:d1 -->") {
		t.Fatalf("the release request: %+v", release)
	}
	releases["rebase"](t, w.remote, "beta-release")
	w.hub.Merged(release)
	w.settle()
	if r := w.get("tasks/t1")["released"]; r == nil {
		t.Error("the release brought it, and its task doesn't say so")
	}
}

// The job puts nothing on the branch that isn't what the checker passed.
func TestTheJobKnowsTheDiffThatPassed(t *testing.T) {
	t.Parallel()
	w := newJobWorld(t, func(string) []string { return nil })
	pullRequest(t, w.remote, 1, rightDouble)
	pullRequest(t, w.remote, 2, wrongDouble)
	right, other := w.diffOf(1, "main"), w.diffOf(2, "main")
	w.sends(olivia, "d1", "t1", specBody("t1", sha(holdoutBody("t1"))), right, 10)
	w.once(1)
	w.job.Diff = func(context.Context, string) (beta.Diff, error) { return other, nil }
	_, err := w.job.Run(context.Background())
	if said := strings.Join(w.said, "\n") + fmt.Sprint(err); !strings.Contains(said, "passed the check") {
		t.Errorf("the job says %s", said)
	}
	if on := git(t, w.remote, "log", "--format=%B", "--all"); strings.Contains(on, "Flyerbase-Change: d1") {
		t.Error("it put another change on a branch than the one that passed")
	}
}
