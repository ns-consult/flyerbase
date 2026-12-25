package job

import (
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
)

// The branch's newest commit says for people what its last line says for the checker.
func TestSays(t *testing.T) {
	t.Parallel()
	into, head := strings.Repeat("1", 40), strings.Repeat("2", 40)
	b := builder{main: "main", branch: "beta"}
	l := line{into: into}
	got, err := b.says(l, b.state("roadmap", l))
	want := "What is on beta\n\n111111111111 of main, and nothing else yet.\n\nThis commit changes no file. Its last line is for the checker.\n\n" +
		`Flyerbase-Beta: {"problem":"roadmap","into":"` + into + `","changes":[]}`
	if err != nil || got != want {
		t.Errorf("says %v\n%s\nwant\n%s", err, got, want)
	}

	l.on = []entry{{task: "a", handin: "a-1", title: "Lists take null", Work: beta.Work{Head: head}}, {task: "b", handin: "b-2", Work: beta.Work{Head: head}}}
	l.needs = [][]string{nil, {"a"}}
	l.out = []left{{Out: beta.Out{Change: beta.Change{Task: "c", Handin: "c-3", Head: head}, Broke: []string{"Go tests: TestA"}, Why: "With it on beta\nthis fails."}}}
	got, err = b.says(l, b.state("roadmap", l))
	want = "What is on beta\n\n111111111111 of main, and these changes on top:\n\n- Lists take null\n- b\n\nLeft out:\n\n- c: With it on beta this fails.\n\n" +
		"This commit changes no file. Its last line is for the checker.\n\n" +
		`Flyerbase-Beta: {"problem":"roadmap","into":"` + into + `","changes":[{"task":"a","handin":"a-1","head":"` + head +
		`"},{"task":"b","handin":"b-2","head":"` + head + `","needs":["a"]}],"out":[{"task":"c","handin":"c-3","head":"` + head +
		`","broke":["Go tests: TestA"],"why":"With it on beta\nthis fails."}]}`
	if err != nil || got != want {
		t.Errorf("says %v\n%s\nwant\n%s", err, got, want)
	}
	if s, err := beta.Parse(got); err != nil || len(s.Changes) != 2 || len(s.Out) != 1 {
		t.Errorf("the checker reads %+v, %v", s, err)
	}

	l.into = "main"
	if _, err := b.says(l, b.state("roadmap", l)); err == nil {
		t.Error("it says something that the checker can't read")
	}
}

// The branch is read from its newest commit that says what is on it, and goes on from
// there: with one commit more for each new change, or anew.
func TestPut(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	main := w.head("main")
	job := w.job
	job.Dir = w.remote
	b := builder{repo: repo{run: job.exec}, main: "main", branch: "beta"}
	put := func(was tip, l line) tip {
		t.Helper()
		commit, err := b.put(t.Context(), "roadmap", was, l, w.now)
		if err != nil {
			t.Fatal(err)
		}
		got, err := b.tip(t.Context(), "roadmap", commit)
		if err != nil || got.commit != commit || got.strange || !got.has(l.into, l.on) || !got.at.Equal(w.now) {
			t.Fatalf("tip %+v, %v", got, err)
		}
		return got
	}
	parents := func(commit string) string { return w.git("log", "-1", "--format=%P", commit) }
	work := func(task string, pull int, files map[string]string) entry {
		w.git("checkout", "-q", "--detach", main)
		head := w.write(task, files)
		w.git("checkout", "-q", "main")
		return entry{task: task, handin: task + "-1", pull: pull, by: person{"alice", "7+alice@users.noreply.github.com"}, at: w.now, Work: beta.Work{Base: main, Head: head}}
	}
	lineOf := func(into string, entries ...entry) line {
		l, err := b.line(t.Context(), into, entries)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	x, y := work("x", 1, fruit("a.txt", "x")), work("y", 2, fruit("b.txt", "y"))

	if none, err := b.tip(t.Context(), "roadmap", ""); err != nil || none.state != nil || none.commit != "" {
		t.Errorf("no branch is %+v, %v", none, err)
	}
	// Someone made a branch of that name by hand.
	theirs, err := b.tip(t.Context(), "roadmap", main)
	if err != nil || !theirs.strange || theirs.state != nil {
		t.Errorf("another branch is %+v, %v", theirs, err)
	}

	first := put(tip{}, lineOf(main))
	if got := parents(first.commit + "~1"); got != main {
		t.Errorf("it starts on %s, not on main", got)
	}
	w.now = w.now.Add(time.Hour)
	second := put(first, lineOf(main, x))
	if got := parents(second.commit + "~1"); got != first.commit {
		t.Errorf("x is on %s, not on what was there", got)
	}
	if same, err := b.put(t.Context(), "roadmap", second, lineOf(main, x), w.now.Add(time.Hour)); err != nil || same != second.commit {
		t.Errorf("the same again is %s, %v", same, err)
	}
	newer := w.onMain("more", map[string]string{"more.txt": "more\n"})
	third := put(second, lineOf(newer, x, y))
	if got := parents(third.commit + "~3"); got != newer+" "+second.commit {
		t.Errorf("anew, it starts on %s", got)
	}
	if got := w.git("log", "-3", "--format=%an|%cn|%s", third.commit); got != "github-actions[bot]|github-actions[bot]|What is on beta\n"+
		"alice|github-actions[bot]|y (#2)\nalice|github-actions[bot]|x (#1)" {
		t.Errorf("its commits are\n%s", got)
	}

	// What someone pushes on top isn't part of it.
	w.git("checkout", "-q", "--detach", third.commit)
	pushed := w.write("by hand", map[string]string{"c.txt": ""})
	w.git("checkout", "-q", "main")
	got, err := b.tip(t.Context(), "roadmap", pushed)
	if err != nil || !got.strange || got.commit != pushed || got.state == nil || len(got.state.Changes) != 2 || got.has(newer, []entry{x, y}) {
		t.Errorf("with a commit on top it is %+v, %v", got, err)
	}
	fourth := put(got, lineOf(newer, x, y))
	if diff := w.git("diff", "--stat", third.commit, fourth.commit); diff != "" || parents(fourth.commit+"~3") != newer+" "+pushed {
		t.Errorf("then it has\n%s on %s", diff, parents(fourth.commit+"~3"))
	}
	if _, err := b.tip(t.Context(), "other", fourth.commit); err == nil || err.Error() != "the branch beta is for problem roadmap, and each problem needs one of its own" {
		t.Errorf("another problem's branch: %v", err)
	}
}

// Agents start from the problem's branch, so no push takes anything off it. The job's own
// branches can go anywhere from where the run found them.
func TestPush(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.passes("apples", fruit("a.txt", "apples"))
	w.settle()
	was := w.head("beta")
	older := w.git("rev-parse", "beta~1")
	k := keeper{Job: w.job, builder: builder{main: "main", branch: "beta", repo: repo{run: w.job.exec, remote: "origin"}}, heads: w.heads()}
	if err := k.push(t.Context(), "beta", older); err == nil || w.head("beta") != was || k.heads["beta"] != was {
		t.Errorf("beta went back to %s: %v", w.head("beta"), err)
	}
	if err := k.push(t.Context(), "beta-release", older); err != nil || w.head("beta-release") != older {
		t.Errorf("beta-release is at %s, not %s: %v", w.head("beta-release"), older, err)
	}
	k.heads["beta-release"] = was
	if err := k.push(t.Context(), "beta-release", was); err == nil || w.head("beta-release") != older {
		t.Errorf("beta-release is at %s, though someone else moved it: %v", w.head("beta-release"), err)
	}
}
