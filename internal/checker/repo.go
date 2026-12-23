package checker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// File is a file of a commit.
type File struct {
	Path string
	// Mode is its git mode: 100644, or 100755 when it can be run.
	Mode string
	Size int64
	id   string // its blob's
}

// Files lists commit's files by path. Symlinks and submodules aren't among
// them.
func (r *Repo) Files(ctx context.Context, commit string) ([]File, error) {
	files, _, err := r.tree(ctx, commit)
	return files, err
}

// tree is commit's files, and the paths of what else is in it: its
// symlinks and submodules.
func (r *Repo) tree(ctx context.Context, commit string) (files []File, others []string, err error) {
	out, err := r.git(ctx, "ls-tree", "-r", "-l", "-z", commit)
	if err != nil {
		return nil, nil, err
	}
	for e := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		// mode type id size<TAB>path
		meta, path, _ := strings.Cut(e, "\t")
		f := strings.Fields(meta)
		switch {
		case len(f) != 4: // an empty commit's
		case !strings.HasPrefix(f[0], "100"):
			others = append(others, path)
		default:
			size, err := strconv.ParseInt(f[3], 10, 64)
			if err != nil {
				return nil, nil, fmt.Errorf("git ls-tree: the size of %s: %w", path, err)
			}
			files = append(files, File{Path: path, Mode: f[0], Size: size, id: f[2]})
		}
	}
	return files, others, nil
}

// Read returns what a file of commit holds.
func (r *Repo) Read(ctx context.Context, commit, path string) ([]byte, error) {
	return r.git(ctx, "cat-file", "blob", commit+":"+path)
}

// Patch is the git diff of a hand-in on commit that gives each of the
// changed paths its new content, or deletes the ones whose content is nil.
// A file keeps its mode. Nothing is checked out: the mirror gets the new
// contents as loose objects, which its housekeeping removes in time.
func (r *Repo) Patch(ctx context.Context, commit string, changed map[string][]byte) ([]byte, error) {
	files, others, err := r.tree(ctx, commit)
	if err != nil {
		return nil, err
	}
	was := map[string]File{}
	for _, f := range files {
		was[f.Path] = f
	}
	var gone bytes.Buffer
	add := []string{"update-index", "--add"}
	for _, path := range slices.Sorted(maps.Keys(changed)) {
		f, ok := was[path]
		switch content := changed[path]; {
		case slices.Contains(others, path):
			return nil, fmt.Errorf("%s is a symlink or a submodule, not a file", path)
		case content == nil && !ok:
			return nil, fmt.Errorf("there is no file %s to delete", path)
		case content == nil:
			fmt.Fprintf(&gone, "0 %s\t%s\x00", f.id, path) // mode 0 takes it out
		default:
			id, err := r.gitWith(ctx, nil, content, "hash-object", "-w", "--stdin")
			if err != nil {
				return nil, err
			}
			add = append(add, "--cacheinfo", firstOf(f.Mode, "100644")+","+strings.TrimSpace(string(id))+","+path)
		}
	}
	tmp, err := os.MkdirTemp("", "flyerbase-patch-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	env := []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")}
	if _, err := r.gitWith(ctx, env, nil, "read-tree", commit); err != nil {
		return nil, err
	}
	if _, err := r.gitWith(ctx, env, gone.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	if _, err := r.gitWith(ctx, env, nil, add...); err != nil {
		return nil, err
	}
	return r.gitWith(ctx, env, nil, "diff-index", "--cached", "--binary", "--full-index", commit)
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
	return r.gitWith(ctx, nil, nil, args...)
}

// gitWith is git with more environment, and with stdin as its input.
func (r *Repo) gitWith(ctx context.Context, env []string, stdin []byte, args ...string) ([]byte, error) {
	bin := r.Git
	if bin == "" {
		bin = "git"
	}
	sub := args[0]
	args = append([]string{"-C", r.Dir, "-c", "core.hooksPath=/dev/null", "-c", "core.quotepath=off", "-c", "fetch.fsckObjects=true",
		"-c", "transfer.fsckObjects=true", "-c", "maintenance.autoDetach=false", "-c", "gc.autoDetach=false"}, args...)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", sub, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
