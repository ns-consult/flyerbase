package beta

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// Work is a change as its hand-in was checked: the commits up to Head, on top of
// Base.
type Work struct {
	Base, Head string
}

// Check says whether both are the ids of commits, before git sees them.
func (w Work) Check() error {
	for _, c := range []string{w.Base, w.Head} {
		if !commitRE.MatchString(c) {
			return fmt.Errorf("%q isn't a commit", c)
		}
	}
	return nil
}

// Onto puts the work on a commit and returns the tree this makes. It isn't ok if
// the two conflict, in these files. What the work changes is what the check put
// on its base, however far either has moved since.
func (w Work) Onto(ctx context.Context, git problems.Git, commit string) (tree string, conflicts []string, ok bool, err error) {
	fork, err := problems.Fork(ctx, git, w.Base, w.Head)
	if err != nil {
		return "", nil, false, err
	}
	return Merge(ctx, git, "--merge-base="+fork, commit, w.Head)
}

// Merge merges two commits, which git merge-tree gets as its last arguments, and
// returns the tree that makes. It isn't ok if they conflict, in these files. It
// checks nothing out, so nothing of either runs.
func Merge(ctx context.Context, git problems.Git, args ...string) (tree string, conflicts []string, ok bool, err error) {
	out, err := git(ctx, nil, append([]string{"merge-tree", "--write-tree", "--name-only", "--no-messages"}, args...)...)
	tree, files, _ := strings.Cut(string(out), "\n")
	if err == nil {
		return tree, nil, true, nil
	}
	// Status 1 is a merge with conflicts, which prints the tree it got to,
	// then the files. A conflict between renamed directories can have none.
	// A commit that git can't find ends in status 1 too, and prints nothing.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || tree == "" {
		return "", nil, false, err
	}
	for file := range strings.Lines(files) {
		conflicts = append(conflicts, strings.TrimSuffix(file, "\n"))
	}
	return tree, conflicts, false, nil
}

// Where names the files of a conflict at the end of a sentence, if there are any.
// It names the first few: whoever merges the two sees them all.
func Where(files []string) string {
	const most = 5
	if n := len(files) - most; n > 1 {
		files = append(slices.Clone(files[:most]), fmt.Sprintf("%d other files", n))
	}
	switch n := len(files) - 1; {
	case n > 0:
		return " in " + strings.Join(files[:n], ", ") + " and " + files[n]
	case n == 0:
		return " in " + files[0]
	}
	return ""
}

// PullRequest is the number of the pull request that a hand-in's link names, or an
// error that says why that isn't one of the repository's, which is at url.
func PullRequest(url, link string) (int, error) {
	url = strings.TrimSuffix(url, "/")
	base := url + "/pull/"
	bad := fmt.Errorf("names %q, which isn't a pull request on %s", link, url)
	if len(link) <= len(base) || !strings.EqualFold(link[:len(base)], base) {
		return 0, bad
	}
	num := strings.TrimSuffix(link[len(base):], "/")
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 || strconv.Itoa(n) != num {
		return 0, bad
	}
	return n, nil
}
