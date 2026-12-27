package problems

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// fakeLooksBack is how many versions of the files that a fake changes FakeBase looks at,
// next to those at the base.
const fakeLooksBack = 20

// FakeBase is the commit to try a fake on: base, or if its patch no longer applies there,
// the newest commit before base, on base's own branch, where it does. A fake is written for
// the repository as it is that day. A branch that work collects on moves on many times
// before the fake's card is made, and what lands there changes the same files. The fake says
// as much about the tests where it was written, and nothing at all where it can't be tried:
// an attack could count for nothing though all of its fakes were good. Where none of the
// last versions of its files fits, it is base, and the apply gate says why.
func (c Checker) FakeBase(ctx context.Context, repo, base string, patch []byte) (string, error) {
	// In the repository's own directory, git takes the paths as they are in the patch,
	// wherever in a checkout repo is.
	dir, err := c.git(ctx, repo, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	repo = strings.TrimSuffix(string(dir), "\n")
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-fake-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	fits := func(commit string) (bool, error) {
		if _, err := c.gitWith(ctx, repo, index, nil, "read-tree", commit); err != nil {
			return false, err
		}
		_, err := c.gitWith(ctx, repo, index, patch, "apply", "--cached", "--check", "--whitespace=nowarn", "-")
		return err == nil, ctx.Err()
	}
	if ok, err := fits(base); ok || err != nil {
		return base, err
	}
	stat, err := c.git(ctx, repo, patch, "apply", "--numstat", "-z", "--whitespace=nowarn", "-")
	if err != nil || len(stat) == 0 {
		return base, ctx.Err() // it isn't a patch
	}
	versions := []string{"rev-list", "--first-parent", "--max-count=" + strconv.Itoa(fakeLooksBack), base, "--"}
	for _, f := range splitZ(stat) { // added<TAB>deleted<TAB>path
		if f := strings.SplitN(f, "\t", 3); len(f) == 3 {
			versions = append(versions, ":(top,literal)"+f[2])
		}
	}
	changed, err := c.git(ctx, repo, nil, versions...)
	if err != nil {
		return "", err
	}
	for commit := range strings.FieldsSeq(string(changed)) {
		before, err := c.commit(ctx, repo, commit+"^")
		if err != nil {
			return base, ctx.Err() // it is the first commit that there is
		}
		if ok, err := fits(before); err != nil {
			return "", err
		} else if ok {
			return before, nil
		}
	}
	return base, nil
}
