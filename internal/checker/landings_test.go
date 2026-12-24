package checker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// The branch's own messages say whether a pull request's work still stands:
// what git and GitHub write in a revert, and in a revert of that, whichever
// way the two were merged.
func TestRepoLanded(t *testing.T) {
	ctx := context.Background()
	revert := func(t *testing.T, r string, args ...string) {
		t.Helper()
		git(t, r, append([]string{"revert", "--no-edit"}, args...)...)
	}
	// undo takes the last commit's change back out in one of its own, with
	// the message a squash merge gives it. ID in it is the last commit's id.
	undo := func(t *testing.T, r, message string) {
		t.Helper()
		id := git(t, r, "rev-parse", "HEAD")
		git(t, r, "revert", "--no-commit", id)
		git(t, r, "commit", "-q", "--allow-empty", "--cleanup=verbatim", "-m", strings.ReplaceAll(message, "ID", id))
	}
	// mergeTwo merges the pull request with a second commit on it.
	mergeTwo := func(t *testing.T, r string) {
		t.Helper()
		git(t, r, "checkout", "-q", "pr-2")
		writeFile(t, r, "calc/half.go", "package calc\n")
		git(t, r, "add", "-A")
		commit(t, r, "Halve too")
		git(t, r, "checkout", "-q", "main")
		git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
	}
	const stands, out = "", "reverted"
	for _, c := range []struct {
		name string
		do   func(t *testing.T, remote string)
		want string // stands, out, or out and why
	}{
		{"nothing since", func(t *testing.T, r string) { squash(t, r, 2) }, stands},
		{"reverted with git", func(t *testing.T, r string) { squash(t, r, 2); revert(t, r, "HEAD"); commit(t, r, "More") }, out},
		{"by a short id", func(t *testing.T, r string) { squash(t, r, 2); revert(t, r, "--reference", "HEAD") },
			out + ": # *** SAY WHY WE ARE REVERTING ON THE TITLE LINE ***"},
		{"reverted on GitHub, with commit details", func(t *testing.T, r string) {
			squash(t, r, 2)
			// With the line ends of a message that was edited on the web.
			undo(t, r, strings.ReplaceAll("Revert \"Double doubles (#2)\" (#3)\n\nThis reverts commit ID.\n\n* It broke sign-in  \n\n\n\nfor guests.\n\n"+
				"---------\n\nCo-authored-by: Al <al@example.com>\nSigned-off-by: Bo <bo@example.com>", "\n", "\r\n"))
		}, out + ": * It broke sign-in\n\nfor guests."},
		{"with the description", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, "Take doubling back out (#3)\n\nReverts acme/calc#2\n\nNote: guests couldn't sign in.")
		}, out + ": Take doubling back out\n\nNote: guests couldn't sign in."},
		{"with the title alone", func(t *testing.T, r string) { squash(t, r, 2); undo(t, r, `Revert "Double doubles" (#3)`) }, out},
		{"with the title alone, and its number", func(t *testing.T, r string) { squash(t, r, 2); undo(t, r, `Revert "Double doubles (#2)" (#3)`) }, out},
		{"by the id it had before it was squashed", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Revert \"Double doubles\" (#3)\n\nThis reverts commit "+git(t, r, "rev-parse", "pr-2")+".")
		}, out},
		{"with a title that two have", func(t *testing.T, r string) {
			commit(t, r, "Double doubles (#1)")
			squash(t, r, 2)
			undo(t, r, `Revert "Double doubles" (#3)`)
		}, out},
		{"with a title that a newer one has", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Double doubles (#7)")
			commit(t, r, `Revert "Double doubles" (#8)`)
		}, stands},
		{"both that have the title, one by one", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Double doubles (#7)")
			commit(t, r, `Revert "Double doubles" (#8)`)
			commit(t, r, `Revert "Double doubles" (#9)`)
		}, out},
		{"both, and brought the newer one back", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Double doubles (#7)")
			commit(t, r, `Revert "Double doubles" (#8)`)
			commit(t, r, `Revert "Double doubles" (#9)`)
			commit(t, r, `Reapply "Double doubles" (#10)`)
		}, out},
		{"both, and brought them back", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Double doubles (#7)")
			commit(t, r, `Revert "Double doubles" (#8)`)
			commit(t, r, `Revert "Double doubles" (#9)`)
			commit(t, r, `Reapply "Double doubles" (#10)`)
			commit(t, r, `Reapply "Double doubles" (#11)`)
		}, stands},
		{"the one before it, of the same title", func(t *testing.T, r string) {
			commit(t, r, "Double doubles (#1)")
			first := git(t, r, "rev-parse", "HEAD")
			squash(t, r, 2)
			commit(t, r, "Revert \"Double doubles\"\n\nThis reverts commit "+first+".")
		}, stands},
		{"another repository's", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Follow them (#3)\n\nReverts acme/other#2")
		}, stands},
		{"another pull request", func(t *testing.T, r string) {
			squash(t, r, 2)
			commit(t, r, "Halve (#20)")
			undo(t, r, "Revert \"Halve (#20)\" (#22)\n\nReverts #20")
		}, stands},
		{"in part", func(t *testing.T, r string) {
			squash(t, r, 2)
			id := git(t, r, "rev-parse", "HEAD")
			commit(t, r, "Keep the total (#3)\n\nThis partially reverts commit "+id+".\nReverts #2 in part.")
		}, stands},
		{"a merge", func(t *testing.T, r string) {
			git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #2 from al/double", "pr-2")
			revert(t, r, "-m", "1", "HEAD")
		}, out},
		{"a merge, in other words", func(t *testing.T, r string) {
			from := git(t, r, "rev-parse", "HEAD")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
			commit(t, r, "Take it out\n\nThis reverts commit "+git(t, r, "rev-parse", "HEAD")+", reversing\nchanges made to "+from+".")
		}, out + ": Take it out"},
		{"the merge after it", func(t *testing.T, r string) {
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
			git(t, r, "checkout", "-q", "-b", "next")
			writeFile(t, r, "calc/triple.go", "package calc\n")
			git(t, r, "add", "-A")
			commit(t, r, "Triple")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring that in", "next")
			revert(t, r, "-m", "1", "HEAD")
		}, stands},
		{"a merge of nothing but merges", func(t *testing.T, r string) {
			git(t, r, "branch", "behind")
			commit(t, r, "More")
			git(t, r, "checkout", "-q", "behind")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Catch up", "main")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring in nothing (#2)", "behind")
			commit(t, r, "And more")
		}, stands},
		{"a merge, by its number", func(t *testing.T, r string) {
			git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #2 from al/double", "pr-2")
			commit(t, r, "Take it out (#3)\n\nReverts #2")
		}, out + ": Take it out"},
		{"a merge, by its commit, in a merge", func(t *testing.T, r string) {
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
			git(t, r, "checkout", "-q", "-b", "undo")
			revert(t, r, "pr-2")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #3 from bo/undo\n\nIt broke sign-in.", "undo")
		}, out + ": It broke sign-in."},
		{"a merge that says nothing, of a commit that does", func(t *testing.T, r string) {
			squash(t, r, 2)
			git(t, r, "checkout", "-q", "-b", "undo")
			undo(t, r, "Revert \"Double doubles (#2)\"\n\nThis reverts commit ID.\n\nGuests couldn't sign in.")
			commit(t, r, "Say so in the log")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Merge pull request #3 from bo/undo\n\nRevert \"Double doubles (#2)\"", "undo")
		}, out + ": Guests couldn't sign in."},
		{"one commit of a merge", func(t *testing.T, r string) {
			mergeTwo(t, r)
			revert(t, r, "main^2")
		}, stands},
		{"all commits of a merge", func(t *testing.T, r string) {
			mergeTwo(t, r)
			first, second := git(t, r, "rev-parse", "main^2~1"), git(t, r, "rev-parse", "main^2")
			git(t, r, "revert", "--no-commit", second, first)
			commit(t, r, "Take both out\n\nThis reverts commit "+first+".\nThis reverts commit "+second+".")
		}, out + ": Take both out"},
		{"it and its revert at once", func(t *testing.T, r string) {
			squash(t, r, 2)
			it := git(t, r, "rev-parse", "HEAD")
			revert(t, r, "HEAD")
			commit(t, r, "Start over\n\nThis reverts commit "+it+".\nThis reverts commit "+git(t, r, "rev-parse", "HEAD")+".")
		}, out + ": Start over"},
		{"a fast forward", func(t *testing.T, r string) {
			git(t, r, "merge", "-q", "--ff-only", "pr-2")
			revert(t, r, "HEAD")
		}, out},
		{"its own first try", func(t *testing.T, r string) {
			git(t, r, "checkout", "-q", "pr-2")
			writeFile(t, r, "calc/half.go", "package calc\n")
			git(t, r, "add", "-A")
			commit(t, r, "Try halving")
			revert(t, r, "HEAD")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Bring it in", "pr-2")
		}, stands},
		{"brought back with git", func(t *testing.T, r string) { squash(t, r, 2); revert(t, r, "HEAD"); revert(t, r, "HEAD") }, stands},
		{"brought back by hand", func(t *testing.T, r string) {
			squash(t, r, 2)
			revert(t, r, "HEAD")
			git(t, r, "cherry-pick", "HEAD~1")
		}, stands},
		{"reverted again by someone who missed it", func(t *testing.T, r string) {
			squash(t, r, 2)
			it := git(t, r, "rev-parse", "HEAD")
			undo(t, r, "Revert \"Double doubles (#2)\"\n\nThis reverts commit ID.\n\nIt broke sign-in.")
			commit(t, r, "Tidy up\n\nThis reverts commit "+it+".")
		}, out + ": It broke sign-in."},
		{"another again, whose title it has", func(t *testing.T, r string) {
			commit(t, r, "Double doubles (#1)")
			first := git(t, r, "rev-parse", "HEAD")
			commit(t, r, "Revert \"Double doubles (#1)\"\n\nThis reverts commit "+first+".")
			squash(t, r, 2)
			commit(t, r, "Revert \"Double doubles\"\n\nThis reverts commit "+first+".")
		}, stands},
		{"and that taken back", func(t *testing.T, r string) {
			squash(t, r, 2)
			it := git(t, r, "rev-parse", "HEAD")
			undo(t, r, "Revert \"Double doubles (#2)\"\n\nThis reverts commit ID.\n\nIt broke sign-in.")
			commit(t, r, "Tidy up\n\nThis reverts commit "+it+".")
			commit(t, r, "Untidy\n\nThis reverts commit "+git(t, r, "rev-parse", "HEAD")+".")
		}, out + ": It broke sign-in."},
		{"brought back on GitHub", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, "Revert \"Double doubles (#2)\" (#3)\n\nThis reverts commit ID.")
			undo(t, r, "Reapply \"Double doubles (#2)\" (#4)\n\nThis reverts commit ID.")
		}, stands},
		{"brought back, quoting the revert", func(t *testing.T, r string) {
			squash(t, r, 2)
			it := git(t, r, "rev-parse", "HEAD")
			revert(t, r, "HEAD")
			undo(t, r, "Try it again\n\nThis reverts commit ID.\n\nThat said:\n> Revert \"Double doubles (#2)\"\n>\n> This reverts commit "+it+".")
		}, stands},
		{"brought back, by the titles alone", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, `Revert "Double doubles" (#3)`)
			undo(t, r, `Revert "Revert "Double doubles"" (#4)`)
		}, stands},
		{"brought back, by the newer title alone", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, `Revert "Double doubles" (#3)`)
			undo(t, r, `Reapply "Double doubles" (#4)`)
		}, stands},
		{"brought back by reverting a merge", func(t *testing.T, r string) {
			squash(t, r, 2)
			git(t, r, "checkout", "-q", "-b", "undo")
			revert(t, r, "HEAD")
			git(t, r, "checkout", "-q", "main")
			git(t, r, "merge", "-q", "--no-ff", "-m", "Take it out", "undo")
			revert(t, r, "-m", "1", "HEAD")
		}, stands},
		{"reverted twice", func(t *testing.T, r string) {
			squash(t, r, 2)
			revert(t, r, "HEAD")
			revert(t, r, "HEAD")
			undo(t, r, "Revert \"Reapply \"Double doubles (#2)\"\"\n\nThis reverts commit ID.\n\nNo, really.")
		}, out + ": No, really."},
		{"reverted twice, by the titles alone", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, `Revert "Double doubles" (#3)`)
			undo(t, r, `Reapply "Double doubles" (#4)`)
			undo(t, r, `Revert "Reapply "Double doubles"" (#5)`)
		}, out},
		{"and brought back, by the titles alone", func(t *testing.T, r string) {
			squash(t, r, 2)
			undo(t, r, `Revert "Double doubles" (#3)`)
			undo(t, r, `Reapply "Double doubles" (#4)`)
			undo(t, r, `Revert "Reapply "Double doubles"" (#5)`)
			undo(t, r, `Reapply "Reapply "Double doubles"" (#6)`)
		}, stands},
		{"and brought back for good", func(t *testing.T, r string) {
			squash(t, r, 2)
			for range 4 {
				revert(t, r, "HEAD")
			}
		}, stands},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			remote := newRemote(t, map[int]string{2: rightDouble})
			r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
			from, head, err := r.Fetch(ctx, 2)
			if err != nil {
				t.Fatal(err)
			}
			c.do(t, remote)
			to, err := r.Head(ctx)
			if err != nil {
				t.Fatal(err)
			}
			l, err := r.Landed(ctx, 2, head, from, to)
			if err != nil || l == nil {
				t.Fatalf("landed %+v, %v", l, err)
			}
			got := stands
			if rv := l.Revert; rv != nil {
				got = out
				if rv.Why != "" {
					got += ": " + rv.Why
				}
				if at := git(t, remote, "show", "-s", "--format=%ct", rv.Commit); fmt.Sprint(rv.At.Unix()) != at {
					t.Errorf("reverted at %v, want %s", rv.At, at)
				}
			}
			if got != c.want {
				t.Errorf("got %q, want %q\n%s", got, c.want, git(t, remote, "log", "--format=%h %p %s"))
			}
			if merged, err := r.Merged(ctx, 2, head, from, to); err != nil || merged != (c.want == stands) {
				t.Errorf("merged %v, %v", merged, err)
			}
		})
	}
}

// A branch pushed over with a history that starts at the pull request never
// took it in: a merge has a commit before it.
func TestRepoLandedOnNothing(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, map[int]string{2: rightDouble})
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	from, head, err := r.Fetch(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	git(t, remote, "checkout", "-q", "--orphan", "new")
	commit(t, remote, "Double doubles (#2)")
	git(t, remote, "branch", "-f", "main", "new")
	to, err := r.Head(ctx)
	if err != nil || to == from {
		t.Fatalf("the branch is at %s, %v", to, err)
	}
	if l, err := r.Landed(ctx, 2, head, from, to); err != nil || l != nil {
		t.Fatalf("landed %+v, %v", l, err)
	}
}

// A reason fits in a rejection, however long the message is.
func TestWhyReverted(t *testing.T) {
	if got := whyReverted("Revert \"Double\" (#3)\n\nThis reverts commit 1234567.\n\n" + strings.Repeat("é", maxReason) + "\n"); got != strings.Repeat("é", maxReason) {
		t.Errorf("%d characters that fit: got %d", maxReason, len([]rune(got)))
	}
	got := whyReverted("Take it out\n\n" + strings.Repeat("é", maxReason))
	if n := len([]rune(got)); n != maxReason || !strings.HasPrefix(got, "Take it out\n\né") || !strings.HasSuffix(got, "é…") {
		t.Errorf("too long: got %d characters, %.40q", n, got)
	}
}
