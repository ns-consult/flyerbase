package job

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// releasing is a world where the job releases what the problem's owner approves.
func releasing(t *testing.T) *world {
	w := newWorld(t)
	w.job.Releases = true
	return w
}

// approve has the problem's owner approve the changes for these tasks.
func (w *world) approve(tasks ...string) { w.approved(&desk.Approved{By: "olivia", At: w.now}, tasks) }

// approveAll has them approve the change for a task with all that it doesn't merge
// without, as the desk asks for, and returns the tasks.
func (w *world) approveAll(task string) []string {
	tasks := []string{task}
	if w.head("beta") != "" {
		on := w.onBeta().Changes
		for i := 0; i < len(tasks); i++ {
			for _, c := range on {
				for _, need := range c.Needs {
					if c.Task == tasks[i] && !slices.Contains(tasks, need) && slices.ContainsFunc(w.desk.Changes, func(x desk.Change) bool { return x.Task == need }) {
						tasks = append(tasks, need)
					}
				}
			}
		}
	}
	w.approve(tasks...)
	return tasks
}

// takeBack has them take that back.
func (w *world) takeBack(tasks ...string) { w.approved(nil, tasks) }

func (w *world) approved(yes *desk.Approved, tasks []string) {
	w.t.Helper()
	w.desk.Changes = slices.Clone(w.desk.Changes)
	for _, task := range tasks {
		i := slices.IndexFunc(w.desk.Changes, func(c desk.Change) bool { return c.Task == task })
		if i < 0 {
			w.t.Fatalf("no change for %s waits for a release", task)
		}
		w.desk.Changes[i].Approved = yes
	}
}

// released fails the test unless the main branch has the changes of just these tasks,
// and its tests pass.
func (w *world) released(tasks ...string) {
	w.t.Helper()
	var got []string
	for _, id := range beta.Taken(w.git("log", "--format=%B", "main")) {
		got = append(got, taskOf(id))
	}
	slices.Sort(got)
	if want := slices.Sorted(slices.Values(tasks)); !slices.Equal(got, want) {
		w.t.Fatalf("main has %q, want %q\nthe job said:\n%s", got, want, strings.Join(w.said, "\n"))
	}
	if f := w.fails(w.head("main")); len(f) > 0 {
		w.t.Fatalf("on main %v fail", f)
	}
}

// held are the approved changes that the branch says no release can take yet, with why.
func (w *world) held() map[string]string {
	w.t.Helper()
	held := map[string]string{}
	for _, c := range w.onBeta().Changes {
		if c.Held != "" {
			held[c.Task] = c.Held
		}
	}
	return held
}

// ci is how many tests the CI has run for the job.
func (w *world) ci() int {
	n := 0
	for _, r := range w.hub.Runs {
		if r.Event == "workflow_dispatch" {
			n += r.RunAttempt
		}
	}
	return n
}

// What the problem's owner approves is on the main branch by itself, and the rest stays
// on the problem's branch.
func TestJobReleases(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.passes("plums", fruit("c.txt", "plums"))
	w.settle()
	if s := w.has("apples pears plums", ""); !s.Releases {
		t.Fatal("the branch doesn't say that the job releases what is approved")
	}
	w.released()
	if w.request() != nil || w.head("beta-release") != "" {
		t.Fatal("it asks a person to merge a release")
	}

	start, ran := w.head("main"), w.ci()
	w.approve("plums", "apples")
	w.runs()
	w.saw("The CI starts testing a release with only apples and plums.")
	w.released()
	w.runs()
	w.saw("The CI is testing a release with only apples and plums: https://github.com/acme/app/actions/runs/")
	w.hub.Finish()
	url := w.last().HTMLURL
	w.runs()
	main := w.head("main")
	w.saw("Released apples and plums: main has them since " + main[:12] + ".")
	if w.again == 0 {
		t.Error("their pull requests stay open until something else wakes the job")
	}
	w.released("apples", "plums")
	if n := w.ci() - ran; n != 1 {
		t.Errorf("the CI ran %d times for it", n)
	}
	want := fmt.Sprintf("Release 2 changes from beta\n\nThe owner of problem roadmap approved on its desk:\n\n- apples (#101)\n- plums (#103)\n\n"+
		"The CI passed on exactly that, on top of %s:\n%s", start[:12], url)
	if got := w.git("log", "-1", "--format=%B", "main"); got != want {
		t.Errorf("the release says\n%s\nwant\n%s", got, want)
	}
	if by := w.git("log", "-1", "--format=%an <%ae> %cn %P", "main"); by != fmt.Sprintf("%s <%s> %s %s %s", bot.name, bot.email, bot.name, start, w.head("beta-release")) {
		t.Errorf("made by %s", by)
	}
	if by := w.git("log", "-1", "--format=%s %an <%ae>", "main^2"); by != "Make plums right (#103) alice <7+alice@users.noreply.github.com>" {
		t.Errorf("the change is by %s", by)
	}

	// The next release comes once the branch is built on this one.
	w.approve("pears")
	w.runs()
	w.saw("main has apples and plums since beta was built. The next release comes once that is built on it.")
	w.check()
	w.runs()
	w.saw("Closed #101: main has its change since ")
	w.saw("Closed #103: main has its change since ")
	w.released("apples", "plums")
	ran = w.ci()
	w.settle()
	w.released("apples", "plums", "pears")
	w.has("", "")
	if n := w.ci() - ran; n != 1 { // before it was on the branch again, which was all that is there
		t.Errorf("the CI ran %d times for all that is on the branch", n)
	}
	if got := w.git("log", "-1", "--format=%s", "main"); got != "Release pears from beta" {
		t.Errorf("the release is called %q", got)
	}
	for _, p := range w.hub.Pulls {
		if p.State != "closed" || len(w.hub.Comments[p.Number]) != 1 {
			t.Errorf("#%d is %s and was told %q", p.Number, p.State, w.hub.Comments[p.Number])
		}
	}
}

// What the CI has passed on as a whole takes no other test to go out.
func TestJobReleasesAll(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.approve("apples", "pears") // before they are on the branch
	w.settle()
	w.released("apples", "pears")
	if n := w.ci(); n != 1 {
		t.Errorf("the CI ran %d times", n)
	}
	w.has("", "")

	// Nothing more happens for what is released.
	was := w.heads()
	w.settle()
	if now := w.heads(); now["main"] != was["main"] || now["beta"] != was["beta"] {
		t.Errorf("it went on from %v to %v", was, now)
	}
}

// Nobody can see from the files that a change needs another, but the CI does. The first
// is held back until the owner approves the other too, and the rest goes without it.
func TestJobHoldsBack(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.passes("plums", fruit("c.txt", "plums"))
	w.settle()
	w.passes("figs", map[string]string{"figs.txt": "figs\n", "tests/TestFigs": "figs.txt figs\nb.txt 2 pears\n"})
	w.settle()
	main := w.onMain("kiwis", map[string]string{"c.txt": with("two", "2 kiwis")})
	w.passes("nuts", map[string]string{"nuts.txt": "nuts\n"})
	for w.onBeta().Into != main {
		w.runs()
		w.hub.Finish()
	}
	w.has("apples pears figs nuts", main) // without plums, which the checker hasn't seen yet

	w.approve("figs", "apples")
	const why = "With only what is approved, this fails: Go tests: TestFigs. It was made on top of the change for pears (#102), which may have to go out with it."
	for len(w.held()) == 0 {
		w.released()
		w.runs()
		w.hub.Finish()
	}
	w.saw("The change for figs (#104) is approved, but doesn't go out yet. " + why)
	if out := w.onBeta().Out; len(out) != 1 || out[0].Task != "plums" {
		t.Errorf("the branch says that it leaves out %+v", out)
	}
	if got := w.held(); len(got) != 1 || got["figs"] != why {
		t.Fatalf("held back %q", got)
	}
	if s := w.git("log", "-1", "--format=%B", "beta"); !strings.Contains(s, "\nApproved, but not released yet:\n\n- figs: "+why+"\n") {
		t.Errorf("beta says\n%s", s)
	}
	w.settle()
	w.released("apples")
	w.has("pears figs nuts", "")
	if got := w.held(); len(got) != 1 || got["figs"] != why {
		t.Fatalf("after a release without it, held back %q", got)
	}
	if want := []string{"plums: It conflicts with main in c.txt. []"}; !slices.Equal(w.left, want) {
		t.Errorf("left out %q, want %q", w.left, want)
	}

	was := w.head("beta")
	w.settle()
	if now := w.head("beta"); now != was {
		t.Errorf("it says the same again, in %s after %s", now, was)
	}
	w.approve("pears")
	for main = w.head("main"); w.head("main") == main; {
		w.hub.Finish()
		w.runs()
	}
	if got := w.held(); len(got) != 0 {
		t.Errorf("once it is out, held back %q", got)
	}
	w.settle()
	w.released("apples", "pears", "figs")
	w.has("nuts", "")
}

// What git makes of two changes can depend on a third that touches no file of theirs.
func TestJobHoldsBackConflicts(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	main := w.onMain("a directory", map[string]string{"old/one.txt": start})
	w.passes("two", map[string]string{"old/two.txt": "two\n"})
	w.settle()
	w.passes("move", map[string]string{"old/one.txt": "", "new/one.txt": start})
	w.passesOn(103, "three", main, map[string]string{"old/three.txt": "three\n"})
	w.settle()
	for _, c := range w.has("two move three", "").Changes {
		if len(c.Needs) != 0 {
			t.Fatalf("%s needs %v", c.Task, c.Needs)
		}
	}
	// Without two, all of the old directory moves, so git can't tell where three goes.
	w.approve("move", "three")
	w.runs()
	const why = "It doesn't merge with only what is approved. With all that is on beta it does, so something else from there has to go out with it."
	w.saw("The change for three (#103) is approved, but doesn't go out yet. " + why)
	w.saw("The CI starts testing a release with only move.")
	if got := w.held(); len(got) != 1 || got["three"] != why {
		t.Fatalf("held back %q", got)
	}
	w.settle()
	w.released("move")
}

// A change that the owner approved waits for one that it doesn't merge without, once
// they take their yes to that back.
func TestJobTakesBack(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.passes("jam", jam())
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()

	w.approve("apples", "jam", "pears")
	asks := w.job.Changes
	n := 0
	w.job.Changes = func(ctx context.Context) (desk.Changes, error) {
		if n++; n == 2 { // when all is ready, and the job is about to push
			w.takeBack("apples")
		}
		return asks(ctx)
	}
	w.runs()
	w.saw("The change for apples (#101) isn't approved any more. The next run goes on from there.")
	w.released()
	w.job.Changes = asks
	w.settle()
	w.released("pears")
	w.has("apples jam", "")
	if got := w.held(); len(got) != 0 {
		t.Errorf("held back %q", got)
	}

	// Turning a change down goes before an approval of it.
	w.approve("apples")
	w.drop("jam")
	w.settle()
	w.released("apples", "pears")
	w.has("", "")
}

// The desk alone doesn't decide what goes on the main branch: the change has to be in a
// pull request by someone who may push there.
func TestJobNeedsSomeonesPullRequest(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.passes("plums", fruit("c.txt", "plums"))
	w.passes("figs", map[string]string{"figs.txt": "figs\n"})
	w.passes("nuts", map[string]string{"nuts.txt": "nuts\n"})
	w.settle()

	w.hub.May = map[string]string{"bob": "read", "carol": "", "dana": "admin"}
	w.hub.Pulls[101].User.Login = "bob"
	w.hub.Pulls[102].User = githubtest.User{}
	w.hub.Pulls[103].User.Login = "carol"
	w.hub.Pulls[104].User.Login = "dana"
	// It has more by now than what passed, which is fine. But someone put the other
	// one's work in the place of what passed there.
	w.git("checkout", "-q", "--detach", w.hub.Pulls[104].Head.SHA)
	w.hub.Pulls[104].Head.SHA = w.write("more", map[string]string{"more.txt": "more\n"})
	w.git("update-ref", "refs/pull/104/head", w.hub.Pulls[104].Head.SHA)
	w.git("checkout", "-q", "main")
	w.hub.Pulls[105].Head.SHA = w.hub.Pulls[104].Head.SHA

	w.approve("apples", "pears", "plums", "figs", "nuts")
	w.hub.Calls = nil
	w.settle()
	w.released("figs")
	if got := w.git("ls-tree", "-r", "--name-only", "main"); strings.Contains(got, "more.txt") {
		t.Errorf("main has %s", got)
	}
	want := map[string]string{
		"apples": "Its pull request #101 is by bob, who may not push to the repository. So a person has to bring it to main.",
		"pears":  "Its pull request #102 is by someone who has left GitHub, who may not push to the repository. So a person has to bring it to main.",
		"plums":  "Its pull request #103 is by carol, who may not push to the repository. So a person has to bring it to main.",
		"nuts":   "Its pull request #105 doesn't have the commit any more that passed. So what that has now needs a check of its own, or a person has to bring it to main.",
	}
	if got := w.held(); !maps.Equal(got, want) {
		t.Errorf("held back %q", got)
	}
	var says []string
	for _, c := range w.onBeta().Changes {
		says = append(says, fmt.Sprintf("The change for %s (#%s) is approved, but doesn't go out yet. %s", c.Task, c.Handin[len(c.Task)+1:], want[c.Task]))
	}
	if !slices.Equal(w.said, says) {
		t.Errorf("with nothing to release, it said %q, want %q", w.said, says)
	}

	w.takeBack("pears", "nuts") // so nothing holds these back any more but that
	w.settle()
	delete(want, "pears")
	delete(want, "nuts")
	if got := w.held(); !maps.Equal(got, want) {
		t.Errorf("without an approval, held back %q", got)
	}
	w.takeBack("apples", "plums")
	w.settle()
	if got := w.held(); len(got) != 0 {
		t.Errorf("without any approval, held back %q", got)
	}
}

// Nothing goes on top of a main branch that fails: nobody could tell what a release
// breaks there. A failure that doesn't come back holds nothing up for long.
func TestJobReleasesOnWhatPasses(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.approve("apples")
	w.git("checkout", "-q", "--detach", "main")
	theirs := w.write("theirs", map[string]string{"tests/TestTheirs": "a.txt theirs\n"})
	w.git("checkout", "-q", "main")
	w.hub.Flakes = 1
	at := w.onMain("docs", map[string]string{"docs.txt": "docs\n"})
	waits := "The CI failed once on " + at[:12] + " of main, and tries again. What is approved waits for that: " + w.last().HTMLURL
	for range 2 {
		w.runs()
		w.saw(waits)
		w.released()
	}
	w.hub.Test("pull_request", "main", theirs) // from the branch main of a fork
	w.hub.Finish()
	w.runs()
	w.released("apples")

	w.settle()
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.approve("pears")
	at = w.onMain("breaks", map[string]string{"tests/TestBroken": "c.txt 2 plums\n"})
	more := w.write("more", map[string]string{"more.txt": "more\n"})
	w.hub.Test("push", "main", more) // the one before tells more, until that is through
	w.runs()
	w.saw("The CI failed once on " + at[:12] + " of main, and tries again.")
	w.settle()
	w.saw("The CI fails on " + more[:12] + " of main, so what is approved waits until that passes again: " + w.last().HTMLURL)
	if got := w.head("main"); got != more {
		t.Fatalf("on a main branch that fails, it put %s", got)
	}
	w.onMain("repairs", map[string]string{"c.txt": with("two", "2 plums")})
	w.settle()
	w.released("apples", "pears")
}

// The main branch moves on while the CI is at a release. What still merges goes on top of
// that, also if someone else is just faster, and what doesn't waits for the next build.
func TestJobReleasesOnTop(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.write("docs [skip ci]", map[string]string{"docs.txt": "docs\n"})
	w.git("checkout", "-q", "--detach", "main")
	faster := w.write("news [skip ci]", map[string]string{"news.txt": "news\n"})
	w.git("checkout", "-q", "main")
	w.beatPush(faster)
	w.approve("apples", "pears")
	w.runs()
	w.released("apples", "pears")
	if got := w.git("rev-parse", "main^1"); got != faster {
		t.Errorf("the release is on %s, not %s", got, faster)
	}
	if got := w.git("log", "--first-parent", "--format=%s", "main"); got != "Release 2 changes from beta\nnews [skip ci]\ndocs [skip ci]\nstart" {
		t.Errorf("main has\n%s", got)
	}
	w.settle()
	w.has("", "")

	w.passes("plums", fruit("c.txt", "plums"))
	w.passes("nuts", map[string]string{"nuts.txt": "nuts\n"})
	w.settle()
	was := w.write("figs", map[string]string{"c.txt": with("two", "2 figs")})
	w.approve("plums", "nuts")
	w.runs()
	w.saw("What is approved conflicts with main by now in c.txt. It goes out once beta is built on that.")
	if got := w.head("main"); got != was {
		t.Fatalf("main went on to %s", got)
	}
	w.hub.Test("push", "main", was)
	w.settle()
	w.released("apples", "nuts", "pears")
	if want := []string{"plums: It conflicts with main in c.txt. []"}; !slices.Equal(w.left, want) {
		t.Errorf("left out %q, want %q", w.left, want)
	}
}

// A yes brings a change to the main branch once. What a person took back there stays off
// it until there is a new one, also while the checker is late to say so on the desk.
func TestJobReleasesOnce(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.approve("apples", "pears")
	approved := slices.Clone(w.desk.Changes)
	w.settle()
	w.released("apples", "pears")
	w.git("revert", "--no-edit", "-m", "1", "main")
	at := w.head("main")
	w.hub.Test("push", "main", at)
	w.desk.Changes = approved // the checker saw neither the release nor what became of it
	w.settle()
	w.has("apples pears", at)
	const why = "main has had it since that was approved, and took it back. So it waits for a new approval."
	if got, want := w.held(), map[string]string{"apples": why, "pears": why}; !maps.Equal(got, want) {
		t.Fatalf("held back %q, want %q", got, want)
	}
	if now := w.head("main"); now != at {
		t.Fatalf("it put %q on main", w.git("log", "-1", "--format=%s", now))
	}

	w.approve("pears")
	w.settle()
	if got := w.git("diff", "--name-only", at, "main"); got != "b.txt\ntests/TestPears" {
		t.Fatalf("the next release changed %q", got)
	}
	if got := w.held(); len(got) != 1 || got["apples"] != why {
		t.Fatalf("held back %q", got)
	}

	// Someone who may push there is faster with just what is approved.
	w.passes("plums", fruit("c.txt", "plums"))
	w.drop("apples")
	w.settle()
	w.approve("plums")
	same := w.git("rev-parse", "beta^")
	w.beatPush(same)
	w.runs()
	w.saw("What is approved would change nothing on main by now.")
	if now := w.head("main"); now != same {
		t.Fatalf("main is at %q", w.git("log", "-1", "--format=%s", now))
	}
}

// If GitHub doesn't let the job push there, that is an error until it does.
func TestJobReleaseRefused(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	w.approve("apples")
	w.refusePush()
	const want = "main takes no push from this job: git push: exit status 1: remote: no"
	if err := w.run(); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("the job: %v\nwant %s", err, want)
	}
	w.released()
	w.runs()
	w.released("apples")
}

// A repository can go from one way to release to the other and back.
func TestJobSwitches(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.approve("pears") // which counts for nothing yet
	w.settle()
	p := w.offers("apples pears", true)
	if w.onBeta().Releases {
		t.Fatal("the branch says that the job releases what is approved")
	}
	w.takeBack("pears")

	w.job.Releases = true
	w.runs()
	w.saw("Closed the release request #900: what is approved on the desk goes to main without one.")
	w.settle()
	if s := w.has("apples pears", ""); !s.Releases || p.State != "closed" || w.request() != nil {
		t.Fatalf("the branch says %+v, and the request is %s", s, p.State)
	}
	const says = "Nobody has to merge this any more. The owner of problem roadmap approves changes on [the release page](https://desk.example/release/?problem=roadmap), " +
		"and those go from `beta` to `main` by themselves.\n"
	if p.Title != "Release from beta" || p.Body != says {
		t.Errorf("the request is called %q and says\n%s", p.Title, p.Body)
	}
	w.released()

	w.hub.May = map[string]string{"alice": "read"}
	w.approve("apples")
	w.settle()
	if len(w.held()) != 1 {
		t.Fatalf("held back %q", w.held())
	}
	w.job.Releases = false
	w.settle()
	if s := w.has("apples pears", ""); s.Releases || len(w.held()) != 0 {
		t.Fatalf("the branch still says %+v", s)
	}
	w.released()
	w.offers("apples pears", true)
}

// A dry run says what would go out, and changes nothing.
func TestJobReleaseDry(t *testing.T) {
	t.Parallel()
	w := releasing(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.passes("pears", fruit("b.txt", "pears"))
	w.settle()
	w.approve("apples", "pears")
	was, calls := w.state(), len(w.hub.Calls)
	w.job.Dry = true
	w.runs()
	if want := "Released apples and pears: main has them since "; len(w.said) != 2 || !strings.HasPrefix(w.said[1], want) {
		t.Errorf("it said %q, not %q", w.said, want)
	}
	if now := w.state(); now != was {
		t.Errorf("the repository is now %s\nwas %s", now, was)
	}
	for _, c := range w.hub.Calls[calls:] {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("it called %s", c)
		}
	}
	w.job.Dry = false
	w.runs()
	w.released("apples", "pears")
}
