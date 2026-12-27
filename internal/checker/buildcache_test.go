package checker

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// compiles reports whether go compiles anything in src to build pkg with that cache.
func compiles(t *testing.T, src, cache, pkg string) bool {
	t.Helper()
	cmd := exec.Command("go", "build", "-x", pkg)
	cmd.Dir, cmd.Env = src, append(os.Environ(), "GOCACHE="+cache, "GOFLAGS=", "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.Contains(string(out), "/compile")
}

// With a warm cache go compiles nothing that is in it, however old it is
// and whatever else was built first. What it does compile goes to its own
// cache, and the warm one stays as it was.
func TestLinkBuildCache(t *testing.T) {
	t.Parallel()
	src, warm, cache := t.TempDir(), filepath.Join(t.TempDir(), "warm"), filepath.Join(t.TempDir(), "cache")
	writeFile(t, src, "go.mod", "module example.com/p\n\ngo 1.27\n")
	writeFile(t, src, "one/one.go", "package one\n\nfunc One() int { return 1 }\n")
	writeFile(t, src, "two/two.go", "package two\n\nfunc Two() int { return 2 }\n")
	compiles := func(cache, pkg string) bool {
		t.Helper()
		return compiles(t, src, cache, pkg)
	}
	files := func() []string {
		t.Helper()
		var out []string
		err := filepath.WalkDir(warm, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				out = append(out, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if !compiles(warm, "./...") {
		t.Fatal("the first build compiled nothing")
	}
	entries, monthAgo := 0, time.Now().Add(-30*24*time.Hour)
	filled := files()
	for _, f := range filled {
		if filepath.Dir(f) != warm {
			entries++
		}
		if err := os.Chtimes(f, monthAgo, monthAgo); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := LinkBuildCache(warm, cache); err != nil || n != entries {
		t.Fatalf("linked %d of %d entries: %v", n, entries, err)
	}
	for i, pkg := range []string{"./one", "./two"} {
		if compiles(cache, pkg) {
			t.Errorf("build %d, of %s, compiled what the warm cache has", i+1, pkg)
		}
	}
	writeFile(t, src, "one/one.go", "package one\n\nfunc One() int { return 3 }\n")
	if !compiles(cache, "./one") || compiles(cache, "./one") {
		t.Error("a changed package should compile once")
	}
	if now := files(); len(now) != len(filled) {
		t.Errorf("the warm cache has %d files, and had %d", len(now), len(filled))
	}

	if _, err := LinkBuildCache(filepath.Join(src, "nowhere"), t.TempDir()); err == nil {
		t.Error("a warm cache that isn't there should be an error")
	}
}

// The executor's first check starts the build cache off, and only that
// one. Without the warm cache a check still runs.
func TestExecWarmCache(t *testing.T) {
	t.Parallel()
	warm, cache := t.TempDir(), t.TempDir()
	entry := filepath.Join(warm, "ab", "ab12-d")
	if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ask := func(e *Exec) {
		t.Helper()
		if code, res := post(t, e, tarOf(t)); code != http.StatusBadRequest || !strings.Contains(res.Error, "a check needs") {
			t.Fatalf("an empty request: %d %+v", code, res)
		}
	}
	e := &Exec{Dir: t.TempDir(), WarmCache: warm, GoCache: cache}
	link := filepath.Join(cache, "ab", "ab12-d")
	ask(e)
	if to, err := os.Readlink(link); err != nil || to != entry {
		t.Fatalf("the first check linked %q (%v), want %s", to, err, entry)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	ask(e)
	if _, err := os.Lstat(link); err == nil {
		t.Error("the second check started the cache off again")
	}
	ask(&Exec{Dir: t.TempDir(), WarmCache: filepath.Join(warm, "nowhere"), GoCache: t.TempDir()})
}

// What go compiled with one check's cache, go takes from another's once it is there. The
// links that both of them have to the warm one don't go along.
func TestPackBuildCache(t *testing.T) {
	t.Parallel()
	src, warm, one, two := t.TempDir(), filepath.Join(t.TempDir(), "warm"), t.TempDir(), t.TempDir()
	writeFile(t, src, "go.mod", "module example.com/p\n\ngo 1.27\n")
	writeFile(t, src, "base/base.go", "package base\n\nfunc One() int { return 1 }\n")
	writeFile(t, src, "more/more.go", "package more\n\nimport \"example.com/p/base\"\n\nfunc Two() int { return 2 * base.One() }\n")
	compiles(t, src, warm, "./base")
	for _, dir := range []string{one, two} {
		if _, err := LinkBuildCache(warm, dir); err != nil {
			t.Fatal(err)
		}
	}
	if !compiles(t, src, one, "./more") {
		t.Fatal("nothing was left to compile")
	}
	var packed bytes.Buffer
	if err := packBuildCache(&packed, one); err != nil {
		t.Fatal(err)
	}
	var names []string
	for tr := tar.NewReader(&packed); ; {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name, ok := strings.CutPrefix(hdr.Name, dirCache+"/")
		if _, err := os.Stat(filepath.Join(warm, name)); !ok || err == nil {
			t.Errorf("%s went along (%v)", hdr.Name, err)
		}
		if err := addToBuildCache(two, name, tr); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if len(names) == 0 || compiles(t, src, two, "./more") {
		t.Errorf("with %d entries of the other cache, go compiled the package again", len(names))
	}

	// An entry that is there stays, and nothing else gets in.
	p := filepath.Join(two, filepath.FromSlash(names[0]))
	was, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := addToBuildCache(two, names[0], strings.NewReader("other")); err != nil {
		t.Errorf("an entry that is there: %v", err)
	}
	if now, err := os.ReadFile(p); err != nil || !bytes.Equal(now, was) {
		t.Errorf("it changed (%v)", err)
	}
	for _, name := range []string{"trim.txt", "../x", names[0] + "x", "ab/../" + names[0], strings.ToUpper(names[0])} {
		if err := addToBuildCache(two, name, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "has no entry") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := packBuildCache(io.Discard, filepath.Join(src, "nowhere")); err == nil {
		t.Error("a cache that isn't there should be an error")
	}
}
