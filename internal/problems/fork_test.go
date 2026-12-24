package problems

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Work started where it left what the base has: also when the base is a branch
// that is built anew all the time, and when its author took the main branch in
// since, which makes two places it could have started from.
func TestFork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo")
	git(t, t.TempDir(), "init", "-q", "-b", "main", repo)
	run := func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		return Checker{}.gitWith(ctx, repo, env, nil, args...)
	}
	on := func(commit string) { git(t, repo, "checkout", "-q", "--detach", commit) }
	add := func(file, text string) string {
		writeFiles(t, repo, map[string]string{file: text})
		git(t, repo, "add", "-A")
		git(t, repo, "commit", "-q", "-m", file)
		return git(t, repo, "rev-parse", "HEAD")
	}
	merge := func(commit string) string {
		git(t, repo, "merge", "-q", "-m", "Bring it up to date", commit)
		return git(t, repo, "rev-parse", "HEAD")
	}
	// built is a branch that collects changes, on a commit of the main one, with
	// the branch it was before as another parent.
	built := func(main string, before ...string) {
		args := []string{"commit-tree", "-m", "built anew", "-p", main}
		for _, b := range before {
			args = append(args, "-p", b)
		}
		on(git(t, repo, append(args, main+"^{tree}")...))
	}

	main1 := add("main.txt", "1\n")
	built(main1)
	beta1 := add("other.txt", "another's\n")
	on(main1)
	fromMain := add("own.txt", "mine\n")
	on(beta1)
	fromBeta := add("own.txt", "mine\n")
	on(main1)
	main2 := add("main.txt", "2\n")
	built(main2, beta1)
	beta2 := add("other.txt", "another's\n")
	built(main2, beta2) // now without that change
	beta3 := add("third.txt", "a third's\n")
	on(fromBeta)
	upToDate := merge(main2)
	on(main1)
	main3 := add("other.txt", "the main branch's own\n")
	on(fromBeta)
	git(t, repo, "merge", "-q", "-X", "ours", "-m", "Bring it up to date", main3)
	settled := git(t, repo, "rev-parse", "HEAD")
	built(main3, beta1)
	beta4 := git(t, repo, "rev-parse", "HEAD")

	for _, c := range []struct {
		name, base, head string
		want             string // the fork, if it is a commit that a branch has
		files            string // what the work changes since
	}{
		{"from the main branch", main1, fromMain, main1, "own.txt"},
		{"from the main branch, which has moved", main2, fromMain, main1, "own.txt"},
		{"from the main branch, for the other one", beta2, fromMain, main1, "own.txt"},
		{"from the other one", beta1, fromBeta, beta1, "own.txt"},
		{"from the other one, built anew since", beta2, fromBeta, beta1, "own.txt"},
		{"from the other one, built anew without a change", beta3, fromBeta, beta1, "own.txt"},
		{"with the main branch merged in", beta2, upToDate, "", "own.txt"},
		{"with the main branch merged in, for that one", main2, upToDate, main2, "other.txt own.txt"},
		{"nothing of its own", beta2, beta1, beta1, ""},
	} {
		got, err := Fork(ctx, run, c.base, c.head)
		if err != nil || c.want != "" && got != c.want {
			t.Errorf("%s: %s, %v; want %s", c.name, got, err, c.want)
			continue
		}
		if files := strings.Fields(git(t, repo, "diff", "--name-only", got, c.head)); strings.Join(files, " ") != c.files {
			t.Errorf("%s: it changes %v, want %s", c.name, files, c.files)
		}
		if again, err := Fork(ctx, run, c.base, c.head); err != nil || again != got {
			t.Errorf("%s: the second time %s, %v; want %s", c.name, again, err, got)
		}
	}

	// Two that conflict can't be put together, so it is one of them.
	if got, err := Fork(ctx, run, beta4, settled); err != nil || got != beta1 && got != main3 {
		t.Errorf("two that conflict: %s, %v; want %s or %s", got, err, beta1, main3)
	}
	if got, err := Fork(ctx, run, "nope", fromMain); err == nil {
		t.Errorf("no such base: %s", got)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := Fork(gone, run, beta2, upToDate); err == nil {
		t.Errorf("no time: %s", got)
	}
}
