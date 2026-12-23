package checker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// ErrNoPullRequest means the repository has no pull request by the number
// a hand-in names.
var ErrNoPullRequest = errors.New("no such pull request")

// Repo is the repository a checker checks hand-ins to: each hand-in is
// one of its pull requests, checked against the head of its branch.
type Repo struct {
	// URL is the repository's web address, such as
	// https://github.com/ns-consult/flyerbase. A hand-in's patch must be
	// one of its pull requests, URL/pull/N.
	URL string
	// Remote is what git fetches from: URL.git by default.
	Remote string
	// Branch is the branch pull requests merge into: main by default.
	Branch string
	// Dir is the local mirror, a bare repository made on first use. One
	// check at a time uses it.
	Dir string
	// Git is the git binary: "git" from PATH by default.
	Git string
}

// PullRequest is the number of the pull request patch names, or an error
// that says why patch isn't one of the repository's.
func (r *Repo) PullRequest(patch string) (int, error) {
	base := strings.TrimSuffix(r.URL, "/") + "/pull/"
	bad := fmt.Errorf("names %q, which isn't a pull request on %s", patch, strings.TrimSuffix(r.URL, "/"))
	if len(patch) <= len(base) || !strings.EqualFold(patch[:len(base)], base) {
		return 0, bad
	}
	num := strings.TrimSuffix(patch[len(base):], "/")
	n, err := strconv.Atoi(num)
	if err != nil || n <= 0 || strconv.Itoa(n) != num {
		return 0, bad
	}
	return n, nil
}

// Fetch brings the branch and pull request n into the mirror and returns
// their commits: the base to check against and the hand-in's head. git
// only fetches here, checking every object it receives, and runs no hook,
// so nothing from the pull request runs.
func (r *Repo) Fetch(ctx context.Context, n int) (base, head string, err error) {
	if err := r.init(ctx); err != nil {
		return "", "", err
	}
	pull := "refs/flyerbase/pull/" + strconv.Itoa(n)
	if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(),
		"+refs/heads/"+r.branch()+":refs/flyerbase/base",
		"+refs/pull/"+strconv.Itoa(n)+"/head:"+pull); err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref refs/pull/") {
			return "", "", fmt.Errorf("%w: %s has no pull request %d", ErrNoPullRequest, strings.TrimSuffix(r.URL, "/"), n)
		}
		return "", "", err
	}
	if base, err = r.commit(ctx, "refs/flyerbase/base"); err != nil {
		return "", "", err
	}
	if head, err = r.commit(ctx, pull); err != nil {
		return "", "", err
	}
	return base, head, nil
}

// Head brings the branch into the mirror and returns its head: the base
// a spec check runs on, as the spec's hand-ins will be checked.
func (r *Repo) Head(ctx context.Context) (string, error) {
	if err := r.init(ctx); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(),
		"+refs/heads/"+r.branch()+":refs/flyerbase/base"); err != nil {
		return "", err
	}
	return r.commit(ctx, "refs/flyerbase/base")
}

func (r *Repo) branch() string {
	if r.Branch != "" {
		return r.Branch
	}
	return "main"
}

func (r *Repo) remote() string {
	if r.Remote != "" {
		return r.Remote
	}
	return strings.TrimSuffix(r.URL, "/") + ".git"
}

// init makes the mirror unless it is already a git repository.
func (r *Repo) init(ctx context.Context) error {
	if r.Dir == "" {
		return errors.New("the repository has no mirror directory")
	}
	if _, err := os.Stat(r.Dir); err == nil {
		if _, err := r.git(ctx, "rev-parse", "--git-dir"); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	_, err := r.git(ctx, "init", "--quiet", "--bare")
	return err
}

func (r *Repo) commit(ctx context.Context, ref string) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// git runs git in the mirror with no hooks and no prompts, checking every
// object it fetches. Its own housekeeping after a fetch runs before the
// fetch returns, not in the background, so nothing writes to the mirror
// while a check reads it or once its caller is done with it.
func (r *Repo) git(ctx context.Context, args ...string) ([]byte, error) {
	bin := r.Git
	if bin == "" {
		bin = "git"
	}
	sub := args[0]
	args = append([]string{"-C", r.Dir, "-c", "core.hooksPath=/dev/null", "-c", "fetch.fsckObjects=true",
		"-c", "transfer.fsckObjects=true", "-c", "maintenance.autoDetach=false", "-c", "gc.autoDetach=false"}, args...)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", sub, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
