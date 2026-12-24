package checker

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const halfDouble = "package calc\n\nfunc Half(n int) int { return n / 2 }\n"

// offer makes pull request n, with one commit on another that gives a file this
// content, and is its work as a check on that commit sees it.
func offer(t *testing.T, remote string, n int, on, name, body string) beta.Work {
	t.Helper()
	on = git(t, remote, "rev-parse", on)
	git(t, remote, "branch", "-q", "-f", fmt.Sprintf("pr-%d", n), on)
	return beta.Work{Base: on, Head: onPull(t, remote, n, name, body)}
}

// passedWork is a hand-in that passed, by its id, with its pull request and what
// it changes.
type passedWork struct {
	id string
	n  int
	beta.Work
}

// lineUp puts work on a commit of the remote, each in a commit of its own, as the
// job that keeps a problem's branch does. It returns the last one.
func lineUp(t *testing.T, remote, on string, works ...passedWork) string {
	t.Helper()
	ctx, run := context.Background(), (&Repo{Dir: remote}).with
	at := git(t, remote, "rev-parse", on)
	for _, w := range works {
		tree, conflicts, ok, err := w.Onto(ctx, run, at)
		if err != nil || !ok {
			t.Fatalf("%s doesn't go onto %s: %q, %v", w.id, at, conflicts, err)
		}
		at, err = problems.CommitTree(ctx, run, tree, fmt.Sprintf("Change %s (#%d)\n\n%s", w.id, w.n, beta.ChangeLine(w.id)), at)
		if err != nil {
			t.Fatal(err)
		}
	}
	return at
}

// releases merge a release, as pull request 50, whose branch ends at a commit, in
// each way that GitHub has, and with the messages that it writes.
var releases = map[string]func(t *testing.T, remote, release string){
	"merge": func(t *testing.T, r, release string) {
		git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #50 from acme/beta-release\n\nRelease", release)
	},
	"squash": func(t *testing.T, r, release string) {
		message := "Release (#50)\n"
		for _, c := range strings.Fields(git(t, r, "rev-list", "--reverse", "main.."+release)) {
			message += "\n* " + git(t, r, "show", "-s", "--format=%B", c) + "\n"
		}
		git(t, r, "merge", "-q", "--squash", release)
		commit(t, r, message)
	},
	"rebase": func(t *testing.T, r, release string) { pick(t, r, "main.."+release) },
}

// A release counts for each hand-in whose change it brought, however someone
// merged it, and until someone takes that back, alone or with the others.
func TestRepoReleased(t *testing.T) {
	// all reverts the whole of a release that was just merged.
	all := func(t *testing.T, r, way string, _ []passedWork) {
		t.Helper()
		switch way {
		case "merge":
			revert(t, r, "-m", "1", "HEAD")
		case "squash":
			revert(t, r, "HEAD")
		default:
			revert(t, r, "HEAD", "HEAD~1", "HEAD~2")
		}
	}
	for _, c := range []struct {
		name string
		has  string
		do   func(t *testing.T, remote, way string, works []passedWork) // after the release
		want map[string]string                                          // what became of h2, h3 and h4, by the way it was merged, or "" for any
	}{
		{"all of them", "h2 h3 h4", nil, map[string]string{"": "in in in"}},
		{"two of them", "h2 h3", nil, map[string]string{"": "in in -"}},
		{"and more work on the same files", "h2 h3 h4", func(t *testing.T, r, _ string, _ []passedWork) {
			onMain(t, r, "calc/double.go", thirdRight)
			onMain(t, r, "calc/half.go", "")
		}, map[string]string{"": "in in in"}},
		{"and all is out again", "h2 h3 h4", all,
			map[string]string{"merge": "out3 out3 out3", "squash": "out3 out3 out3", "rebase": "out1 out1 out1"}},
		{"and all is out, and back", "h2 h3 h4", func(t *testing.T, r, way string, works []passedWork) {
			all(t, r, way, works)
			revert(t, r, "HEAD")
		}, map[string]string{"merge": "in in in", "squash": "in in in"}},
		{"and it is out by its number", "h2 h3", func(t *testing.T, r, _ string, _ []passedWork) {
			commit(t, r, "Take the release out (#51)\n\nReverts acme/calc#50")
		}, map[string]string{"merge": "out2 out2 -", "squash": "out2 out2 -"}},
		{"and one is out", "h2 h3 h4", func(t *testing.T, r, way string, _ []passedWork) {
			if way == "merge" {
				revert(t, r, "HEAD^2~1")
			} else {
				revert(t, r, "HEAD~1")
			}
		}, map[string]string{"merge": "in out1 in", "rebase": "in out1 in"}},
		{"and it is out, and most of it came once more", "h2 h3", func(t *testing.T, r, way string, works []passedWork) {
			all(t, r, way, works)
			onMain(t, r, "calc/other.go", "package calc\n")
			releases[way](t, r, lineUp(t, r, "main", works[1]))
		}, map[string]string{"merge": "out2 in -", "squash": "out2 in -"}},
		{"and another came twice in the next", "h3", func(t *testing.T, r, way string, works []passedWork) {
			git(t, r, "checkout", "-q", "--detach", lineUp(t, r, "main", works[0]))
			revert(t, r, "HEAD")
			again := lineUp(t, r, "HEAD", works[0])
			git(t, r, "checkout", "-q", "main")
			releases[way](t, r, again)
		}, map[string]string{"merge": "in in -", "rebase": "in in -"}},
	} {
		for way, merge := range releases {
			want, ok := c.want[way]
			if want = firstOf(want, c.want[""]); !ok && want == "" {
				continue
			}
			t.Run(c.name+", by a "+way, func(t *testing.T) {
				t.Parallel()
				remote := newRemote(t, nil)
				w := []passedWork{{"h2", 2, offer(t, remote, 2, "main", "calc/double.go", rightDouble)},
					{"h3", 3, offer(t, remote, 3, "main", "calc/half.go", halfDouble)}}
				// This one started from the problem's branch, and changes what
				// another did there.
				w = append(w, passedWork{"h4", 4, offer(t, remote, 4, lineUp(t, remote, "main", w[0]), "calc/double.go", otherRight)})
				onMain(t, remote, "calc/triple.go", "package calc\n")

				works := map[string]beta.Work{}
				var has []passedWork
				for _, x := range w {
					works[x.id] = x.Work
					if strings.Contains(c.has, x.id) {
						has = append(has, x)
					}
				}
				merge(t, remote, lineUp(t, remote, "main", has...))
				if c.do != nil {
					c.do(t, remote, way, w)
				}
				if got := became3(t, remote, works); got != want {
					t.Errorf("got %q, want %q\n%s", got, want, git(t, remote, "log", "--graph", "--format=%h %p %s", "main"))
				}
			})
		}
	}
}

// became3 is what became of these hand-ins on the remote's main branch, in the
// order of their ids: in, out with the number of changes that went with it, or -.
func became3(t *testing.T, remote string, works map[string]beta.Work) string {
	t.Helper()
	ctx := context.Background()
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	to, err := r.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, id := range slices.Sorted(maps.Keys(works)) {
		l, err := r.Released(ctx, id, works, to)
		switch {
		case err != nil:
			t.Fatalf("%s: %v", id, err)
		case l == nil:
			got = append(got, "-")
			continue
		case l.Revert != nil:
			got = append(got, fmt.Sprintf("out%d", l.Revert.Changes))
		default:
			got = append(got, "in")
		}
		// Its commit says the same.
		if s, err := r.Stands(ctx, l.Commit, to); err != nil || s == nil || s.Commit != l.Commit || (s.Revert == nil) != (l.Revert == nil) {
			t.Errorf("%s: its commit alone says %+v, %v; want %+v", id, s, err, l)
		}
	}
	return strings.Join(got, " ")
}

// The line that names a hand-in proves nothing by itself: whoever may have a pull
// request merged can write one. The commit has to bring what passed the check.
func TestRepoReleasedOnlyWhatPassed(t *testing.T) {
	line := "\n\n" + beta.ChangeLine("h2")
	for _, c := range []struct {
		name string
		do   func(t *testing.T, remote string, w beta.Work)
		want string
	}{
		{"the line alone", func(t *testing.T, r string, _ beta.Work) { commit(t, r, "Triple (#12)"+line) }, "-"},
		{"on another change", func(t *testing.T, r string, _ beta.Work) {
			writeFile(t, r, "calc/triple.go", "package calc\n")
			git(t, r, "add", "-A")
			commit(t, r, "Triple (#12)"+line)
		}, "-"},
		{"on another version of the change", func(t *testing.T, r string, _ beta.Work) {
			writeFile(t, r, "calc/double.go", wrongDouble)
			git(t, r, "add", "-A")
			commit(t, r, "Double doubles (#12)"+line)
		}, "-"},
		{"once the change is there", func(t *testing.T, r string, _ beta.Work) {
			squashAs(t, r, 2, "Double doubles (#12)")
			commit(t, r, "Triple (#13)"+line)
		}, "-"},
		{"after a hand-in that didn't pass, or isn't on this problem", func(t *testing.T, r string, _ beta.Work) {
			squashAs(t, r, 2, "Release (#50)\n\n"+beta.ChangeLine("h1")+line)
		}, "in"},
		{"with a change that doesn't go with it", func(t *testing.T, r string, _ beta.Work) {
			squashAs(t, r, 2, "Release (#50)"+line+line)
		}, "in"},
		{"with a fix that someone put on the release", func(t *testing.T, r string, w beta.Work) {
			git(t, r, "checkout", "-q", "--detach", lineUp(t, r, "main", passedWork{"h2", 2, w}))
			change(t, r, "calc/triple.go", "package calc\n")
			fixed := git(t, r, "rev-parse", "HEAD")
			git(t, r, "checkout", "-q", "main")
			releases["squash"](t, r, fixed)
		}, "in"},
		{"with a fix to the change itself", func(t *testing.T, r string, w beta.Work) {
			git(t, r, "checkout", "-q", "--detach", lineUp(t, r, "main", passedWork{"h2", 2, w}))
			change(t, r, "calc/double.go", thirdRight)
			fixed := git(t, r, "rev-parse", "HEAD")
			git(t, r, "checkout", "-q", "main")
			releases["squash"](t, r, fixed)
		}, "-"},
		{"in another repository's history", func(t *testing.T, r string, _ beta.Work) {
			git(t, r, "checkout", "-q", "--orphan", "new", "pr-2")
			commit(t, r, "Start over"+line)
			git(t, r, "branch", "-f", "main", "new")
			git(t, r, "checkout", "-q", "main")
		}, "-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t, nil)
			w := offer(t, remote, 2, "main", "calc/double.go", rightDouble)
			onMain(t, remote, "calc/half.go", halfDouble)
			c.do(t, remote, w)
			if got := became3(t, remote, map[string]beta.Work{"h2": w}); got != c.want {
				t.Errorf("got %q, want %q\n%s", got, c.want, git(t, remote, "log", "--graph", "--format=%h %p %B", "main"))
			}
			gone := strings.Repeat("0", 39) + "1"
			for _, w := range []beta.Work{{Base: w.Base, Head: gone}, {Base: gone, Head: w.Head}} {
				if got := became3(t, remote, map[string]beta.Work{"h2": w}); got != "-" {
					t.Errorf("a commit of it is gone: got %q", got)
				}
			}
		})
	}
}

// A commit that isn't on the branch says nothing of what is.
func TestRepoStands(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, map[int]string{2: rightDouble})
	squash(t, remote, 2)
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	to, err := r.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := r.Stands(ctx, to, to); err != nil || l == nil || l.Commit != to || l.Revert != nil {
		t.Errorf("the newest commit: %+v, %v", l, err)
	}
	gone := strings.Repeat("0", 39) + "1"
	for _, c := range []string{git(t, remote, "rev-parse", "pr-2"), gone} {
		if l, err := r.Stands(ctx, c, to); err != nil || l != nil {
			t.Errorf("%s: %+v, %v", c, l, err)
		}
	}
	// Nobody can tell what became of work without a trace.
	if l, err := r.Released(ctx, "h2", map[string]beta.Work{"h2": {Base: gone, Head: gone}}, to); err == nil || !strings.Contains(err.Error(), "has neither") {
		t.Errorf("work that is gone: %+v, %v", l, err)
	}
}

// A problem's branch comes and goes, and the one that the checker was given has a
// place of its own in the mirror.
func TestRepoOn(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, map[int]string{2: rightDouble})
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	at := func(branch, want string) *Repo {
		t.Helper()
		on, head, err := r.On(ctx, branch)
		if err != nil || head != want || (on == r) != (want == "") {
			t.Fatalf("%q is at %q, %v, and the same repository %v; want %q", branch, head, err, on == r, want)
		}
		return on
	}
	main := git(t, remote, "rev-parse", "main")
	for _, branch := range []string{"", "main", "beta", "beta/next"} {
		at(branch, "")
	}
	git(t, remote, "branch", "beta", "pr-2")
	pr2 := git(t, remote, "rev-parse", "pr-2")
	on := at("beta", pr2)
	if head, err := on.Head(ctx); err != nil || head != pr2 {
		t.Errorf("its head is %s, %v", head, err)
	}
	if head, err := r.Head(ctx); err != nil || head != main {
		t.Errorf("the main branch's head is %s, %v", head, err)
	}
	// The mirror has both, so that neither needs to be fetched whole each time.
	if _, err := on.Head(ctx); err != nil {
		t.Error(err)
	}
	if got := git(t, r.Dir, "rev-parse", "refs/flyerbase/base"); got != main {
		t.Errorf("it has the main branch at %s", got)
	}
	if base, _, err := on.Fetch(ctx, 2); err != nil || base != pr2 {
		t.Errorf("a pull request is checked on %s, %v", base, err)
	}
	if base, _, err := r.Fetch(ctx, 2); err != nil || base != main {
		t.Errorf("on the main branch it is checked on %s, %v", base, err)
	}

	// Another one, whose name git couldn't have next to it.
	git(t, remote, "branch", "-q", "-D", "beta")
	git(t, remote, "branch", "beta/next", "main")
	at("beta", "")
	at("beta/next", main)

	r.Remote = filepath.Join(t.TempDir(), "gone")
	if _, head, err := r.On(ctx, "beta"); err == nil {
		t.Errorf("no way to the repository: %q", head)
	}
}
