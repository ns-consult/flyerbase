// Package repos keeps the code of projects whose people don't use Git: one bare
// repository each, on a disk of ours, which several tools change at once. A tool sends all
// files of its folder and the commit that it started from, and Merge puts its changes
// together with what others did since. When its owner takes a project elsewhere, Bundle
// gives the repository with its whole history.
//
// It runs git (2.38 or newer) and never checks files out: nothing that a project holds is
// run or becomes a file here.
package repos

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxFiles is how many files a project's folder may hold.
	MaxFiles = 2000
	// MaxBytes is how much they may have together.
	MaxBytes = 20 << 20
	// maxRepo bounds a repository with its history.
	maxRepo = 200 << 20

	// Tools' changes land on mainRef, and once a project collects them for a release
	// (StartBeta) on betaRef. Then mainRef has what is released.
	mainRef = "refs/heads/main"
	betaRef = "refs/heads/beta"
	// timeout bounds a git command: the repositories are small.
	timeout = 30 * time.Second
)

var (
	// ErrBad means that what was sent can't be a change.
	ErrBad = errors.New("not a change")
	// ErrMoved means that somebody else's change landed first: merge again.
	ErrMoved = errors.New("another change went in first")
	// ErrFull means that the repository has no room left.
	ErrFull = errors.New("the project's history is full")

	projectName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	commitName  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Store is the repositories under Dir.
type Store struct {
	Dir   string
	locks sync.Map // project → *sync.Mutex
}

// Change is what one tool did.
type Change struct {
	// Base is the commit that the tool's folder started from, or "" for a first version.
	Base string `json:"base"`
	// Files are all files of the folder by their path.
	Files map[string][]byte `json:"files"`
	// Author names the tool, and Message says what it did.
	Author  string `json:"author"`
	Message string `json:"message"`
	// Task is the item that it was for, if any.
	Task string `json:"task,omitempty"`
}

// Merged is a change together with what others did since its base.
type Merged struct {
	// Commit is what Land takes, on top of On, the newest commit before it. Both are the
	// same if the change brings nothing new. With conflicts there is no commit.
	Commit string `json:"commit,omitempty"`
	On     string `json:"on,omitempty"`
	// Files are all files with both sides' changes. Where the two changed the same lines,
	// a file has both versions between git's markers, and Conflicts has its path.
	Files     map[string][]byte `json:"files"`
	Conflicts []string          `json:"conflicts,omitempty"`
}

func (s *Store) lock(project string) (dir string, unlock func(), err error) {
	if len(project) > 63 || !projectName.MatchString(project) {
		return "", nil, fmt.Errorf("%w: project %q", ErrBad, project)
	}
	m, _ := s.locks.LoadOrStore(project, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return filepath.Join(s.Dir, project+".git"), mu.Unlock, nil
}

// git runs one command in a repository, with none of this machine's settings.
func git(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false", "-c", "gc.autoDetach=false"}, args...)...)
	cmd.Dir, cmd.Stdin = filepath.Dir(dir), stdin
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_COMMITTER_NAME=Flyerbase", "GIT_COMMITTER_EMAIL=noreply@flyerbase.invalid"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func exitCode(err error) int {
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	return -1
}

// refs are the newest commits of the project's two branches, each "" while there is none.
func refs(ctx context.Context, dir string) (main, beta string, err error) {
	// A repository that wasn't finished has no HEAD, and is made at the next change.
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	out, err := git(ctx, dir, nil, "for-each-ref", "--format=%(refname) %(objectname)", mainRef, betaRef)
	for l := range strings.Lines(string(out)) {
		switch name, id, _ := strings.Cut(strings.TrimSpace(l), " "); name {
		case mainRef:
			main = id
		case betaRef:
			beta = id
		}
	}
	return main, beta, err
}

// head is the newest commit that tools work on, or "" before the first one.
func head(ctx context.Context, dir string) (string, error) {
	main, beta, err := refs(ctx, dir)
	return cmp.Or(beta, main), err
}

// Head is the newest commit of a project, or "" if it has none.
func (s *Store) Head(ctx context.Context, project string) (string, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return "", err
	}
	defer unlock()
	return head(ctx, dir)
}

// Files are the files of a project's newest commit, and that commit.
func (s *Store) Files(ctx context.Context, project string) (commit string, files map[string][]byte, err error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	if commit, err = head(ctx, dir); err != nil || commit == "" {
		return "", nil, err
	}
	files, err = read(ctx, dir, commit)
	return commit, files, err
}

// Merge puts a tool's change on top of the project's newest commit. It changes nothing
// that anybody sees: Land does.
func (s *Store) Merge(ctx context.Context, project string, c Change) (*Merged, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := prepare(ctx, dir); err != nil {
		return nil, err
	}
	on, err := head(ctx, dir)
	if err != nil {
		return nil, err
	}
	base := c.Base
	if on == "" {
		base = ""
	} else if err := onBranch(ctx, dir, base); err != nil {
		return nil, err
	}
	theirs, err := write(ctx, dir, base, c)
	if err != nil {
		return nil, err
	}
	if base == on {
		return s.merged(ctx, dir, on, theirs+"^{tree}", c)
	}
	// -z has the tree first, then the paths in conflict, then an empty one and messages.
	out, err := git(ctx, dir, nil, "merge-tree", "--write-tree", "-z", "--name-only", "--allow-unrelated-histories", on, theirs)
	if err != nil && exitCode(err) != 1 {
		return nil, err
	}
	parts := strings.Split(string(out), "\x00")
	if err == nil {
		return s.merged(ctx, dir, on, parts[0], c)
	}
	m := &Merged{On: on}
	for _, p := range parts[1:] {
		if p == "" {
			break
		}
		m.Conflicts = append(m.Conflicts, p)
	}
	if len(m.Conflicts) == 0 {
		return nil, fmt.Errorf("a merge failed and named no file: %w", err)
	}
	m.Files, err = read(ctx, dir, parts[0])
	return m, err
}

// merged is a change without conflicts: a commit of tree on the newest one.
func (s *Store) merged(ctx context.Context, dir, on, tree string, c Change) (*Merged, error) {
	m := &Merged{On: on}
	var err error
	if m.Files, err = read(ctx, dir, tree); err != nil {
		return nil, err
	}
	if on != "" {
		a, err := git(ctx, dir, nil, "rev-parse", "--verify", on+"^{tree}")
		if err != nil {
			return nil, err
		}
		b, err := git(ctx, dir, nil, "rev-parse", "--verify", tree)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(a, b) {
			m.Commit = on
			return m, nil
		}
	}
	from := "0"
	if on != "" {
		from = on
	}
	// fast-import writes the author as given, so that it needs no quoting here.
	full, err := git(ctx, dir, nil, "rev-parse", "--verify", tree)
	if err != nil {
		return nil, err
	}
	m.Commit, err = commit(ctx, dir, from, strings.TrimSpace(string(full)), nil, c)
	return m, err
}

// Land makes a merged commit the project's newest, unless another one came in between.
// It gives the diff of what it brings.
func (s *Store) Land(ctx context.Context, project, on, commit string) (diff string, err error) {
	if !commitName.MatchString(commit) || on != "" && !commitName.MatchString(on) {
		return "", fmt.Errorf("%w: a commit has 40 hex digits", ErrBad)
	}
	dir, unlock, err := s.lock(project)
	if err != nil {
		return "", err
	}
	defer unlock()
	main, beta, err := refs(ctx, dir)
	if err != nil {
		return "", err
	}
	branch, have := mainRef, main
	if beta != "" {
		branch, have = betaRef, beta
	}
	if have != commit { // or it landed, and the answer was lost
		if have != on {
			return "", ErrMoved
		}
		parent, err := git(ctx, dir, nil, "rev-list", "--parents", "--max-count=1", commit)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrBad, err)
		}
		if strings.TrimSpace(strings.TrimPrefix(string(parent), commit)) != on {
			return "", fmt.Errorf("%w: that commit isn't on the newest one", ErrBad)
		}
		if _, err := git(ctx, dir, nil, "update-ref", branch, commit, cmp.Or(on, strings.Repeat("0", 40))); err != nil {
			return "", err
		}
	}
	if on == "" || on == commit {
		return "", nil
	}
	out, err := git(ctx, dir, nil, "diff-tree", "-p", "--no-ext-diff", "--no-textconv", "--full-index", on, commit)
	return string(out), err
}

// Bundle writes the repository with its history as one file, which git clone reads. It is
// false for a project without one.
func (s *Store) Bundle(ctx context.Context, project string, w io.Writer) (bool, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return false, err
	}
	defer unlock()
	main, beta, err := refs(ctx, dir)
	if err != nil || main == "" {
		return false, err
	}
	// With HEAD, a clone has main checked out.
	args := []string{"bundle", "create", "-", "HEAD", mainRef}
	if beta != "" {
		args = append(args, betaRef)
	}
	out, err := git(ctx, dir, nil, args...)
	if err != nil {
		return false, err
	}
	_, err = w.Write(out)
	return true, err
}

// Seed fills a project's repository, if it has none, from one on this computer with the
// same branches, and says whether it did.
func (s *Store) Seed(ctx context.Context, project, from string) (bool, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return false, err
	}
	defer unlock()
	if main, _, err := refs(ctx, dir); err != nil || main != "" {
		return false, err
	}
	if from, err = filepath.Abs(from); err != nil {
		return false, err
	}
	if err := prepare(ctx, dir); err != nil {
		return false, err
	}
	// The beta of a folder that lacks one is its main branch's, later.
	if _, err := git(ctx, dir, nil, "fetch", "--quiet", "--no-tags", "--", from, "+"+mainRef+":"+mainRef); err != nil {
		return false, err
	}
	if _, err := git(ctx, dir, nil, "ls-remote", "--exit-code", "--", from, betaRef); exitCode(err) == 2 {
		return true, nil
	}
	_, err = git(ctx, dir, nil, "fetch", "--quiet", "--no-tags", "--", from, "+"+betaRef+":"+betaRef)
	return err == nil, err
}

// Remove deletes a project's repository for good.
func (s *Store) Remove(project string) error {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return err
	}
	defer unlock()
	return os.RemoveAll(dir)
}

// prepare makes the repository if there is none, and checks that it has room.
func prepare(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if _, err := git(ctx, dir, nil, "init", "--bare", "--quiet", "--template=", "--initial-branch=main"); err != nil {
			return err
		}
		return nil
	}
	if _, err := git(ctx, dir, nil, "gc", "--auto", "--quiet"); err != nil {
		return err
	}
	var size int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		i, err := d.Info()
		if err == nil {
			size += i.Size()
		}
		return err
	})
	if err == nil && size > maxRepo {
		err = ErrFull
	}
	return err
}

// onBranch checks that a base is a commit that was the newest one once.
func onBranch(ctx context.Context, dir, base string) error {
	if !commitName.MatchString(base) {
		return fmt.Errorf("%w: say which commit the files started from", ErrBad)
	}
	on, err := head(ctx, dir)
	if err != nil {
		return err
	}
	if _, err := git(ctx, dir, nil, "merge-base", "--is-ancestor", base, on); err != nil {
		return fmt.Errorf("%w: this project never had the commit %.12s", ErrBad, base)
	}
	return nil
}

func (c Change) check() error {
	if len(c.Files) == 0 || len(c.Files) > MaxFiles {
		return fmt.Errorf("%w: a project has 1 to %d files, not %d", ErrBad, MaxFiles, len(c.Files))
	}
	total := 0
	for p, b := range c.Files {
		if total += len(b); total > MaxBytes {
			return fmt.Errorf("%w: the files have more than %d MB", ErrBad, MaxBytes>>20)
		}
		if err := checkPath(p); err != nil {
			return err
		}
		for dir := parent(p); dir != ""; dir = parent(dir) {
			if _, ok := c.Files[dir]; ok {
				return fmt.Errorf("%w: %q is a file and a folder", ErrBad, dir)
			}
		}
	}
	return nil
}

func parent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// checkPath keeps out what git or a checkout on somebody's computer reads as more than a
// plain file's name.
func checkPath(p string) error {
	if len(p) > 300 || !utf8.ValidString(p) || strings.ContainsAny(p, "\\\"") || strings.ContainsFunc(p, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return fmt.Errorf("%w: the file name %q", ErrBad, p)
	}
	for part := range strings.SplitSeq(p, "/") {
		low := strings.ToLower(strings.TrimRight(part, " ."))
		if low == "" || strings.HasPrefix(low, ".git") || strings.HasPrefix(low, "git~") || strings.ContainsRune(part, ':') {
			return fmt.Errorf("%w: the file name %q", ErrBad, p)
		}
	}
	return nil
}

// write makes a commit of a change's files on its base, which no branch has.
func write(ctx context.Context, dir, base string, c Change) (string, error) {
	return commit(ctx, dir, cmp.Or(base, "0"), "", c.Files, c)
}

// commit writes a commit on from ("0" for none) with the files, or with a tree that is
// there, and returns its name.
func commit(ctx context.Context, dir, from, tree string, files map[string][]byte, c Change) (string, error) {
	line := func(s string, n int) string {
		s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || r == '<' || r == '>' }), " ")
		if r := []rune(strings.ToValidUTF8(s, "")); len(r) > n {
			s = string(r[:n])
		}
		return s
	}
	author, message := cmp.Or(line(c.Author, 60), "Somebody"), cmp.Or(line(c.Message, 200), "Change the app")+"\n"
	if task := line(c.Task, 100); task != "" {
		message += "\n" + taskKey + ": " + task + "\n"
	}
	const ref = "refs/incoming/one" // the lock on the project keeps it ours
	now := strconv.FormatInt(time.Now().Unix(), 10) + " +0000"
	var in bytes.Buffer
	fmt.Fprintf(&in, "feature done\nreset %s\n\ncommit %s\nmark :1\n", ref, ref)
	fmt.Fprintf(&in, "author %s <noreply@flyerbase.invalid> %s\ncommitter Flyerbase <noreply@flyerbase.invalid> %s\ndata %d\n%s\n", author, now, now, len(message), message)
	if from != "0" {
		fmt.Fprintf(&in, "from %s\n", from)
	}
	if tree != "" {
		fmt.Fprintf(&in, "M 040000 %s \n", tree)
	} else {
		in.WriteString("deleteall\n")
		for _, p := range slices.Sorted(maps.Keys(files)) {
			fmt.Fprintf(&in, "M 100644 inline \"%s\"\ndata %d\n", p, len(files[p]))
			in.Write(files[p])
			in.WriteByte('\n')
		}
	}
	in.WriteString("\nget-mark :1\ndone\n")
	out, err := git(ctx, dir, &in, "fast-import", "--quiet", "--force", "--date-format=raw", "--cat-blob-fd=1")
	if err != nil {
		return "", err
	}
	// The ref stays until the next change, so that nothing cleans the commit up before it lands.
	name := strings.TrimSpace(string(out))
	if !commitName.MatchString(name) {
		return "", fmt.Errorf("git fast-import answered %.80q", name)
	}
	return name, nil
}

// read gives all files of a commit or tree.
func read(ctx context.Context, dir, tree string) (map[string][]byte, error) {
	list, err := git(ctx, dir, nil, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return nil, err
	}
	var paths []string
	var ask bytes.Buffer
	for e := range strings.SplitSeq(string(list), "\x00") {
		if meta, p, ok := strings.Cut(e, "\t"); ok { // MODE blob NAME
			paths = append(paths, p)
			ask.WriteString(meta[strings.LastIndexByte(meta, ' ')+1:] + "\n")
		}
	}
	out, err := git(ctx, dir, &ask, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(bytes.NewReader(out))
	files := make(map[string][]byte, len(paths))
	for _, p := range paths {
		h, err := r.ReadString('\n') // NAME blob SIZE
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(h[strings.LastIndexByte(h, ' ')+1:]))
		if err != nil {
			return nil, fmt.Errorf("git cat-file answered %.80q", h)
		}
		b := make([]byte, n+1)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		files[p] = b[:n]
	}
	return files, nil
}
