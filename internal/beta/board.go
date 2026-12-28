package beta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// OnBoard begins what a hand-in has in place of a pull request's link if its maker sent
// the change itself, as a git diff, because it can't reach the repository on GitHub
// (issue #1111). The hand-in's id follows.
const OnBoard = "board:"

// MaxDiff is how large such a diff may be, in bytes.
const MaxDiff = 256 << 10

// Diff is a change that came without a pull request: a git diff, on a commit of the
// repository.
type Diff struct {
	Base string `json:"base"`
	Diff string `json:"diff"`
}

// Check says what is wrong with a diff before git sees it, if anything is.
func (d Diff) Check() error {
	switch {
	case !commitRE.MatchString(d.Base):
		return fmt.Errorf("%q isn't the whole id of a commit: name the one that the change was made on, as git rev-parse prints it", d.Base)
	case strings.TrimSpace(d.Diff) == "":
		return errors.New("the diff is empty")
	case len(d.Diff) > MaxDiff:
		return fmt.Errorf("the diff has %d bytes, and at most %d fit", len(d.Diff), MaxDiff)
	case !utf8.ValidString(d.Diff):
		return errors.New("the diff isn't UTF-8: write binary files into it with git diff --binary")
	}
	return nil
}

// ErrDiff means that a diff doesn't fit on its base.
var ErrDiff = errors.New("the diff doesn't apply to its base")

// Commit makes the commit that the diff is on top of its base, which git has already, and
// returns its id. The same diff on the same base makes the same commit, whoever makes it:
// so the job that puts a change on a branch can tell that it is the one that the checker
// passed. It checks nothing out, so nothing of it runs.
func (d Diff) Commit(ctx context.Context, git problems.Git) (string, error) {
	if err := d.Check(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrDiff, err)
	}
	dir, err := os.MkdirTemp("", "flyerbase-diff-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file, index := filepath.Join(dir, "diff"), []string{"GIT_INDEX_FILE=" + filepath.Join(dir, "index")}
	if err := os.WriteFile(file, []byte(d.Diff), 0o600); err != nil {
		return "", err
	}
	if _, err := git(ctx, index, "read-tree", d.Base); err != nil {
		return "", err
	}
	if _, err := git(ctx, index, "apply", "--cached", "--whitespace=nowarn", file); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Its own words name the temporary file, which says nothing to anyone.
		return "", fmt.Errorf("%w: %s", ErrDiff, strings.ReplaceAll(err.Error(), file, "the diff"))
	}
	tree, err := git(ctx, index, "write-tree")
	if err != nil {
		return "", err
	}
	return problems.CommitTree(ctx, git, strings.TrimSpace(string(tree)), "A change that was handed in as a diff", d.Base)
}
