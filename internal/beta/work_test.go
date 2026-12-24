package beta

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// repo runs git in a new repository.
func repo(t *testing.T) (dir string, run func(ctx context.Context, env []string, args ...string) ([]byte, error)) {
	t.Helper()
	dir = t.TempDir()
	run = func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "gc.auto=0", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
			"GIT_COMMITTER_EMAIL=t@example.com"), env...)
		return cmd.Output()
	}
	return dir, run
}

// Work goes onto a commit as the change that was checked, without what it started
// from, and where the two conflict git says in which files.
func TestWorkOnto(t *testing.T) {
	ctx := context.Background()
	dir, run := repo(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := run(ctx, nil, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	add := func(from, file, text string) string {
		t.Helper()
		if from != "" {
			git("checkout", "-q", "--detach", from)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "-m", file)
		return git("rev-parse", "HEAD")
	}
	git("init", "-q", "-b", "main")
	main1 := add("", "a.txt", "1\n")
	beta1 := add(main1, "other.txt", "another's\n")
	own := add(beta1, "own.txt", "mine\n")
	main2 := add(main1, "a.txt", "2\n")
	clash := add(main1, "own.txt", "the main branch's own\n")

	w := Work{Base: beta1, Head: own}
	tree, conflicts, ok, err := w.Onto(ctx, run, main2)
	if err != nil || !ok || conflicts != nil {
		t.Fatalf("onto a branch without what it started from: %q, %v, %v, %v", tree, conflicts, ok, err)
	}
	if files := strings.Fields(git("ls-tree", "--name-only", tree)); !slices.Equal(files, []string{"a.txt", "own.txt"}) {
		t.Errorf("that has %v", files)
	}
	if text := git("show", tree+":a.txt"); text != "2" {
		t.Errorf("the branch's own change is now %q", text)
	}
	if tree, conflicts, ok, err := w.Onto(ctx, run, clash); err != nil || ok || !slices.Equal(conflicts, []string{"own.txt"}) {
		t.Errorf("onto one that has another file there: %q, %v, %v, %v", tree, conflicts, ok, err)
	}
	for name, x := range map[string]struct {
		w    Work
		onto string
	}{
		"no such base":   {Work{Base: id1, Head: own}, main2},
		"no such head":   {Work{Base: beta1, Head: id1}, main2},
		"no such branch": {w, id1},
	} {
		if tree, _, ok, err := x.w.Onto(ctx, run, x.onto); err == nil || ok || tree != "" {
			t.Errorf("%s: %q, %v, %v", name, tree, ok, err)
		}
	}
}
