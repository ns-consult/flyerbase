package checker

import (
	"bytes"
	"cmp"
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
	"sync"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// ErrNoPullRequest means the repository has no pull request by the number
// a hand-in names.
var ErrNoPullRequest = errors.New("no such pull request")

// errNoBranch means the repository doesn't have the branch.
var errNoBranch = errors.New("no such branch")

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
	// Dir is the local mirror, a bare repository made on first use. Checks that
	// run at the same time may share it.
	Dir string
	// Git is the git binary: "git" from PATH by default.
	Git string

	other bool // Branch isn't the one that the checker was given
}

// PullRequest is the number of the pull request patch names, or an error
// that says why patch isn't one of the repository's.
func (r *Repo) PullRequest(patch string) (int, error) { return beta.PullRequest(r.URL, patch) }

// Fetch brings the branch and pull request n into the mirror and returns
// their commits: the base to check against and the hand-in's head. The base
// is the branch's head, or the commit the pull request merged into if it
// has merged already: it changes nothing on a branch that has it. git only
// fetches here, checking every object it receives, and runs no hook, so
// nothing from the pull request runs.
func (r *Repo) Fetch(ctx context.Context, n int) (base, head string, err error) {
	return r.fetchWork(ctx, work{pull: n})
}

// work is what a hand-in brought: a pull request, by its number, or else the commit that
// the checker made of its diff.
type work struct {
	pull int
	made string
}

// String names the work in a line of the log.
func (w work) String() string {
	if w.made != "" {
		return fmt.Sprintf("a diff, %.12s", w.made)
	}
	return "#" + strconv.Itoa(w.pull)
}

func (r *Repo) fetchWork(ctx context.Context, w work) (base, head string, err error) {
	branch, head, into, err := r.fetch(ctx, w)
	return cmp.Or(into, branch), head, err
}

// made is the commit of a change that came as a diff. The mirror gets it anew if it
// doesn't have it any more, since no branch of the repository does.
func (r *Repo) made(ctx context.Context, d beta.Diff) (string, error) {
	if err := d.Check(); err != nil {
		return "", fmt.Errorf("%w: %w", beta.ErrDiff, err)
	}
	if err := r.init(ctx); err != nil {
		return "", err
	}
	switch there, err := r.bring(ctx, d.Base); {
	case err != nil:
		return "", err
	case !there:
		return "", fmt.Errorf("%w: %s has no commit %s", beta.ErrDiff, strings.TrimSuffix(r.URL, "/"), d.Base)
	}
	return d.Commit(ctx, r.with)
}

// fetch is Fetch, telling the branch's head from the commit that the pull
// request merged into, which is empty while it hasn't.
func (r *Repo) fetch(ctx context.Context, w work) (branch, head, into string, err error) {
	if err := r.init(ctx); err != nil {
		return "", "", "", err
	}
	if head = w.made; head != "" {
		_, err = r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(), r.refspec())
	} else {
		head, err = r.pull(ctx, w.pull, r.refspec())
	}
	if err != nil {
		return "", "", "", err
	}
	if branch, err = r.commit(ctx, r.ref()); err != nil {
		return "", "", "", err
	}
	if into, err = r.mergedInto(ctx, w.pull, head, head, branch); err != nil {
		return "", "", "", err
	}
	return branch, head, into, nil
}

// pull brings pull request n into the mirror, and more refs with it, and
// returns the head it has now.
func (r *Repo) pull(ctx context.Context, n int, more ...string) (string, error) {
	num := strconv.Itoa(n)
	ref := "refs/flyerbase/pull/" + num
	if _, err := r.git(ctx, append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(),
		"+refs/pull/" + num + "/head:" + ref}, more...)...); err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref refs/pull/") {
			return "", fmt.Errorf("%w: %s has no pull request %d", ErrNoPullRequest, strings.TrimSuffix(r.URL, "/"), n)
		}
		return "", err
	}
	return r.commit(ctx, ref)
}

// bring brings a commit into the mirror unless it is there already, and says
// whether the repository still has it: one that a pull request was pushed
// over with another may be gone.
func (r *Repo) bring(ctx context.Context, id string) (bool, error) {
	if _, err := r.commit(ctx, id); err == nil {
		return true, nil
	}
	_, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(), id)
	if err != nil && strings.Contains(err.Error(), "not our ref") {
		return false, nil
	}
	return err == nil, err
}

// bringAll brings those of the commits that the mirror lacks, all in one go: a new
// checker's mirror is empty, and one fetch each takes many minutes. It leaves out what the
// repository doesn't have any more, which bring says of each.
func (r *Repo) bringAll(ctx context.Context, ids []string) error {
	var want []string
	for _, id := range ids {
		if id == "" || slices.Contains(want, id) {
			continue
		}
		if _, err := r.commit(ctx, id); err != nil {
			want = append(want, id)
		}
	}
	for len(want) > 0 {
		_, err := r.git(ctx, append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote()}, want...)...)
		if err == nil || !strings.Contains(err.Error(), "not our ref") {
			return err
		}
		// Git names the first one that is gone, and brings none.
		had := len(want)
		if want = slices.DeleteFunc(want, func(id string) bool { return strings.Contains(err.Error(), "not our ref "+id) }); len(want) == had {
			return nil // each is asked for by itself, then
		}
	}
	return nil
}

// passed is a change as the checker passed it, named by its hand-in's id, and the
// commit that it passed on top of.
func (r *Repo) passed(ctx context.Context, a desk.Against) (base string, change *problems.Fake, err error) {
	if a.Base == "" || a.Head == "" {
		return "", nil, fmt.Errorf("the verdict on hand-in %s doesn't say which commits passed", a.Handin)
	}
	for _, id := range []string{a.Base, a.Head} {
		switch there, err := r.bring(ctx, id); {
		case err != nil:
			return "", nil, err
		case !there:
			return "", nil, fmt.Errorf("%s no longer has commit %.12s of hand-in %s", strings.TrimSuffix(r.URL, "/"), id, a.Handin)
		}
	}
	res, err := problems.Checker{Git: r.Git}.Resolve(ctx, problems.Input{Repo: r.Dir, Base: a.Base, Head: a.Head})
	if err != nil {
		return "", nil, err
	}
	return res.Base, &problems.Fake{Name: a.Handin, Patch: res.Patch}, nil
}

// Head brings the branch into the mirror and returns its head: the base
// a spec check runs on, as the spec's hand-ins will be checked.
func (r *Repo) Head(ctx context.Context) (string, error) {
	if err := r.init(ctx); err != nil {
		return "", err
	}
	if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote(), r.refspec()); err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref refs/heads/") {
			return "", fmt.Errorf("%w: %s has no branch %s", errNoBranch, strings.TrimSuffix(r.URL, "/"), r.branch())
		}
		return "", err
	}
	return r.commit(ctx, r.ref())
}

// On is the repository for a problem whose hand-ins collect on another of its
// branches (issue #669), with that branch's head: they are checked against it.
// While there is no such branch, nothing has collected yet. Then it is the
// repository as it was, and no head.
func (r *Repo) On(ctx context.Context, branch string) (*Repo, string, error) {
	if branch == "" || branch == r.branch() {
		return r, "", nil
	}
	on := *r
	on.Branch, on.other = branch, true
	head, err := on.Head(ctx)
	if errors.Is(err, errNoBranch) {
		return r, "", nil
	}
	return &on, head, err
}

// Merged says whether the branch took in pull request n, whose head was
// head when it was checked, between two of its commits, from and to, and
// still has it.
func (r *Repo) Merged(ctx context.Context, n int, head, from, to string) (bool, error) {
	l, err := r.Landed(ctx, n, head, from, to)
	return l != nil && l.Revert == nil, err
}

// mergedInto is the commit that pull request n merged into: the one before
// what the branch took it in with, between from and to, or "" if it didn't.
// A merge has the pull request's head as a parent. A squash merge is one
// commit whose subject ends with the pull request's number, as GitHub
// writes it: "Fix the total (#12)". A rebase leaves its work alone.
func (r *Repo) mergedInto(ctx context.Context, n int, head, from, to string) (string, error) {
	// The branch's own commits only: another repository's, merged into it,
	// could have the same number.
	commits, err := r.git(ctx, "log", "--first-parent", "--format=%P%x00%s", from+".."+to)
	if err != nil {
		return "", err
	}
	for c := range strings.Lines(string(commits)) {
		list, subject, _ := strings.Cut(strings.TrimSuffix(c, "\n"), "\x00")
		parents := strings.Fields(list)
		if len(parents) > 0 && (slices.Contains(parents[1:], head) || strings.HasSuffix(subject, "(#"+strconv.Itoa(n)+")")) {
			return parents[0], nil
		}
	}
	ls, err := r.landings(ctx, from, to)
	if err != nil {
		return "", err
	}
	took, err := r.unnamed(ctx, head, ls, from, to)
	if err != nil || took == nil {
		return "", err
	}
	return r.commit(ctx, took[0].commit+"^")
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

// ref is where the mirror has the branch.
func (r *Repo) ref() string {
	if r.other {
		// One name can't be a directory of another's.
		return "refs/flyerbase/on/" + strings.ReplaceAll(r.branch(), "/", "+")
	}
	return "refs/flyerbase/base"
}

// refspec has git fetch the branch into the mirror.
func (r *Repo) refspec() string { return "+refs/heads/" + r.branch() + ":" + r.ref() }

func (r *Repo) remote() string {
	if r.Remote != "" {
		return r.Remote
	}
	return strings.TrimSuffix(r.URL, "/") + ".git"
}

// writes is held by whoever makes a mirror or fetches into one: of two that do that at
// the same time, git has one fail, since both would move the branch.
var writes sync.Mutex

// init makes the mirror unless it is already a git repository.
func (r *Repo) init(ctx context.Context) error {
	if r.Dir == "" {
		return errors.New("the repository has no mirror directory")
	}
	writes.Lock()
	defer writes.Unlock()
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

// with is git with more environment.
func (r *Repo) with(ctx context.Context, env []string, args ...string) ([]byte, error) {
	return r.gitWith(ctx, env, nil, args...)
}

// gitWith is git with more environment, and with stdin as its input. It
// returns what git printed even when git failed.
func (r *Repo) gitWith(ctx context.Context, env []string, stdin []byte, args ...string) ([]byte, error) {
	bin := r.Git
	if bin == "" {
		bin = "git"
	}
	sub := args[0]
	if sub == "fetch" {
		writes.Lock()
		defer writes.Unlock()
	}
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
		return out, fmt.Errorf("git %s: %w: %s", sub, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
