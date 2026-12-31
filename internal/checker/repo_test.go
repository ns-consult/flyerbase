package checker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

func TestPullRequest(t *testing.T) {
	r := &Repo{URL: repoURL + "/"}
	for patch, want := range map[string]int{
		repoURL + "/pull/7":                       7,
		repoURL + "/pull/12/":                     12,
		"https://GitHub.com/Acme/Calc/pull/3":     3,
		repoURL + "/pull/0":                       0,
		repoURL + "/pull/07":                      0,
		repoURL + "/pull/-1":                      0,
		repoURL + "/pull/7/files":                 0,
		repoURL + "/pull/":                        0,
		repoURL + "/pulls/7":                      0,
		repoURL + "x/pull/7":                      0,
		"https://github.com/acme/other/pull/7":    0,
		"http://github.com/acme/calc/pull/7":      0,
		"https://github.com/acme/calc/pull/7?x=1": 0,
		"0123456789abcdef":                        0,
	} {
		n, err := r.PullRequest(patch)
		if n != want || (want == 0) != (err != nil) {
			t.Errorf("%s: %d, %v; want %d", patch, n, err, want)
		}
		if err != nil && !strings.Contains(err.Error(), "isn't a pull request on "+repoURL) {
			t.Errorf("%s: %v", patch, err)
		}
	}
}

// Fetch brings the branch and the pull request's head into the mirror,
// and a pull request that moved on brings its new head.
func TestFetch(t *testing.T) {
	remote := newRemote(t, map[int]string{1: rightDouble})
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	ctx := context.Background()
	base, head, err := r.Fetch(ctx, 1)
	if err != nil || base != git(t, remote, "rev-parse", "main") || head != git(t, remote, "rev-parse", "refs/pull/1/head") {
		t.Fatalf("base %s head %s: %v", base, head, err)
	}
	moved := pullRequest(t, remote, 1, otherRight)
	if _, head, err = r.Fetch(ctx, 1); err != nil || head != moved {
		t.Fatalf("head %s, want %s: %v", head, moved, err)
	}
	if _, _, err := r.Fetch(ctx, 2); !errors.Is(err, ErrNoPullRequest) {
		t.Fatalf("pull request 2: %v", err)
	}
	r.Branch = "release"
	if _, _, err := r.Fetch(ctx, 1); err == nil || errors.Is(err, ErrNoPullRequest) {
		t.Fatalf("a branch the remote doesn't have: %v", err)
	}
	if _, _, err := (&Repo{URL: repoURL, Remote: remote}).Fetch(ctx, 1); err == nil {
		t.Fatal("a repository with no mirror")
	}
	// An empty directory becomes the mirror.
	empty := &Repo{URL: repoURL, Remote: remote, Dir: t.TempDir()}
	if _, head, err := empty.Fetch(ctx, 1); err != nil || head != moved {
		t.Fatalf("an empty mirror directory: head %s, %v", head, err)
	}
}

// A mirror gets all the commits that it lacks at once, as many as the repository still has.
func TestBringAll(t *testing.T) {
	remote := newRemote(t, map[int]string{1: rightDouble, 2: otherRight})
	one, two := git(t, remote, "rev-parse", "refs/pull/1/head"), git(t, remote, "rev-parse", "refs/pull/2/head")
	program, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	asked := filepath.Join(t.TempDir(), "asked")
	spy := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(spy, []byte("#!/bin/sh\necho \"$*\" >> '"+asked+"'\nexec '"+program+"' \"$@\"\n"), 0o700); err != nil { //nolint:gosec // a program has to run
		t.Fatal(err)
	}
	fetches := func() int {
		t.Helper()
		b, err := os.ReadFile(asked) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), " fetch ")
	}
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror"), Git: spy}
	ctx := t.Context()
	if _, err := r.Head(ctx); err != nil {
		t.Fatal(err)
	}
	gone, never := strings.Repeat("ab", 20), strings.Repeat("cd", 20)

	was := fetches()
	if err := r.bringAll(ctx, []string{one, gone, "", two, never, one}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{one, two} {
		if _, err := r.commit(ctx, id); err != nil {
			t.Errorf("commit %s isn't there: %v", id, err)
		}
	}
	if n := fetches() - was; n > 3 { // one more for each that is gone
		t.Errorf("%d fetches for two commits, and two that are gone", n)
	}

	was = fetches()
	if err := r.bringAll(ctx, []string{one, two}); err != nil || fetches() != was {
		t.Errorf("what is there is fetched again: %v", err)
	}
	r.Remote = filepath.Join(t.TempDir(), "nowhere")
	if err := r.bringAll(ctx, []string{gone}); err == nil {
		t.Error("a repository that doesn't answer is no error")
	}
}

// treeRemote is a repository whose main has every kind of thing a commit
// can hold, and a mirror of it at that commit.
func treeRemote(t *testing.T) (remote string, r *Repo, base string) {
	t.Helper()
	remote = newRemote(t, nil)
	writeFile(t, remote, "run.sh", "#!/bin/sh\necho one\n")
	writeFile(t, remote, "calc/old.go", "package calc\n")
	writeFile(t, remote, "calc/odd \t\"né\".txt", "odd\n")
	writeFile(t, remote, "blob.bin", "\x00\x01\xff\r\n")
	writeFile(t, remote, "calc/gone \t\"é\".go", "package calc\n\n// Moved.\n")
	writeFile(t, remote, "empty", "")
	if err := os.Chmod(filepath.Join(remote, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("calc/old.go", filepath.Join(remote, "link.go")); err != nil {
		t.Fatal(err)
	}
	git(t, remote, "add", "-A")
	git(t, remote, "update-index", "--add", "--cacheinfo", "160000,"+git(t, remote, "rev-parse", "HEAD")+",vendored")
	git(t, remote, "commit", "-q", "-m", "one of each")
	r = &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	base, err := r.Head(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return remote, r, base
}

func TestRepoFiles(t *testing.T) {
	ctx := context.Background()
	_, r, base := treeRemote(t)
	files, err := r.Files(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		if len(files[i].id) != 40 {
			t.Errorf("%s has id %q", files[i].Path, files[i].id)
		}
		files[i].id = ""
	}
	if want := []File{
		{Path: "blob.bin", Mode: "100644", Size: 5},
		{Path: "calc/double.go", Mode: "100644", Size: int64(len(baseDouble))},
		{Path: "calc/gone \t\"é\".go", Mode: "100644", Size: 24},
		{Path: "calc/odd \t\"né\".txt", Mode: "100644", Size: 4},
		{Path: "calc/old.go", Mode: "100644", Size: 13},
		{Path: "empty", Mode: "100644"},
		{Path: "go.mod", Mode: "100644", Size: int64(len("module example.com/calc\n\ngo 1.24\n"))},
		{Path: "run.sh", Mode: "100755", Size: 19},
	}; !slices.Equal(files, want) {
		t.Fatalf("files %+v, want %+v", files, want)
	}
	for path, want := range map[string]string{"calc/double.go": baseDouble, "calc/odd \t\"né\".txt": "odd\n", "blob.bin": "\x00\x01\xff\r\n", "empty": ""} {
		if b, err := r.Read(ctx, base, path); err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", path, b, err)
		}
	}
	for _, path := range []string{"calc/missing.go", "calc", "vendored", "../mirror/HEAD"} {
		if b, err := r.Read(ctx, base, path); err == nil {
			t.Errorf("%s: %q", path, b)
		}
	}
	none, err := r.gitWith(ctx, nil, []byte{}, "hash-object", "-w", "-t", "tree", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	if files, err := r.Files(ctx, strings.TrimSpace(string(none))); err != nil || len(files) != 0 {
		t.Errorf("an empty tree's files: %+v, %v", files, err)
	}
	if _, err := r.Files(ctx, "no-such-commit"); err == nil {
		t.Error("the files of a commit that isn't there")
	}
}

// Patch makes, without a checkout, the diff that a pull request with the
// same changes has, and leaves nothing behind.
func TestRepoPatch(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ctx := context.Background()
	remote, r, base := treeRemote(t)
	changed := map[string][]byte{
		"calc/double.go":        []byte(rightDouble),
		"calc/new/file.go":      []byte("package file\n"),
		"calc/old.go":           nil,
		"calc/gone \t\"é\".go":  nil,
		"calc/moved.go":         []byte("package calc\n\n// Moved.\n"),
		"calc/old.go/now.go":    []byte("package now\n"), // a directory where a file was
		"calc/odd \t\"né\".txt": []byte("no newline at the end"),
		"run.sh":                []byte("#!/bin/sh\necho two\n"),
		"blob.bin":              []byte("\x00\x02\xff\r\n"),
		"go.mod":                []byte("module example.com/calc\n\ngo 1.24\n"), // as it was
		"calc/new/empty.go":     {},
		"calc/new/windows.go":   []byte("package file\r\n"),
		"-c/new/%s,dash.go":     []byte("package dash\n"),
		"calc/new/:(glob)**.go": []byte("package glob\n"),
	}
	patch, err := r.Patch(ctx, base, changed)
	if err != nil {
		t.Fatal(err)
	}

	git(t, remote, "checkout", "-q", "-b", "pr-5")
	for path, content := range changed {
		if content == nil {
			git(t, remote, "rm", "-q", "--", path)
		}
	}
	for path, content := range changed {
		if content != nil {
			mode := os.FileMode(0o644)
			if path == "run.sh" {
				mode = 0o755
			}
			writeFile(t, remote, path, string(content))
			if err := os.Chmod(filepath.Join(remote, path), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Not add -A, which would drop the submodule that has no checkout.
	git(t, remote, "--literal-pathspecs", "add", "--", "calc", "run.sh", "blob.bin", "go.mod", "-c")
	git(t, remote, "commit", "-q", "-m", "pull request 5")
	git(t, remote, "update-ref", "refs/pull/5/head", "HEAD")
	_, head, err := r.Fetch(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	pull, err := problems.Checker{}.Resolve(ctx, problems.Input{Repo: r.Dir, Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if string(patch) != string(pull.Patch) || len(patch) == 0 {
		t.Fatalf("patch\n%s\nthe pull request's\n%s", patch, pull.Patch)
	}
	// And git applies it.
	git(t, remote, "checkout", "-q", "--detach", base)
	cmd := exec.Command("git", "-C", remote, "apply", "--index")
	cmd.Stdin = strings.NewReader(string(patch))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git apply: %v\n%s", err, out)
	}
	if got, want := git(t, remote, "write-tree"), git(t, remote, "rev-parse", head+"^{tree}"); got != want {
		t.Fatalf("the patch gives tree %s, want %s", got, want)
	}

	if _, err := os.Stat(filepath.Join(r.Dir, "index")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mirror has an index: %v", err)
	}
	if left, err := os.ReadDir(tmp); err != nil || slices.ContainsFunc(left, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "flyerbase-") }) {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

func TestRepoPatchRefuses(t *testing.T) {
	ctx := context.Background()
	_, r, base := treeRemote(t)
	body := []byte("package calc\n")
	for name, c := range map[string]struct {
		changed map[string][]byte
		want    string
	}{
		"a file that isn't there, deleted": {map[string][]byte{"calc/missing.go": nil}, "there is no file calc/missing.go to delete"},
		"a directory, deleted":             {map[string][]byte{"calc": nil}, "there is no file calc to delete"},
		"a symlink, written":               {map[string][]byte{"link.go": body}, "link.go is a symlink or a submodule"},
		"a symlink, deleted":               {map[string][]byte{"link.go": nil}, "link.go is a symlink or a submodule"},
		"a submodule, written":             {map[string][]byte{"vendored": body}, "vendored is a symlink or a submodule"},
		"a path outside the repository":    {map[string][]byte{"../x.go": body}, "../x.go"},
		"an absolute path":                 {map[string][]byte{"/etc/x.go": body}, "/etc/x.go"},
		"git's own directory":              {map[string][]byte{"calc/.git/config": body}, "calc/.git/config"},
		"no path":                          {map[string][]byte{"": body}, "update-index"},
		"a file where a directory is":      {map[string][]byte{"calc": body}, "calc"},
		"a directory where a file is":      {map[string][]byte{"go.mod/x.go": body}, "go.mod"},
		"one of two":                       {map[string][]byte{"calc/double.go": body, "calc/missing.go": nil}, "calc/missing.go"},
	} {
		if patch, err := r.Patch(ctx, base, c.changed); err == nil || !strings.Contains(err.Error(), c.want) || patch != nil {
			t.Errorf("%s: %q, %v; want %q", name, patch, err, c.want)
		}
	}
	if _, err := r.Patch(ctx, "no-such-commit", map[string][]byte{"calc/double.go": body}); err == nil {
		t.Error("a patch on a commit that isn't there")
	}
	// What is there already is no change.
	for name, changed := range map[string]map[string][]byte{"nothing": nil, "the same": {"calc/double.go": []byte(baseDouble)}} {
		if patch, err := r.Patch(ctx, base, changed); err != nil || len(patch) != 0 {
			t.Errorf("%s: %q, %v", name, patch, err)
		}
	}
}
