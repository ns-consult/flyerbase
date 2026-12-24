package problems

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestTree(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	at := func(p string) string { return filepath.Join(work, filepath.FromSlash(p)) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, work, map[string]string{
		"same.txt": "same", "edited.txt": "one", "longer.txt": "one", "gone.txt": "", "dir.txt": "file", "link.txt": "same",
		"a/deep/file.txt": "deep", "extra_test.go": "package extra\n", "unknown.txt": "not tracked",
	})
	must(os.Symlink("same.txt", at("kept")))
	must(os.Symlink("same.txt", at("moved")))
	git(t, work, "init", "-q")
	git(t, work, "add", "-A")
	git(t, work, "rm", "-q", "--cached", "extra_test.go", "unknown.txt")
	// A submodule's directory is empty in a checkout.
	git(t, work, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,sub")
	must(os.Mkdir(at("sub"), 0o755))

	c, ctx := Checker{}, context.Background()
	before, err := c.readTree(ctx, work, "extra_test.go", "same.txt")
	must(err)
	if len(before) != 10 {
		t.Errorf("%d files: %v", len(before), before)
	}
	if got := before.changed(work); len(got) != 0 {
		t.Errorf("nothing changed, but %v", got)
	}

	// What changes nothing: the file written again as it was, one that git
	// doesn't track, a new one, and a file's mode.
	must(os.WriteFile(at("same.txt"), []byte("same"), 0o644))
	must(os.WriteFile(at("unknown.txt"), []byte("changed"), 0o644))
	must(os.WriteFile(at("new.txt"), []byte("new"), 0o644))
	must(os.Chmod(at("a/deep/file.txt"), 0o600))
	if got := before.changed(work); len(got) != 0 {
		t.Errorf("no file's content changed, but %v", got)
	}

	must(os.WriteFile(at("edited.txt"), []byte("two"), 0o644)) // as long as it was
	must(os.WriteFile(at("longer.txt"), []byte("one more"), 0o644))
	must(os.Remove(at("gone.txt")))
	must(os.Remove(at("dir.txt")))
	must(os.Mkdir(at("dir.txt"), 0o755))
	must(os.Remove(at("link.txt")))
	must(os.Symlink("same.txt", at("link.txt"))) // reads as it did
	must(os.Remove(at("moved")))
	must(os.Symlink("edited.txt", at("moved")))
	must(os.WriteFile(at("extra_test.go"), []byte("package other\n"), 0o644))
	want := []string{"dir.txt", "edited.txt", "extra_test.go", "gone.txt", "link.txt", "longer.txt", "moved"}
	if got := before.changed(work); !slices.Equal(got, want) {
		t.Errorf("changed %v, want %v", got, want)
	}

	if _, err := c.readTree(ctx, work, "gone.txt"); err == nil {
		t.Error("a tree without a file it should have")
	}
	if _, err := c.readTree(ctx, t.TempDir()); err == nil {
		t.Error("a tree of no repository")
	}
}
