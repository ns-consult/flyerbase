package job

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// with gives one of the ten lines of a file another text.
func with(line, text string) string { return strings.Replace(start, line+"\n", text+"\n", 1) }

// fruit is a change to a file of its own, with a test for it.
func fruit(file, name string) map[string]string {
	return map[string]string{file: with("two", "2 "+name), "tests/Test" + upper(name): file + " 2 " + name + "\n"}
}

func (w *world) saw(want string) {
	w.t.Helper()
	if !slices.ContainsFunc(w.said, func(s string) bool { return strings.Contains(s, want) }) {
		w.t.Fatalf("it didn't say %q, but:\n%s", want, strings.Join(w.said, "\n"))
	}
}

// A workflow of its own can test what the job puts together. What a person's push starts
// stays with the CI's, whatever tests the rest.
func TestCandidates(t *testing.T) {
	t.Parallel()
	for own, want := range map[string]string{"candidate.yml": "candidate.yml", "": "ci.yml"} {
		w := newWorld(t)
		w.job.Candidates = own
		w.passes("apples", fruit("a.txt", "apples"))
		w.settle()
		w.has("apples", "")
		w.offers("apples", true)
		for _, r := range w.hub.Runs {
			started := r.Event == "workflow_dispatch"
			if started && r.Workflow != want || !started && r.Workflow != "ci.yml" {
				t.Errorf("with %q, %s tested %s for a %s", own, r.Workflow, r.HeadBranch, r.Event)
			}
		}
		if w.ci() == 0 {
			t.Errorf("with %q, the job started nothing", own)
		}
	}
}

// What passes is on the branch by itself, and in a release request. From there a
// person takes it to the main branch, all or some of it.
func TestJob(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.runs()
	w.has("", "")
	if w.request() != nil {
		t.Fatal("a release of nothing")
	}
	w.runs()
	first := w.head("beta")
	w.runs()
	if got := w.head("beta"); got != first {
		t.Fatalf("with nothing new it went on to %s", got)
	}

	a := w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.runs()
	w.saw("The CI starts testing beta with apples and pears on it.")
	w.has("", "")
	w.runs()
	w.saw("The CI is testing beta with apples and pears on it")
	if n := w.settle(); n != 0 {
		t.Fatalf("the CI ran %d more times", n)
	}
	w.has("apples pears", "")
	p := w.offers("apples pears", true)
	if p.Title != "Release 2 changes from beta" {
		t.Fatalf("it is called %q", p.Title)
	}
	if by := w.git("log", "-1", "--format=%an <%ae> %cn", "beta-release"); by != "alice <7+alice@users.noreply.github.com> github-actions[bot]" {
		t.Fatalf("made by %s", by)
	}

	// The next one goes on top. What is there keeps its commits.
	was := w.head("beta")
	w.passes("plums", fruit("c.txt", "plums"))
	w.settle()
	w.has("apples pears plums", "")
	w.git("merge-base", "--is-ancestor", was, "beta~2")
	if got := w.git("rev-parse", "beta~2"); got != was {
		t.Fatalf("plums isn't on top of %s, but of %s", was, got)
	}
	w.offers("apples pears plums", true)

	// The person takes apples off. That is another release, which the CI has to pass.
	p = w.request()
	mark(p, "Make apples right", false)
	w.runs()
	w.offers("pears plums", false)
	if !strings.Contains(p.Body, "- [ ] **Make apples right** (#101)") || !strings.Contains(p.Body, "The tests are running on exactly what is ticked") {
		t.Fatalf("it says\n%s", p.Body)
	}
	w.settle()
	w.offers("pears plums", true)
	w.has("apples pears plums", "")

	w.squash(p)
	w.hub.Merged(p)
	w.check()
	w.runs()
	w.saw("Waiting for the CI to pass on main, with the last release in it.")
	w.saw("Closed #102")
	w.settle()
	w.has("apples", "")
	w.offers("apples", true)
	for n, state := range map[int]string{a: "open", a + 1: "closed", a + 2: "closed"} {
		if got := w.hub.Pulls[n].State; got != state {
			t.Errorf("#%d is %s", n, got)
		}
	}
	if c := w.hub.Comments[a+1]; len(c) != 1 || !strings.Contains(c[0], "`main` has this change since "+w.head("main")) {
		t.Errorf("#%d was told %q", a+1, c)
	}
}

// What doesn't go with the rest is left out, with the reason. The rest goes on.
func TestJobLeavesOut(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()

	main := w.head("main")
	w.passesOn(110, "cherries", main, map[string]string{"a.txt": with("two", "2 cherries"), "tests/TestCherries": "a.txt 2 cherries\n"})
	w.passesOn(111, "pears", main, fruit("b.txt", "pears"))
	// This one merges, but the apples are gone with it.
	w.passesOn(112, "jam", w.head("beta"), map[string]string{"a.txt": with("two", "2 jars"), "tests/TestJam": "a.txt 2 jars\n"})
	w.untested() // nobody ran the CI on its pull request
	jam := w.desk.Changes[3]
	if n := w.settle(); n != 2 {
		t.Errorf("the CI ran %d times, not with all of them and then without the last", n)
	}
	w.has("apples pears", "")
	w.offers("apples pears", true)
	want := []string{"cherries: It conflicts with the change for apples (#101) in a.txt. []",
		"jam: With it on beta this fails: Go tests: TestApples. Without it, that passes. [Go tests: TestApples]"}
	if !slices.Equal(w.left, want) {
		t.Errorf("left out\n%s\nwant\n%s", strings.Join(w.left, "\n"), strings.Join(want, "\n"))
	}

	// What broke something isn't tried again while the checker hasn't sent it back, and the
	// branch doesn't say it again.
	w.desk.Changes = append(w.desk.Changes, jam)
	was := w.head("beta")
	w.runs()
	if got := w.head("beta"); got != was {
		t.Errorf("beta went on to %s", got)
	}
	w.onMain("moves on", map[string]string{"d.txt": start})
	w.passes("plums", fruit("c.txt", "plums"))
	w.runs()
	w.saw("The CI starts testing beta with apples, pears and plums on it.")
	w.hub.Finish()
	w.runs()
	w.has("apples pears plums", "")
	w.onMain("moves on again", map[string]string{"e.txt": start})
	w.now = w.now.Add(6 * time.Hour)
	w.runs()
	w.saw("The CI starts testing beta with apples, pears and plums on it.")
}

// Whichever of several changes breaks something, the CI needs few runs to tell, and the
// others go on without it.
func TestJobFindsWhatBreaks(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		bad  string
		runs int // of the CI, at most
	}{
		"the first":  {"a", 5}, // with all five, with two, one and none, and with all but it
		"the middle": {"c", 4},
		"the last":   {"e", 4},
		"two":        {"bd", 7},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			files := map[string]string{}
			for _, f := range strings.Split("abcde", "") {
				files[f+"1.txt"], files["tests/TestOld"+upper(f)] = start, f+"1.txt one\n"
			}
			w.onMain("more files", files)
			w.settle()
			var good, left []string
			for i, f := range strings.Split("abcde", "") {
				files := map[string]string{f + "2.txt": f + "\n", "tests/Test" + upper(f): f + "2.txt " + f + "\n"}
				if strings.Contains(tc.bad, f) {
					files[f+"1.txt"] = with("one", "1")
					left = append(left, fmt.Sprintf("%s: With it on beta this fails: Go tests: TestOld%s. Without it, that passes. [Go tests: TestOld%[2]s]", f, upper(f)))
				} else {
					good = append(good, f)
				}
				w.passesOn(110+i, f, w.head("main"), files)
				w.untested()
			}
			// The main branch moves on meanwhile, and the search doesn't start over for that.
			was, n := w.head("main"), len(w.hub.Runs)
			for range 3 {
				w.runs()
				w.hub.Finish()
			}
			w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
			w.settle()
			if n = len(w.hub.Runs) - n - 1; n > tc.runs { // without the one on main
				t.Errorf("the CI ran %d times", n)
			}
			w.has(strings.Join(good, " "), was)
			w.offers(strings.Join(good, " "), true)
			if !slices.Equal(w.left, left) {
				t.Errorf("left out\n%s\nwant\n%s", strings.Join(w.left, "\n"), strings.Join(left, "\n"))
			}
		})
	}
}

// kept fails the test if a change came off the branch that still counts, and the branch
// doesn't say why. Its task would be open again.
func (w *world) kept(had []beta.Change, now beta.State) {
	w.t.Helper()
	for _, c := range had {
		lists := slices.ContainsFunc(w.desk.Changes, func(x desk.Change) bool { return x.Handin == c.Handin })
		on := slices.ContainsFunc(now.Changes, func(x beta.Change) bool { return x.Handin == c.Handin })
		out := slices.ContainsFunc(now.Out, func(x beta.Out) bool { return x.Handin == c.Handin })
		if lists && !on && !out {
			w.t.Fatalf("%s came off beta, which has %+v", c.Task, now)
		}
	}
}

// What the branch has stays there while the job looks for what breaks something, though
// the CI passes on some of it first.
func TestJobKeepsWhatCounts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	main := w.head("main")
	for i, f := range []string{"a", "b", "c"} {
		w.passesOn(110+i, f, main, map[string]string{f + "2.txt": f + "\n"})
	}
	w.settle()
	had := w.has("a b c", "").Changes
	docs := w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
	w.passes("figs", map[string]string{"a.txt": with("one", "1 figs")})
	w.untested()
	for range 6 {
		w.runs()
		w.kept(had, w.onBeta())
		w.hub.Finish()
	}
	w.settle()
	w.has("a b c", docs)
	if want := "figs: With it on beta this fails: Go tests: TestMain. Without it, that passes. [Go tests: TestMain]"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// A change waits for the CI on its own pull request, which runs anyway, and one that
// fails there gets no further.
func TestJobAsksItsOwnCI(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.last().Status, w.last().Conclusion = "in_progress", ""
	w.passes("pears", fruit("b.txt", "pears"))
	w.last().Status, w.last().Conclusion = "completed", "success"
	w.hub.Runs[1].Status, w.hub.Runs[1].Conclusion = "in_progress", ""
	w.runs()
	w.saw("The change for apples (#101) waits for the CI on its own pull request.")
	w.saw("The CI starts testing beta with pears on it.")
	w.settle()
	w.has("pears apples", "")

	// One failure can be the machine's.
	w.hub.Flakes = 1
	w.passes("plums", fruit("c.txt", "plums"))
	w.runs()
	w.saw("The change for plums (#103) failed the CI on its own pull request, which tries once more.")
	w.settle()
	w.has("pears apples plums", "")
	w.hub.Flakes = 1
	w.passes("figs", map[string]string{"figs.txt": "figs\n"})
	w.hub.Refuse = githubtest.No(http.MethodPost, "rerun-failed-jobs", http.StatusForbidden)
	w.runs()
	w.saw("The change for figs (#104) failed the CI on its own pull request, which can't try again: GitHub: POST /repos/acme/app/actions/runs/")
	w.saw("/rerun-failed-jobs: status 403: no. So it is tested with the others.")
	w.hub.Refuse = nil
	w.settle()
	w.has("pears apples plums figs", "")
	if len(w.left) != 0 {
		t.Fatalf("left out %q", w.left)
	}

	w.passes("jam", map[string]string{"a.txt": with("two", "2 jars")})
	if n := w.settle(); n != 0 {
		t.Errorf("the CI ran %d times on the others with it", n)
	}
	w.has("pears apples plums figs", "")
	if want := "jam: The CI of its own pull request fails: Go tests: TestApples. [Go tests: TestApples]"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// The CI cancels what it is at for a pull request when it starts something else there. So
// it gets no second try at a commit that its maker has already mended.
func TestJobLeavesTheNewerCommitAlone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("pears", fruit("b.txt", "pears"))
	w.hub.Flakes = 1
	old := w.passes("apples", fruit("a.txt", "apples"))
	failed, handedIn := w.last(), w.hub.Pulls[old].Head.SHA
	mended := w.head("main")
	w.hub.Pulls[old].Head.SHA = mended
	w.hub.Test("pull_request", "work-apples", mended)
	newer := w.last()
	w.runs()
	if failed.RunAttempt != 1 || failed.Status != "completed" || newer.Status != "queued" {
		t.Errorf("the CI is at try %d of the old commit (%s), and the newer one's is %s", failed.RunAttempt, failed.Status, newer.Status)
	}
	w.check()
	if want := "apples: Its pull request has a newer commit by now. This one failed the CI: Go tests: TestNetwork. [Go tests: TestNetwork]"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
	w.settle()
	w.has("pears", "")

	// One that passed is as good as before, whatever its pull request has by now.
	w.passes("plums", fruit("c.txt", "plums"))
	w.hub.Pulls[w.n+100].Head.SHA = handedIn
	w.settle()
	w.has("pears plums", "")
}

// Anyone can open a pull request from a branch of the same name. What the CI says there
// isn't an answer.
func TestJobAsksForItself(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.runs()
	w.hub.Test("pull_request", "beta-next", w.head("beta-next"))
	w.last().Status, w.last().Conclusion = "completed", "success"
	w.runs()
	w.saw("The CI is testing beta with apples on it: https://github.com/acme/app/actions/runs/")
	w.has("", "")
	w.settle()
	w.has("apples", "")

	// GitHub can take a moment to list a run that it was just asked for.
	w.passes("pears", fruit("b.txt", "pears"))
	refuse := w.hub.Refuse
	w.hub.Refuse = func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/dispatches") {
			w.hub.Late = 6 // more than one run asks for
		}
		return 0, ""
	}
	w.job.Settle = 5 * time.Second
	n := len(w.hub.Runs)
	w.runs()
	w.saw("The CI starts testing beta with apples and pears on it.")
	w.runs()
	w.saw("The CI is testing beta with apples and pears on it: https://github.com/acme/app/actions/runs/")
	if n = len(w.hub.Runs) - n; n != 1 {
		t.Errorf("the CI was asked %d times", n)
	}
	w.hub.Refuse = refuse
}

// While the CI is at something, a look finds nothing new, takes none of the calls that GitHub
// counts, and so the next one is soon.
func TestJobLooksOften(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	for i, name := range []string{"apples", "pears", "plums"} {
		w.passes(name, fruit(string(rune('a'+i))+".txt", name))
	}
	w.runs()
	w.saw("The CI starts testing beta with apples, pears and plums on it.")
	if w.again <= time.Minute {
		t.Errorf("after a look that found all of that out, the next one is due in %s", w.again)
	}
	for range 3 {
		calls, same := len(w.hub.Calls), w.hub.Same
		w.runs()
		w.saw("The CI is testing beta with apples, pears and plums on it: ")
		if calls, same = len(w.hub.Calls)-calls, w.hub.Same-same; calls == 0 || same != calls || w.again != 30*time.Second {
			t.Errorf("GitHub had nothing new for %d of %d calls, and the next look is due in %s", same, calls, w.again)
		}
	}
	w.settle()
	w.has("apples pears plums", "")
}

// A failure of the CI's own takes nothing off, and one that keeps ending without an
// answer needs a person.
func TestJobAsksTwice(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.hub.Flakes = 1
	w.runs()
	w.hub.Finish()
	w.runs()
	w.saw("The CI failed once on beta with apples on it, and tries again: https://github.com/acme/app/actions/runs/3")
	if n := w.settle(); n != 0 {
		t.Errorf("the CI started %d more runs", n)
	}
	w.has("apples", "")

	w.passes("pears", fruit("b.txt", "pears"))
	w.hub.Flakes = 1
	w.runs()
	w.hub.Finish()
	w.hub.Refuse = githubtest.No(http.MethodPost, "rerun-failed-jobs", http.StatusForbidden)
	w.runs()
	w.saw("The CI failed once on beta with apples and pears on it, and GitHub doesn't run that again: ")
	w.saw("The CI starts testing beta with apples and pears on it.")
	w.hub.Refuse = nil
	w.settle()
	w.has("apples pears", "")

	w.passes("plums", fruit("c.txt", "plums"))
	w.hub.Cut = 2
	w.settle()
	w.has("apples pears plums", "")

	w.passes("figs", map[string]string{"figs.txt": "figs\n"})
	w.hub.Cut = 3
	for range 3 {
		w.runs()
		w.hub.Finish()
	}
	const want = "the CI ended 3 times on beta with apples, pears, plums and figs on it without an answer. " +
		"Its runs are at https://github.com/acme/app/actions?query=branch%3Abeta-next"
	if err := w.run(); err == nil || err.Error() != want {
		t.Errorf("the job: %v\nwant %s", err, want)
	}
	w.offers("apples pears plums", true)
	if len(w.left) != 0 {
		t.Errorf("left out %q", w.left)
	}
}

// The main branch can fail where its own run of the CI didn't. No change gets the blame
// for that.
func TestJobMainFails(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.settle()
	good := w.head("main")
	w.hub.Blind = true
	bad := w.onMain("breaks", map[string]string{"tests/TestBroken": "a.txt none\n"})
	w.settle()
	if into := w.onBeta().Into; into != bad { // it can't know better yet
		t.Fatalf("with nothing on it, beta is on %s", into)
	}
	w.passes("apples", fruit("a.txt", "apples"))
	w.untested()
	w.settle()
	w.has("apples", good)
	if len(w.left) != 0 {
		t.Fatalf("left out %q", w.left)
	}
	w.runs()
	w.saw("The CI fails on " + bad[:12] + " of main with nothing else on it, so beta isn't built on that: https://github.com/acme/app/actions/runs/")

	w.onMain("repairs", map[string]string{"tests/TestBroken": "a.txt one\n"})
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.has("apples pears", "")
	w.offers("apples pears", true)
}

// jam is a change on top of the apples: it changes the same line.
func jam() map[string]string {
	return map[string]string{"a.txt": with("two", "2 apples, 3 jars"), "tests/TestJam": "a.txt 3 jars\n"}
}

// A change that a person turned down comes off, and one that builds on it too, if it
// can't do without. The others stay.
func TestJobTurnedDown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.passes("jam", jam())
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	if s := w.has("apples jam pears", ""); !slices.Equal(s.Changes[1].Needs, []string{"apples"}) || s.Changes[0].Needs != nil || s.Changes[2].Needs != nil {
		t.Fatalf("beta says %+v", s.Changes)
	}
	p := w.offers("apples jam pears", true)

	w.drop("apples")
	w.runs()
	w.offers("apples jam pears", false)
	if want := "**Not ready.** `beta` is being built anew without “apples”, which no longer counts. This is a draft until that is through."; !strings.Contains(p.Body, want) {
		t.Fatalf("it says\n%s\nwant %s", p.Body, want)
	}
	w.settle()
	w.has("pears", "")
	w.offers("pears", true)
	w.saw("The change for jam (#102) waits for another change for apples, which it builds on: beta doesn't have the last one any more.")
	if w.left != nil {
		t.Errorf("left out %q", w.left)
	}

	w.drop("pears")
	w.runs()
	w.saw("Nothing waits for a release any more, so #900 is closed.")
	w.settle()
	w.has("", "")
	if p.State != "closed" || p.Title != "Release from beta" || w.request() != nil {
		t.Errorf("the request is %+v", p)
	}
	w.passes("plums", fruit("c.txt", "plums"))
	w.settle()
	if p := w.offers("plums", true); p.Number != 901 || p.Title != "Release: Make plums right" {
		t.Errorf("the next request is #%d %q", p.Number, p.Title)
	}

	// The CI stops testing what doesn't count any more, so that the next line gets its turn.
	w.passes("figs", map[string]string{"figs.txt": "figs\n"})
	w.runs()
	figs := w.last()
	w.drop("figs")
	w.passes("cherries", map[string]string{"cherries.txt": "cherries\n"})
	figs.Status, figs.Conclusion = "in_progress", ""
	w.runs()
	if figs.Conclusion != githubtest.Stopped {
		t.Errorf("the CI's run on the figs is %+v", figs)
	}
	w.settle()
	w.has("plums cherries", "")

	// Nothing was released, so the pull requests are their agents' to go on with.
	for n, p := range w.hub.Pulls {
		if n < 900 && p.State != "open" || len(w.hub.Comments[n]) != 0 {
			t.Errorf("#%d is %s and has the comments %q", n, p.State, w.hub.Comments[n])
		}
	}
}

// What builds on a change that was turned down goes with the next one for the same task,
// and in one go with it, though it passed before that. Until then the others go on. It only
// goes back to its agent if the next one is made in a way that it conflicts with.
func TestJobMadeAnew(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.passes("jam", jam())
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.has("apples jam pears", "")

	w.drop("apples")
	w.settle()
	w.has("pears", "")
	w.passes("plums", fruit("c.txt", "plums"))
	w.settle()
	w.has("pears plums", "")
	w.saw("The change for jam (#102) waits for another change for apples")
	w.passes("apples", fruit("a.txt", "apples"))
	if n := w.settle(); n != 1 {
		t.Errorf("the CI ran %d times, not once with both", n)
	}
	if s := w.has("pears plums apples jam", ""); !slices.Equal(s.Changes[3].Needs, []string{"apples"}) {
		t.Errorf("beta says %+v", s.Changes)
	}
	if w.left != nil {
		t.Errorf("left out %q", w.left)
	}

	w.drop("apples")
	w.settle()
	w.passes("apples", map[string]string{"a.txt": with("two", "2 golden ones"), "tests/TestApples": "a.txt 2 golden ones\n"})
	w.settle()
	w.has("pears plums apples", "")
	if want := []string{"jam: It conflicts with the change for apples (#106) in a.txt. []"}; !slices.Equal(w.left, want) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// The branch follows the main one now and then, and at once if the two conflict. It
// takes only what the CI passed there.
func TestJobFollowsMain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	was := w.head("beta")
	newer := w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
	broken := w.onMain("breaks", map[string]string{"tests/TestBroken": "a.txt none\n"})
	w.hub.Test("pull_request", "main", broken) // from someone's fork, on what it merges into
	w.last().Status, w.last().Conclusion = "completed", "success"
	w.write("docs again [skip ci]", map[string]string{"docs.txt": "docs again\n"})
	if n := w.settle(); n != 0 || w.head("beta") != was {
		t.Fatalf("the CI ran %d times for a newer commit of main", n)
	}
	w.now = w.now.Add(6 * time.Hour)
	if n := w.settle(); n != 1 {
		t.Errorf("the CI ran %d times", n)
	}
	w.has("apples", newer)
	w.offers("apples", true)

	w.onMain("quinces", map[string]string{"tests/TestBroken": "", "a.txt": with("two", "2 quinces")})
	w.settle()
	w.has("", "")
	if want := "apples: It conflicts with main in a.txt. []"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// The main branch may move on each time that the CI is through with something. What
// passed goes on the branch all the same.
func TestJobMainIsFaster(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	was := w.head("main")
	w.runs()
	w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
	w.runs()
	w.has("apples", was)
	w.offers("apples", true)
}

// What the CI fails on may be the main branch's mistake, which shows only with a change on
// it. Once it is mended there, a person can have the job start over on the newest commit,
// in place of leaving that change out.
func TestJobNewest(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.onMain("a mistake", map[string]string{"new.txt": "wrong\n"})
	w.settle()
	w.passes("apples", fruit("a.txt", "apples"))
	w.passesOn(111, "pears", w.head("main"), map[string]string{"b2.txt": "b\n", "tests/TestPears": "new.txt right\n"})
	w.untested()
	w.runs() // the CI is on both, on the commit with the mistake
	was := w.head("beta-next")
	mended := w.onMain("mended", map[string]string{"new.txt": "right\n"})
	w.runs()
	if w.head("beta-next") != was {
		t.Fatal("it starts over by itself")
	}

	w.job.Newest = true
	w.runs()
	w.job.Newest = false
	if w.head("beta-next") == was {
		t.Fatal("it doesn't start over on the newest commit")
	}
	w.settle()
	w.has("apples pears", mended)
	w.offers("apples pears", true)
	if len(w.left) != 0 {
		t.Errorf("left out %q", w.left)
	}

	// With nothing newer there, it asks for no test.
	w.job.Newest = true
	if n := w.settle(); n != 0 {
		t.Errorf("the CI ran %d times for what it passed on", n)
	}
	w.has("apples pears", mended)
}

// Agents start from the branch. So it follows the main one at once when that costs no
// test, and when someone took back what they would build on.
func TestJobFollowsAtOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.settle()
	w.has("", "")
	w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
	if n := w.settle(); n != 0 {
		t.Errorf("the CI ran %d times for a branch with nothing on it", n)
	}
	w.has("", "")

	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	was := w.has("apples", "").Into
	for _, message := range []string{"More docs", "Not a thing to Revert \"docs\"\n\nIt says that this reverts commit " + was} {
		w.onMain(message, map[string]string{"docs.txt": message})
		w.settle()
		w.has("apples", was)
	}
	for _, message := range []string{"Revert \"docs\" (#7)\n\nReverts acme/app#6", "Without the docs\n\nThis reverts commit " + was + "."} {
		w.onMain(message, map[string]string{"docs.txt": message})
		w.settle()
		w.has("apples", "")
	}
	w.offers("apples", true)
}

// Nothing is left out because the branch is behind the main one: what started from there
// waits until it has followed.
func TestJobWaitsForMain(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("pears", fruit("b.txt", "pears"))
	w.runs() // the CI is on the pears now
	w.write("quinces", map[string]string{"a.txt": with("two", "2 quinces")})
	quinces := w.head("main")
	w.passesOn(120, "plums", quinces, map[string]string{"a.txt": with("two", "2 plums"), "tests/TestPlums": "a.txt 2 plums\n"})
	const waits = "The change for plums (#120) waits until beta is built on a newer commit of main."
	had := w.hub.Runs
	w.hub.Runs = slices.DeleteFunc(slices.Clone(had), func(r *githubtest.Run) bool { return r.HeadBranch == "main" }) // GitHub keeps them for some time only
	w.runs()
	w.saw(waits)
	w.hub.Runs = had
	w.runs()
	w.saw(waits)
	w.settle()
	w.saw(waits)
	if s := w.onBeta(); len(s.Changes) != 1 || len(s.Out) != 0 || s.Into == quinces {
		t.Fatalf("beta has %+v", s)
	}

	// The CI passes there while it is on something else.
	w.passes("figs", fruit("c.txt", "figs"))
	w.runs()
	w.hub.Test("push", "main", quinces)
	w.hub.Finish()
	w.hub.Runs[len(w.hub.Runs)-2].Status = "in_progress" // that of the figs
	w.runs()
	w.saw(waits)
	w.settle()
	w.has("pears figs plums", quinces)
	if len(w.left) != 0 {
		t.Errorf("left out %q", w.left)
	}
}

// squash merges the release request as one commit, whose message GitHub makes of all of
// them.
func (w *world) squash(p *githubtest.Pull) {
	w.git("merge", "-q", "--squash", "beta-release")
	w.git("commit", "-q", "-m", p.Title+" (#900)\n\n"+w.git("log", "--reverse", "--format=* %B", "main..beta-release"))
}

// However a person merges the release request, what it brought is off the branch and its
// pull requests are closed. What passed meanwhile is in the next one.
func TestJobReleased(t *testing.T) {
	t.Parallel()
	for name, merge := range map[string]func(w *world, p *githubtest.Pull){
		"a merge commit": func(w *world, p *githubtest.Pull) {
			w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
			w.git("merge", "-q", "--no-ff", "-m", "Merge pull request #900 from acme/beta-release\n\n"+p.Title, "beta-release")
		},
		"rebased": func(w *world, _ *githubtest.Pull) {
			w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
			w.git("cherry-pick", "main..beta-release")
		},
		"fast-forward": func(w *world, _ *githubtest.Pull) { w.git("merge", "-q", "--ff-only", "beta-release") },
		"squashed":     (*world).squash,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.passes("apples", fruit("a.txt", "apples"))
			w.settle()
			w.passes("jam", jam())
			w.settle()
			p := w.offers("apples jam", true)
			w.passes("plums", fruit("c.txt", "plums"))
			merge(w, p)
			w.hub.Merged(p)
			w.settle()
			w.has("plums", "")
			w.offers("plums", true)
			for n, state := range map[int]string{101: "closed", 102: "closed", 103: "open"} {
				if got := w.hub.Pulls[n].State; got != state {
					t.Errorf("#%d is %s", n, got)
				}
			}
			if len(w.hub.Comments) != 2 || len(w.left) != 0 {
				t.Errorf("commented %v, left out %v", w.hub.Comments, w.left)
			}
		})
	}
}

// What was released is off the desk's list. So the branch doesn't go back behind that:
// not for what the CI is testing, and not when the release's own commit fails.
func TestJobKeepsWhatIsReleased(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.settle()
	was := w.head("main")
	w.passes("pears", fruit("b.txt", "pears"))
	w.runs()
	w.saw("The CI starts testing beta with pears on it.")
	w.passesOn(110, "apples", was, fruit("a.txt", "apples"))
	w.onMain("Make apples right (#110)\n\nFlyerbase-Change: apples-110", fruit("a.txt", "apples")) // by a person
	w.check()
	w.runs()
	w.saw("The CI starts testing beta with pears on it.")
	w.settle()
	w.has("pears", "")

	p := w.offers("pears", true)
	w.hub.Blind = true
	w.onMain("breaks", map[string]string{"tests/TestBroken": "a.txt none\n"})
	w.squash(p)
	w.hub.Merged(p)
	w.settle()
	release := w.head("main")
	w.passes("plums", fruit("c.txt", "plums"))
	w.untested()
	w.settle()
	w.saw("Waiting for the CI to pass on main, with the last release in it.")
	if s := w.onBeta(); s.Into != release || len(s.Changes) != 0 || len(w.left) != 0 {
		t.Fatalf("beta has %+v, not the release %s, and left out %q", s, release, w.left)
	}
	w.onMain("repairs", map[string]string{"tests/TestBroken": "a.txt one\n"})
	w.settle()
	w.has("plums", "")
}

// A release that someone took back as a whole blames none of its changes: they are on
// the branch again, and in the next release request.
func TestJobReleaseTakenBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	p := w.offers("apples pears", true)
	w.squash(p)
	w.git("revert", "--no-edit", "HEAD")
	w.hub.Merged(p)
	w.runs()
	w.saw("main has apples and pears since beta was built. The next release request comes once that is built on it.")
	if w.request() != nil {
		t.Fatal("it asks for a release that the main branch had")
	}
	w.settle()
	w.has("apples pears", "")
	if p := w.offers("apples pears", true); p.Number != 901 {
		t.Errorf("the next request is #%d", p.Number)
	}
	if len(w.hub.Comments) != 0 {
		t.Errorf("commented %v", w.hub.Comments)
	}
}

// mark changes a box in the release request, as GitHub's page does.
func mark(p *githubtest.Pull, title string, on bool) {
	from, to := "- [x] **"+title, "- [ ] **"+title
	if on {
		from, to = to, from
	}
	p.Body = strings.ReplaceAll(strings.Replace(unix(p.Body), from, to, 1), "\n", "\r\n")
}

// A person chooses what a release takes by its ticks. What needs a change without one
// waits too, and the CI has to pass on exactly what is left.
func TestJobChoose(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.passes("jam", jam())
	w.passes("figs", map[string]string{"figs.txt": "figs\n", "tests/TestFigs": "figs.txt figs\nb.txt 2 pears\n"})
	w.settle()
	p := w.offers("apples pears jam figs", true)
	says := func(want string) {
		t.Helper()
		if !strings.Contains(p.Body, want) {
			t.Fatalf("it says\n%s\nwant %s", p.Body, want)
		}
	}

	mark(p, "Make apples right", false)
	w.runs()
	w.saw("The CI starts testing a release with only pears and figs.")
	w.offers("pears figs", false)
	says("**Not ready yet.** The tests are running on exactly what is ticked. This is a draft until they have passed.")
	says("_Waits, because it doesn't merge without “Make apples right”._")
	w.runs()
	w.saw("The CI is testing a release with only pears and figs: https://github.com/acme/app/actions/runs/")
	w.settle()
	w.offers("pears figs", true)
	says("**2 changes passed every check and are on `beta`.** Merging this puts them on `main`. Nothing else does.")

	// Nobody can see from the files that figs needs pears. The CI does.
	mark(p, "Make pears right", false)
	w.settle()
	w.offers("figs", false)
	says("**Not ready.** With exactly these ticks, this fails: Go tests: TestFigs ([look](https://github.com/acme/app/actions/runs/")
	says("One of the ticked changes needs one that isn't. Tick that too, or take the tick off both.")

	mark(p, "Make figs right", false)
	mark(p, "Make jam right", false)
	w.settle()
	if says("**Nothing is ticked**, so there is nothing to release."); !p.Draft || p.Title != "Not ready: Release from beta" {
		t.Errorf("the request is %+v", p)
	}
	for _, task := range []string{"apples", "pears", "jam", "figs"} {
		mark(p, "Make "+task+" right", true)
	}
	if n := w.settle(); n != 0 {
		t.Errorf("the CI ran %d times on what is on beta", n)
	}
	w.offers("apples pears jam figs", true)
	w.has("apples pears jam figs", "")
}

// What an agent found that read a change is in the release request by the next run.
// It stops nothing, and leaves alone what the person has chosen.
func TestJobSaysWhatAgentsFound(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	const none = "No other agent has read it yet."
	if p := w.offers("apples pears", true); strings.Contains(p.Body, none) {
		t.Fatalf("nobody is asked to read it, and it says\n%s", p.Body)
	}
	w.desk.GetsRead = true
	w.runs()
	p := w.offers("apples pears", true)
	if strings.Count(p.Body, none) != 2 {
		t.Fatalf("before anyone has read them, it says\n%s", p.Body)
	}
	mark(p, "Make pears right", false)
	w.now = w.now.Add(time.Hour) // the job doesn't stay awake for the first reading any more
	w.settle()
	runs := len(w.hub.Runs)

	w.desk.Changes[0].Readings = []desk.Reading{{Handin: "apples-101", Task: "apples", Model: "gemini-3-pro", Objects: true, Says: "Green ones stay red."}}
	w.runs()
	p = w.offers("apples", true)
	for text, n := range map[string]int{none: 1, "**An agent (gemini-3-pro) read it and objects:** Green ones stay red.": 1,
		"**An agent that read it objects to “Make apples right”.** ": 1, "- [ ] **Make pears right**": 1} {
		if strings.Count(p.Body, text) != n {
			t.Fatalf("it doesn't say %q %d times, but\n%s", text, n, p.Body)
		}
	}
	if n := len(w.hub.Runs); n != runs || w.again != 0 {
		t.Fatalf("an objection had the CI run %d more times, and the job wants to run again in %s", n-runs, w.again)
	}
	w.has("apples pears", "")

	// One about a change that isn't ticked is only beside that.
	w.desk.Changes[1].Readings = []desk.Reading{{Handin: "pears-102", Task: "pears", Model: "gemini-3-pro", Objects: true, Says: "Too soft."}}
	w.runs()
	if p = w.offers("apples", true); !strings.Contains(p.Body, "objects to “Make apples right”.**") || !strings.Contains(p.Body, "read it and objects:** Too soft.") {
		t.Fatalf("it says\n%s", p.Body)
	}
}

// GitHub tells nobody what the desk's checker and its agents are at. So the job stays
// awake while that can still put a change on the list or take one off, and acts on it. It
// doesn't for what takes a person.
func TestJobWaitsForTheDesk(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	goesOn := " The next run goes on from there."
	awake := func(when string, want ...string) {
		t.Helper()
		w.runs()
		var got []string
		for _, l := range w.said {
			if l, ok := strings.CutSuffix(l, goesOn); ok {
				got = append(got, l)
			}
		}
		if !slices.Equal(got, want) || (w.again != 0) != (len(want) > 0) {
			t.Fatalf("%s, it goes on in %s for %q, want %q. It said:\n%s", when, w.again, got, want, strings.Join(w.said, "\n"))
		}
	}
	awake("with nothing under way")

	// The CI on a change's own pull request can be through before the checker is.
	w.desk.Checking = 1
	awake("with one hand-in", "A hand-in waits for the checker's verdict.")
	w.desk.Checking = 2
	awake("with two", "2 hand-ins wait for the checker's verdict.")
	w.desk.Checking = 0
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.has("apples pears", "")

	// A change that nobody has read may still come off for what they find.
	w.desk.GetsRead = true
	w.now = w.desk.Changes[0].PassedAt.Add(58 * time.Minute)
	awake("59 minutes after the first one passed", "No agent has read what passed for apples and pears yet.")
	awake("after an hour", "No agent has read what passed for pears yet.")
	reading := desk.Reading{Handin: "pears-102", Task: "pears", Model: "gemini-3-pro", Says: "Fine.", At: w.now}
	reads := func(change func(r *desk.Reading)) {
		change(&reading)
		w.desk.Changes[1].Readings = []desk.Reading{{Handin: "pears-102", Says: "Fine too.", At: w.now}, reading}
	}
	reads(func(*desk.Reading) {})
	awake("once they were read")
	reads(func(r *desk.Reading) { r.Objects = true })
	awake("after an objection without a test, which takes a person")

	const unsettled = "An agent's test against what passed for pears isn't settled yet."
	for _, tc := range []struct {
		when string
		test desk.Brought
		want []string
	}{
		{"before the checker has tried its test", desk.Brought{}, []string{unsettled}},
		{"with a test that shows nothing", desk.Brought{Result: desk.TestsShowNothing}, nil},
		{"with one that the change fails", desk.Brought{Result: desk.TestsShow}, []string{unsettled}},
		{"with a second agent against it", desk.Brought{Result: desk.TestsShow, Opinion: &desk.Opinion{}}, nil},
		{"with a second agent for it", desk.Brought{Result: desk.TestsShow, Opinion: &desk.Opinion{Agrees: true}}, []string{unsettled}},
	} {
		reads(func(r *desk.Reading) { r.Test = &tc.test })
		awake(tc.when, tc.want...)
	}
	reads(func(r *desk.Reading) { r.At = w.now.Add(-4*time.Hour + 2*time.Minute) })
	awake("almost four hours after the objection", unsettled)
	awake("after four hours")

	w.job.Dry = true
	w.desk.Checking = 1
	w.runs() // world checks that a dry run doesn't come back
	w.saw("A hand-in waits for the checker's verdict." + goesOn)
	w.job.Dry, w.desk.Checking = false, 0

	// The desk turned it down.
	w.drop("pears")
	w.settle()
	w.has("apples", "")
}

// The request is a person's: the job opens none that they closed, goes on with one that
// they opened, and leaves alone what they change meanwhile.
func TestJobRequest(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.hub.Refuse = githubtest.No(http.MethodPost, "/pulls", http.StatusForbidden)
	w.settle()
	w.saw("Open the release request by hand, and the next run goes on with it: https://github.com/acme/app/compare/main...beta-release?body=")
	w.saw("It can do that by itself if you let GitHub Actions create pull requests, in the repository's settings under Actions, General, Workflow permissions. " +
		"(GitHub: POST /repos/acme/app/pulls: status 403: no)")
	w.has("apples", "")
	w.hub.Refuse = nil

	p := w.hub.Open(950, "beta-release", w.head("beta-release"), "beta-release")
	w.settle()
	if got := w.offers("apples", true); got != p || p.Title != "Release: Make apples right" {
		t.Fatalf("the request is %+v", got)
	}

	p.State = "closed"
	w.settle()
	w.saw("Someone closed the release request #950, so there is a new one only for something else.")
	if got := w.request(); got != nil {
		t.Fatalf("there is a new request: %+v", got)
	}
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	p = w.offers("apples pears", true)

	w.passes("plums", fruit("c.txt", "plums"))
	w.runs()
	w.hub.Finish()
	unticks := func(title string) {
		w.hub.Refuse = func(r *http.Request) (int, string) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, fmt.Sprintf("/pulls/%d", p.Number)) {
				mark(p, title, false)
			}
			return 0, ""
		}
		w.runs()
		w.saw(fmt.Sprintf("Someone changed the release request #%d meanwhile. The next run goes on from there.", p.Number))
		w.hub.Refuse = nil
	}
	unticks("Make apples right")
	if strings.Contains(p.Body, "plums") || !strings.Contains(p.Body, "- [ ] **Make apples right") {
		t.Fatalf("it says\n%s", p.Body)
	}
	w.settle()
	w.offers("pears plums", true)
	unticks("Make pears right") // in a run that has nothing else to do
	w.settle()
	w.offers("plums", true)

	// Its lines end otherwise since a person edited it, which is no reason to write it again.
	p.Body, w.hub.Calls = strings.ReplaceAll(p.Body, "\n", "\r\n"), nil
	w.runs()
	if c := strings.Join(w.hub.Calls, "\n"); strings.Contains(c, http.MethodPatch) || !strings.Contains(c, http.MethodGet) {
		t.Errorf("the run called\n%s", c)
	}
}

// GitHub may let only people make a draft of a pull request, and end one. The rest goes on,
// and the title says how far the release is.
func TestJobDraft(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.hub.Refuse = githubtest.No(http.MethodPost, "/graphql", http.StatusForbidden)
	w.settle()
	p := w.offers("apples pears", true)

	mark(p, "Make pears right", false)
	w.runs()
	w.saw("#900 is still marked as ready, and it isn't: GitHub: POST /graphql: status 403: no")
	if p.Draft || p.Title != "Not ready: Release: Make apples right" {
		t.Fatalf("the request is %+v", p)
	}
	w.settle()
	w.offers("apples", true)

	p.Draft = true // by a person
	w.runs()
	w.saw("#900 is still marked as a draft, so press **Ready for review** there: GitHub: POST /graphql: status 403: no")
	if !p.Draft || p.Title != "Release: Make apples right" {
		t.Fatalf("the request is %+v", p)
	}
}

// Someone else can push to the branch. The next build takes that off, and keeps it in
// the branch's history.
func TestJobSomeonePushes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	// The second one says what the job's own newest commit does, as an amended one would.
	for _, message := range []string{"by hand", w.git("log", "-1", "--format=%B", "beta")} {
		w.git("checkout", "-q", "beta")
		theirs := w.write(message, map[string]string{"b.txt": with("two", "2 by hand")})
		w.git("checkout", "-q", "main")
		w.settle()
		w.has("apples", "")
		w.offers("apples", true)
		w.git("merge-base", "--is-ancestor", theirs, "beta")
		if got := w.git("show", "beta:b.txt") + "\n"; got != start {
			t.Errorf("b.txt is\n%s", got)
		}
	}
}

// What passed is for the CI to say, of that very commit, whatever the branch says is
// there.
func TestJobReadyByTheCI(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.hub.Refuse = githubtest.No(http.MethodPost, "/pulls", http.StatusForbidden)
	w.settle()
	w.hub.Refuse = nil
	was := w.head("beta")
	w.desk.Changes[0].Title = "Make apples red" // which is in the message of its commit
	w.runs()
	w.offers("apples", false)
	if n := w.settle(); n != 0 {
		t.Errorf("the CI ran %d more times", n)
	}
	w.offers("apples", true)
	if got := w.head("beta"); got != was {
		t.Errorf("beta went on to %s", got)
	}

	figs := map[string]string{"figs.txt": "figs\n", "tests/TestFigs": "a.txt two\n"}
	w.passesOn(110, "figs", w.head("main"), figs)
	s := w.onBeta()
	s.Changes = append(s.Changes, beta.Change{Task: "figs", Handin: "figs-110", Head: w.desk.Changes[1].Head})
	last, err := s.Line()
	if err != nil {
		t.Fatal(err)
	}
	w.git("checkout", "-q", "beta")
	w.write("By hand\n\n"+last, figs)
	w.git("checkout", "-q", "main")
	w.runs()
	w.offers("apples figs", false)
	w.settle()
	w.has("apples", "")
	w.offers("apples", true)
	if want := "figs: With it on beta this fails: Go tests: TestFigs. Without it, that passes. [Go tests: TestFigs]"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// Any step can fail, and a run can be cut off after it. The next runs get to the same
// end.
func TestJobFailsAndGoesOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	failed, tried := 0, map[string]bool{}
	settle := func() {
		w.settles(func(error) { failed++ })
	}
	w.hub.Refuse = func(r *http.Request) (int, string) { // each call fails the first time
		if call := r.Method + " " + r.URL.Path; r.Method != http.MethodGet && !tried[call] {
			tried[call] = true
			return http.StatusBadGateway, "no"
		}
		return 0, ""
	}
	w.passes("apples", fruit("a.txt", "apples"))
	w.refusePush()
	settle()
	w.passes("jam", jam())
	w.passes("pears", fruit("b.txt", "pears"))
	w.refusePush()
	settle()
	w.has("apples jam pears", "")
	p := w.offers("apples jam pears", true)
	mark(p, "Make pears right", false)
	w.refusePush()
	settle()
	w.offers("apples jam", true)
	if failed < 6 {
		t.Errorf("only %d runs failed: %v", failed, tried)
	}

	w.squash(p)
	w.hub.Merged(p)
	w.refusePush()
	settle()
	w.has("pears", "")
	w.offers("pears", true)
	for n, state := range map[int]string{101: "closed", 102: "closed", 103: "open"} {
		if got := w.hub.Pulls[n].State; got != state {
			t.Errorf("#%d is %s", n, got)
		}
	}
	if len(w.left) != 0 {
		t.Errorf("left out %q", w.left)
	}
}

// What the job can't do, or must not, it says.
func TestJobRefuses(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		world func(w *world)
		err   string // what the run ends with, or
		said  string // what it says when all is well
	}{
		"another repository": {
			world: func(w *world) { w.desk.Repository = "https://github.com/acme/other" },
			err:   "problem roadmap is about https://github.com/acme/other, not https://github.com/acme/app",
		},
		"no repository": {
			world: func(w *world) { w.desk.Repository = "" },
			err:   "problem roadmap is about no repository, not https://github.com/acme/app",
		},
		"no branch": {
			world: func(w *world) { w.desk.Branch = "" },
			said:  "Problem roadmap names no branch for its finished work, so there is none to keep.",
		},
		"the main branch": {
			world: func(w *world) { w.desk.Branch = "main" },
			said:  "Problem roadmap names no branch for its finished work, so there is none to keep.",
		},
		"the job's own branch": {
			world: func(w *world) { w.desk.Branch = "beta-next" },
			err:   `"beta-next" could be a branch that belongs to another one, beta: the job that keeps that writes to it`,
		},
		"another problem's branch": {
			world: func(w *world) {
				w.settle()
				w.job.Problem = "other"
			},
			err: "the branch beta is for problem roadmap, and each problem needs one of its own",
		},
		"no main branch": {
			world: func(w *world) { w.job.Main = "trunk" },
			err:   "the repository has no branch trunk",
		},
		"no answer from the desk": {
			world: func(w *world) {
				w.job.Changes = func(context.Context) (desk.Changes, error) { return desk.Changes{}, errors.New("status 503") }
			},
			err: "the desk: status 503",
		},
		"a change without a pull request": {
			world: func(w *world) {
				w.passes("apples", fruit("a.txt", "apples"))
				w.desk.Changes[0].Pull = "https://github.com/acme/other/pull/101"
			},
			err: `the change for apples stays off for now: its hand-in names "https://github.com/acme/other/pull/101", which isn't a pull request on https://github.com/acme/app`,
		},
		"a commit that isn't one": {
			world: func(w *world) {
				w.passes("apples", fruit("a.txt", "apples"))
				w.desk.Changes[0].Head = "--all"
			},
			err: `the change for apples stays off for now: hand-in apples-101 is at "--all", which isn't a commit`,
		},
		"a base that isn't a commit": {
			world: func(w *world) {
				w.passes("apples", fruit("a.txt", "apples"))
				w.desk.Changes[0].Base = "--all"
			},
			err: `the change for apples stays off for now: "--all" isn't a commit`,
		},
		"a hand-in that isn't one": {
			world: func(w *world) {
				w.passes("apples", fruit("a.txt", "apples"))
				w.desk.Changes[0].Handin = "apples-1\nFlyerbase-Change: pears-2"
			},
			err: `the change for apples stays off for now: "apples-1\nFlyerbase-Change: pears-2" isn't a hand-in to a task, or "apples" isn't a task`,
		},
		"a commit that is gone": {
			world: func(w *world) {
				w.passes("apples", fruit("a.txt", "apples"))
				w.desk.Changes[0].Head = strings.Repeat("7", 40)
			},
			err: "the change for apples stays off for now: git fetch: exit status 128: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			tc.world(w)
			was := w.heads()
			err := w.run()
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.err)) {
				t.Fatalf("the job: %v\nwant %s", err, tc.err)
			}
			if tc.said != "" {
				w.saw(tc.said)
			}
			if !strings.Contains(tc.err, " stays off for now: ") && !maps.Equal(w.heads(), was) {
				t.Errorf("it went on to %v from %v", w.heads(), was)
			}
		})
	}
}

// A dry run says what the job would do now, and changes nothing.
func TestJobDry(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	const heading = "This is a dry run: it says what it would do, and does none of it."
	dry := func(want ...string) {
		t.Helper()
		was, calls := w.state(), len(w.hub.Calls)
		w.job.Dry, w.job.Settle = true, time.Hour
		w.runs()
		w.job.Dry, w.job.Settle = false, 0
		if want = append([]string{heading}, want...); !slices.Equal(w.said, want) {
			t.Errorf("it said\n%s\nwant\n%s", strings.Join(w.said, "\n"), strings.Join(want, "\n"))
		}
		if now := w.state(); now != was {
			t.Errorf("the repository is now %s\nwas %s", now, was)
		}
		for _, c := range w.hub.Calls[calls:] {
			if !strings.HasPrefix(c, "GET ") {
				t.Errorf("it called %s", c)
			}
		}
	}
	dry("beta has no change yet, on "+w.head("main")[:12]+" of main.", "The CI starts testing beta with apples and pears on it.")
	w.runs()
	dry("The CI is testing beta with apples and pears on it: https://github.com/acme/app/actions/runs/4")
	w.hub.Finish()
	dry("beta has apples and pears, on "+w.head("main")[:12]+" of main.",
		"Opened the release request: https://github.com/acme/app/compare/main...beta-release")
	w.settle()
	p := w.offers("apples pears", true)
	dry("The release request is ready: " + p.HTMLURL)
	mark(p, "Make apples right", false)
	dry("The CI starts testing a release with only pears.", "The release request is a draft for now: "+p.HTMLURL)
	w.squash(p)
	w.hub.Merged(p)
	w.check()
	w.hub.Finish()
	main := w.head("main")[:12]
	dry("Closed #101: main has its change since "+main+".", "Closed #102: main has its change since "+main+".", "beta has no change yet, on "+main+" of main.")
}

// One change that can't be read keeps no other off the branch. If it is there already,
// it stays until the job can tell.
func TestJobCantRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.passes("pears", fruit("b.txt", "pears"))
	w.passes("plums", fruit("c.txt", "plums"))
	head := w.desk.Changes[1].Head
	w.desk.Changes[1].Head = strings.Repeat("0", 39) + "7" // git asks for that one first
	for range 3 {
		if err := w.run(); err == nil || !strings.HasPrefix(err.Error(), "the change for pears stays off for now: git fetch: exit status 128: ") {
			t.Fatalf("the job: %v", err)
		}
		w.hub.Finish()
	}
	w.has("apples plums", "")
	w.desk.Changes[1].Head = head
	w.passes("figs", map[string]string{"figs.txt": "figs\n"})
	w.hub.Refuse = githubtest.No(http.MethodGet, "/pulls/102", http.StatusBadGateway)
	const want = "the change for pears stays off for now: GitHub: GET /repos/acme/app/pulls/102: status 502: no"
	w.settlesWith(want)
	w.has("apples plums figs", "")

	was := w.heads()
	w.hub.Refuse = githubtest.No(http.MethodGet, "/pulls/101", http.StatusBadGateway)
	if err := w.run(); err == nil || err.Error() != "the change for apples: GitHub: GET /repos/acme/app/pulls/101: status 502: no" {
		t.Errorf("the job: %v", err)
	}
	if !maps.Equal(w.heads(), was) {
		t.Errorf("it went on to %v from %v", w.heads(), was)
	}
	w.hub.Refuse = nil
	w.settle()
	w.has("apples plums figs pears", "")
}

// The CI runs what a repository's workflows say with its rights. So nothing that an
// agent wrote gets there, even where the main branch has moved its file.
func TestJobKeepsWorkflows(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.onMain("tools", map[string]string{"tools/build.yml": start})
	w.passes("apples", map[string]string{"tools/build.yml": with("two", "2 apples")})
	w.onMain("move", map[string]string{"tools/build.yml": "", ".github/workflows/build.yml": start})
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.has("pears", "")
	if want := "apples: With it on beta, .github/workflows/build.yml would change. What the repository's own workflows do is for a person to merge. []"; !slices.Equal(w.left, []string{want}) {
		t.Errorf("left out %q, want %q", w.left, want)
	}

	// The last thing before each push is to look again.
	k := keeper{Job: w.job, builder: builder{main: "main", branch: "beta", repo: repo{run: w.job.exec, remote: "origin"}}, heads: map[string]string{}}
	if _, err := k.look(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.git("checkout", "-q", "--detach", "beta")
	bad := w.write("workflow", map[string]string{".github/workflows/build.yml": with("two", "2 apples")})
	w.git("checkout", "-q", "main")
	if err := k.fetch(t.Context(), bad); err != nil {
		t.Fatal(err)
	}
	if err := k.push(t.Context(), "beta-next", bad); err == nil || err.Error() != "beta-next would have another .github/workflows/build.yml than main" {
		t.Errorf("push: %v", err)
	}
}

// Whatever happens, in whatever order, what is on the branch passes, a release that is
// ready brings exactly what its ticks say, and in the end every change is on the branch
// or it is known why not.
func TestJobWhateverHappens(t *testing.T) {
	t.Parallel()
	seeds := 2
	if s := os.Getenv("FLYERBASE_JOB_SEEDS"); s != "" {
		seeds = atoi(s)
	}
	from := atoi(os.Getenv("FLYERBASE_JOB_SEED"))
	for seed := from; seed < from+seeds; seed++ {
		for way, releases := range map[string]bool{"": false, "-approved": true} {
			t.Run(strconv.Itoa(seed)+way, func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				w.job.Releases = releases
				w.random(rand.New(rand.NewPCG(uint64(seed), 7)), 24)
			})
		}
	}
}

func (w *world) random(r *rand.Rand, steps int) {
	t, releases := w.t, w.job.Releases
	var log []string
	did := func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
	defer func() {
		if t.Failed() {
			t.Logf("what happened:\n%s", strings.Join(log, "\n"))
		}
	}()
	// touched is c.txt at a commit, with one of its lines changed.
	touched := func(on, by string) string {
		lines := strings.SplitAfter(w.git("show", on+":c.txt")+"\n", "\n")
		i := r.IntN(len(lines) - 1)
		lines[i] = strings.TrimSpace(lines[i]) + " " + by + "\n"
		did("%s: line %d of c.txt, on %.7s", by, i+1, on)
		return strings.Join(lines, "")
	}
	cuts := 0
	fine := map[string]bool{} // the tasks whose changes go with anything
	mains := []string{w.head("main")}
	was := ""
	var had []beta.Change
	// look checks what holds at any time.
	look := func() {
		t.Helper()
		at := w.heads()
		if at["beta"] == "" {
			return
		}
		if was != "" {
			w.git("merge-base", "--is-ancestor", was, at["beta"])
		}
		was = at["beta"]
		s := w.onBeta()
		// With nothing on it, it is as good as the main branch.
		if f := w.fails(at["beta"]); len(f) > 0 && len(s.Changes) > 0 {
			t.Fatalf("on beta %v fail", f)
		}
		w.kept(had, s)
		had = s.Changes
		p := w.request()
		if p == nil || p.Draft {
			return
		}
		if f := w.fails(at["beta-release"]); len(f) > 0 {
			t.Fatalf("a release that is ready fails %v", f)
		}
		var ticked []string
		for id, on := range boxes(p.Body) {
			if on && !strings.Contains(p.Body, "<!-- change:"+id+" -->\n\n  People see "+taskOf(id)+" as it is.\n\n  _Waits") {
				ticked = append(ticked, id)
			}
		}
		slices.Sort(ticked)
		brings := beta.Taken(w.git("log", "--format=%B", "main..beta-release"))
		if slices.Sort(brings); !slices.Equal(brings, ticked) {
			t.Fatalf("the release brings %v, and says %v\n%s", brings, ticked, p.Body)
		}
	}

	for n := range steps {
		task := fmt.Sprintf("t%d", n)
		on := w.head("main")
		if at := w.head("beta"); at != "" && r.IntN(3) > 0 {
			on = at
		}
		switch x := r.IntN(20); {
		case x < 6: // a change that goes with anything
			// Its own CI fails if the main branch is broken where it starts from.
			fine[task] = len(w.fails(on)) == 0
			did("%s: fine, on %.7s", task, on)
			w.passesOn(100+n, task, on, map[string]string{task + ".txt": task + "\n", "tests/T" + task: task + ".txt " + task + "\n"})
			if r.IntN(4) == 0 {
				did("   untested")
				w.untested()
			}
		case x < 9: // one that changes a line which others change too
			w.passesOn(100+n, task, on, map[string]string{"c.txt": touched(on, task)})
		case x < 11: // one that breaks what the main branch or another change has a test for
			did("%s: breaks, on %.7s", task, on)
			w.passesOn(100+n, task, on, map[string]string{"a.txt": strings.Replace(start, "one\n", "1 "+task+"\n", 1)})
			w.untested()
		case x < 12 && len(w.desk.Changes) > 0:
			d := w.desk.Changes[r.IntN(len(w.desk.Changes))].Task
			did("turned down %s", d)
			delete(fine, d)
			w.drop(d)
		case x < 14: // the main branch moves on by itself
			broken := map[string]string{"tests/TestBroken": "a.txt none\n"}
			if r.IntN(3) > 0 {
				broken = map[string]string{"tests/TestBroken": "a.txt one\n", "main.txt": task + "\n"}
			}
			if r.IntN(2) == 0 {
				broken["c.txt"] = touched("main", "main"+task)
			}
			w.hub.Blind = r.IntN(3) == 0
			id := w.onMain("main "+task, broken)
			did("main %.7s, broken: %v, its CI is blind: %v", id, w.fails(id), w.hub.Blind)
			w.hub.Blind = false
			mains = append(mains, id)
		case x < 15:
			did("a flake")
			w.hub.Flakes = 1
		case x < 16:
			if cuts++; cuts < tries { // after more, a person has to look
				did("the CI is cut off")
				w.hub.Cut = 1
			}
		case x < 17:
			w.now = w.now.Add(time.Duration(r.IntN(8)) * time.Hour)
			did("time passes")
		case x < 20 && releases:
			var some []desk.Change
			for _, c := range w.desk.Changes {
				if x < 18 || r.IntN(2) == 0 { // one of them, or some
					some = append(some, c)
				}
			}
			if x < 18 && len(some) > 0 {
				some = []desk.Change{some[r.IntN(len(some))]}
			}
			for _, c := range some {
				if c.Approved != nil && x < 18 {
					did("took back %s", c.Task)
					w.takeBack(c.Task)
				} else {
					did("approved %v", w.approveAll(c.Task))
				}
			}
		case x < 18:
			if p := w.request(); p != nil {
				ids := slices.Sorted(maps.Keys(boxes(p.Body)))
				if len(ids) > 0 {
					id := ids[r.IntN(len(ids))]
					to := !boxes(p.Body)[id]
					did("ticked %s: %v", id, to)
					mark(p, "Make "+taskOf(id)+" right", to)
				}
			}
		case x < 20:
			p := w.request()
			if p == nil || p.Draft {
				break
			}
			// GitHub offers to merge only what has no conflicts.
			if err := exec.Command("git", "-C", w.remote, "merge-tree", "--write-tree", "main", "beta-release").Run(); err != nil {
				did("the release conflicts with main")
				break
			}
			did("released %v", beta.Taken(w.git("log", "--format=%B", "main..beta-release")))
			if r.IntN(2) == 0 {
				w.git("merge", "-q", "--no-ff", "-m", fmt.Sprintf("Merge pull request #%d from acme/beta-release", p.Number), "beta-release")
			} else {
				w.squash(p)
			}
			w.hub.Merged(p)
		}
		for range r.IntN(3) {
			if r.IntN(3) > 0 {
				w.hub.Finish()
			}
			if r.IntN(2) == 0 {
				w.check()
			}
			broke := false
			if r.IntN(6) == 0 {
				w.refusePush()
				broke = true
				did("a push fails")
			}
			main := w.head("main")
			err := w.run()
			_ = os.Remove(filepath.Join(w.remote, ".git", "refuse"))
			did("   run: %s, %v", strings.Join(w.said, " | "), err)
			if err != nil && !broke {
				t.Fatalf("the job: %v", err)
			}
			for _, id := range beta.Taken(w.git("log", "--format=%B", main+"..main")) {
				if !slices.ContainsFunc(w.desk.Changes, func(c desk.Change) bool { return c.Handin == id && c.Approved != nil }) {
					t.Fatalf("nobody approved %s, and it put that on main", id)
				}
			}
			look()
		}
	}

	// Then all calms down.
	w.hub.Flakes, w.hub.Cut = 0, 0
	w.onMain("the end", map[string]string{"tests/TestBroken": "a.txt one\n"})
	w.settles(func(err error) { t.Fatalf("the job: %v", err) })
	did("   run: %s", strings.Join(w.said, " | "))
	look()
	if releases {
		for _, c := range w.desk.Changes {
			w.approveAll(c.Task)
		}
		w.settles(func(err error) { t.Fatalf("the job: %v", err) })
		did("   run: %s", strings.Join(w.said, " | "))
		w.has("", "")
		if f := w.fails(w.head("main")); len(f) > 0 {
			t.Errorf("on main %v fail", f)
		}
		has := strings.Fields(w.git("ls-tree", "--name-only", "main"))
		for task, is := range fine {
			if is && !slices.Contains(has, task+".txt") {
				t.Errorf("main doesn't have %s, but %v", task, has)
			}
		}
	}
	s := w.onBeta()
	var on []string
	for _, c := range s.Changes {
		on = append(on, c.Task)
	}
	for _, c := range w.desk.Changes {
		if !slices.Contains(on, c.Task) {
			t.Errorf("%s isn't on beta, and nobody says why", c.Task)
		}
	}
	for _, l := range w.left {
		if task, _, _ := strings.Cut(l, ":"); fine[task] {
			t.Errorf("left out %s", l)
		}
	}
	if len(on) != len(w.desk.Changes) {
		t.Errorf("beta has %v, and the desk lists %d", on, len(w.desk.Changes))
	}
	if p := w.request(); (p == nil) != (len(on) == 0) {
		t.Errorf("beta has %v, and the request is %+v", on, p)
	}
}
