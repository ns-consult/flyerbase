package problems

import (
	"context"
	"strings"
)

// Git runs git in some repository, with these environment variables on top of
// its own, and returns what git printed even when it failed.
type Git func(ctx context.Context, env []string, args ...string) ([]byte, error)

// Fork is the commit that the work up to head started from, as base sees it:
// what differs between the two is what the work changes.
//
// That is their merge base. There can be several, such as when work started
// from a branch that collects changes, and its author has merged the main branch
// into it since. Seen from one of them alone, what the others brought would look
// like the work's own. So it is what they make together then, in a commit that no
// branch has.
func Fork(ctx context.Context, git Git, base, head string) (string, error) {
	out, err := git(ctx, nil, "merge-base", "--all", base, head)
	if err != nil {
		return "", err
	}
	all := strings.Fields(string(out))
	fork := all[0]
	for _, id := range all[1:] {
		tree, err := git(ctx, nil, "merge-tree", "--write-tree", "--no-messages", fork, id)
		if err == nil {
			fork, err = CommitTree(ctx, git, strings.TrimSpace(string(tree)), "merge base", fork, id)
		}
		if err != nil {
			// They conflict, or git is older than 2.38: its own pick, then.
			return all[0], ctx.Err()
		}
	}
	return fork, nil
}

// CommitTree makes a commit of a tree that git needs one of for a while. No
// branch gets it, and it says nothing of who made it, or when: the same tree
// makes the same commit.
func CommitTree(ctx context.Context, git Git, tree, message string, parents ...string) (string, error) {
	args := []string{"commit-tree", "-m", message}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := git(ctx, []string{
		"GIT_AUTHOR_NAME=flyerbase", "GIT_AUTHOR_EMAIL=flyerbase@localhost", "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME=flyerbase", "GIT_COMMITTER_EMAIL=flyerbase@localhost", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
	}, append(args, tree)...)
	return strings.TrimSpace(string(out)), err
}
