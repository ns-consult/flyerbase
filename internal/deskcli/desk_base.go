package deskcli

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// wholeCommit is the whole id of the commit that base names in the repository of this
// directory. The desk takes no shorter one, and only the checker sees if there is no such
// commit, minutes after the lease has ended. Where there is no repository, or no git, base
// stays as it is.
func wholeCommit(base string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", args...).Output() //nolint:gosec // git, which only looks a commit up
		return strings.TrimSpace(string(out)), err
	}
	if _, err := git("rev-parse", "--git-dir"); err != nil {
		return base, nil
	}
	id, err := git("rev-parse", "--quiet", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("-base %s is no commit in the repository of this directory: give the one that the change was made on, such as HEAD, and run this in the clone that it was made in", printable(base, false))
	}
	return id, nil
}
