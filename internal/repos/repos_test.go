package repos

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type files = map[string][]byte

func of(kv ...string) files {
	f := files{}
	for i := 0; i < len(kv); i += 2 {
		f[kv[i]] = []byte(kv[i+1])
	}
	return f
}

func same(a, b files) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

func put(t *testing.T, s *Store, project, base string, f files) string {
	t.Helper()
	m, err := s.Merge(t.Context(), project, Change{Base: base, Files: f, Author: "Heron", Message: "Do it"})
	if err != nil || m.Commit == "" {
		t.Fatalf("merge: %+v, %v", m, err)
	}
	if _, err := s.Land(t.Context(), project, m.On, m.Commit); err != nil {
		t.Fatal(err)
	}
	return m.Commit
}

const page = "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"

func TestTwoToolsAtOnce(t *testing.T) {
	ctx, s := t.Context(), &Store{Dir: t.TempDir()}
	binary := "\x00\x01\xff\n\x00"
	base := put(t, s, "shop", "", of("app/a.html", page, "app/ü b.txt", "x", "app/i.png", binary, "app/empty", ""))
	at, got, err := s.Files(ctx, "shop")
	if err != nil || at != base || !same(got, of("app/a.html", page, "app/ü b.txt", "x", "app/i.png", binary, "app/empty", "")) {
		t.Fatalf("%s %q %v", at, got, err)
	}

	// Each changes something else, from the same start. One removes a file.
	first := put(t, s, "shop", base, of("app/a.html", strings.Replace(page, "one", "ONE", 1), "app/i.png", binary, "app/empty", ""))
	m, err := s.Merge(ctx, "shop", Change{Base: base, Files: of("app/a.html", strings.Replace(page, "seven", "SEVEN", 1), "app/ü b.txt", "x", "app/i.png", binary, "app/empty", "", "app/new.js", "y"), Author: "Kestrel <x>\nevil", Message: "Two\nlines"})
	want := of("app/a.html", "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n", "app/i.png", binary, "app/empty", "", "app/new.js", "y")
	if err != nil || m.On != first || !same(m.Files, want) {
		t.Fatalf("%+v %v", m, err)
	}
	if at, _ := s.Head(ctx, "shop"); at != first {
		t.Fatal("a merge that hasn't landed shows")
	}
	diff, err := s.Land(ctx, "shop", m.On, m.Commit)
	if err != nil || !strings.Contains(diff, "+SEVEN") || strings.Contains(diff, "+ONE") {
		t.Fatalf("%s %v", diff, err)
	}
	if again, err := s.Land(ctx, "shop", m.On, m.Commit); err != nil || again != diff {
		t.Fatalf("landing twice: %v", err)
	}
	if _, got, _ := s.Files(ctx, "shop"); !same(got, want) {
		t.Fatalf("%q", got)
	}

	// The same lines: both versions come back, and nothing lands.
	m2, err := s.Merge(ctx, "shop", Change{Base: base, Files: of("app/a.html", strings.Replace(page, "one", "uno", 1), "app/ü b.txt", "x", "app/i.png", binary, "app/empty", "")})
	if err != nil || m2.Commit != "" || !slices.Equal(m2.Conflicts, []string{"app/a.html"}) {
		t.Fatalf("%+v %v", m2, err)
	}
	if text := string(m2.Files["app/a.html"]); !strings.Contains(text, "ONE") || !strings.Contains(text, "uno") || !strings.Contains(text, "<<<<<<<") || !strings.Contains(text, "SEVEN") {
		t.Fatal(text)
	}
	// Nothing new.
	if m, err := s.Merge(ctx, "shop", Change{Base: m.Commit, Files: want}); err != nil || m.Commit != m.On {
		t.Fatalf("%+v %v", m, err)
	}

	// It leaves with its history, and without the names that weren't asked for.
	var b bytes.Buffer
	if ok, err := s.Bundle(ctx, "shop", &b); err != nil || !ok {
		t.Fatal(ok, err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "b"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "git", "clone", "-q", "-b", "main", filepath.Join(dir, "b"), filepath.Join(dir, "c")).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	out, err := exec.CommandContext(ctx, "git", "-C", filepath.Join(dir, "c"), "log", "--format=%an|%s").Output()
	if err != nil || string(out) != "Kestrel x evil|Two lines\nHeron|Do it\nHeron|Do it\n" {
		t.Fatalf("%q %v", out, err)
	}
}

func TestOneLandsFirst(t *testing.T) {
	ctx, s := t.Context(), &Store{Dir: t.TempDir()}
	base := put(t, s, "shop", "", of("a", page))
	a, err := s.Merge(ctx, "shop", Change{Base: base, Files: of("a", page, "b", "1")})
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "shop", base, of("a", page, "c", "1"))
	if _, err := s.Land(ctx, "shop", a.On, a.Commit); !errors.Is(err, ErrMoved) {
		t.Fatal(err)
	}
}

func TestRefuses(t *testing.T) {
	ctx, s := t.Context(), &Store{Dir: t.TempDir()}
	base := put(t, s, "shop", "", of("a", "1"))
	other := put(t, s, "rival", "", of("secret", "2"))
	for _, p := range []string{"", "/a", "a//b", "../a", "a/../b", ".git/config", "a/.GIT/hooks/x", ".gitattributes", "git~1/x", "a\nb", "a\"b", "a\\b", "C:/x", "a/. /b", "a\u200db"} {
		if _, err := s.Merge(ctx, "shop", Change{Base: base, Files: files{p: nil}}); !errors.Is(err, ErrBad) {
			t.Errorf("the path %q: %v", p, err)
		}
	}
	for name, c := range map[string]Change{
		"no files":              {Base: base},
		"another's commit":      {Base: other, Files: of("a", "1")},
		"no base":               {Files: of("a", "1")},
		"an option as the base": {Base: "--output=/tmp/x", Files: of("a", "1")},
		"a file and a folder":   {Base: base, Files: of("a", "1", "a/b", "1")},
		"too much":              {Base: base, Files: files{"a": make([]byte, MaxBytes+1)}},
	} {
		if _, err := s.Merge(ctx, "shop", c); !errors.Is(err, ErrBad) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, p := range []string{"", "..", "../rival", "Shop", "a/b", "a.git"} {
		if _, _, err := s.Files(ctx, p); !errors.Is(err, ErrBad) {
			t.Errorf("project %q: %v", p, err)
		}
	}
	if _, err := s.Land(ctx, "shop", base, other); !errors.Is(err, ErrBad) {
		t.Error("another project's commit landed:", err)
	}
	if at, f, err := s.Files(ctx, "nothing-yet"); at != "" || f != nil || err != nil {
		t.Error(at, f, err)
	}
	if err := s.Remove("shop"); err != nil {
		t.Fatal(err)
	}
	if at, _ := s.Head(context.Background(), "shop"); at != "" {
		t.Error("removed, and still there")
	}
}
