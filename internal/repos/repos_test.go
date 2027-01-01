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
	m, err := s.Merge(t.Context(), project, Change{Base: base, Files: f, Author: "Heron", Message: "Do it", Task: "one"})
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

// What tools do collects on beta, a release takes all of it, and an earlier one can come
// back without losing anything.
func TestReleases(t *testing.T) {
	ctx, s := t.Context(), &Store{Dir: t.TempDir()}
	if err := s.StartBeta(ctx, "shop"); !errors.Is(err, ErrBad) {
		t.Fatalf("a beta of nothing: %v", err)
	}
	a := put(t, s, "shop", "", of("a", "1"))
	if _, err := s.Release(ctx, "shop", a, a, "olivia"); !errors.Is(err, ErrBad) {
		t.Fatalf("a release without a beta: %v", err)
	}
	for range 2 {
		if err := s.StartBeta(ctx, "shop"); err != nil {
			t.Fatal(err)
		}
	}
	at := func() *Released {
		t.Helper()
		r, err := s.Released(ctx, "shop")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := at(); r.Main != a || r.Beta != a || !r.Same || len(r.Waiting) != 0 || len(r.Releases) != 1 || r.Releases[0].Source != a {
		t.Fatalf("at first: %+v", r)
	}
	b := put(t, s, "shop", a, of("a", "2"))
	c := put(t, s, "shop", b, of("a", "3"))
	if r := at(); r.Main != a || r.Beta != c || r.Same || len(r.Waiting) != 2 || r.Waiting[0].Commit != c || r.Waiting[0].Title != "Do it" || r.Waiting[0].Task != "one" || r.Waiting[0].Author != "Heron" {
		t.Fatalf("two changes: %+v", r)
	}
	if _, err := s.Release(ctx, "shop", a, b, "olivia"); !errors.Is(err, ErrMoved) {
		t.Fatalf("a release of what nobody sees on beta any more: %v", err)
	}
	r1, err := s.Release(ctx, "shop", a, c, "oli\nvia\nFlyerbase-Source: x")
	if err != nil || r1.Source != c || r1.Back != "" || r1.By != "oli via Flyerbase-Source: x" {
		t.Fatalf("%+v %v", r1, err)
	}
	if again, err := s.Release(ctx, "shop", a, c, "olivia"); err != nil || *again != *r1 {
		t.Fatalf("the same call again: %+v %v", again, err)
	}
	d := put(t, s, "shop", c, of("a", "4"))
	if _, err := s.Release(ctx, "shop", a, d, ""); !errors.Is(err, ErrMoved) {
		t.Fatalf("a release on an older one: %v", err)
	}
	r2, err := s.Release(ctx, "shop", r1.Commit, d, "")
	if err != nil || r2.Source != d {
		t.Fatalf("%+v %v", r2, err)
	}
	// The one before comes back, and what came after it waits again.
	u, err := s.Release(ctx, "shop", r2.Commit, r1.Commit, "alice")
	if err != nil || u.Source != c || u.Back != r1.Commit {
		t.Fatalf("%+v %v", u, err)
	}
	if f, err := s.FilesAt(ctx, "shop", u.Commit); err != nil || !same(f, of("a", "3")) {
		t.Fatalf("%q %v", f, err)
	}
	if r := at(); r.Main != u.Commit || r.Beta != d || len(r.Waiting) != 1 || r.Waiting[0].Commit != d || len(r.Releases) != 4 || r.Releases[3].Commit != a {
		t.Fatalf("after going back: %+v", r)
	}
	// Tools go on from beta, and even the very first version can come back.
	if f, err := s.FilesAt(ctx, "shop", d); err != nil || !same(f, of("a", "4")) {
		t.Fatalf("%q %v", f, err)
	}
	if _, err := s.Release(ctx, "shop", u.Commit, a, ""); err != nil {
		t.Fatal(err)
	}
	if r := at(); r.Releases[0].Source != a || len(r.Waiting) != 3 {
		t.Fatalf("back at the start: %+v", r)
	}
	if _, err := s.FilesAt(ctx, "shop", b); !errors.Is(err, ErrMoved) {
		t.Fatalf("a version that was never released: %v", err)
	}
	has, err := s.Has(ctx, "shop", c, []string{a, b, d})
	if err != nil || !has[a] || !has[b] || has[d] {
		t.Fatalf("%v %v", has, err)
	}
	var out bytes.Buffer
	if ok, err := s.Bundle(ctx, "shop", &out); err != nil || !ok || !bytes.Contains(out.Bytes(), []byte("refs/heads/beta")) {
		t.Fatalf("bundle: %v %v", ok, err)
	}
}

// An item's work is all of its changes, without those that came in between, until a
// release has them.
func TestWork(t *testing.T) {
	ctx, s := t.Context(), &Store{Dir: t.TempDir()}
	step := func(base, task string, f files) string {
		t.Helper()
		m, err := s.Merge(ctx, "shop", Change{Base: base, Files: f, Author: "Heron", Message: "x", Task: task})
		if err == nil {
			_, err = s.Land(ctx, "shop", m.On, m.Commit)
		}
		if err != nil {
			t.Fatal(err)
		}
		return m.Commit
	}
	a := step("", "", of("a", "1"))
	if steps, _, err := s.Work(ctx, "shop", "one"); err != nil || steps != nil {
		t.Fatalf("without a beta: %v %v", steps, err)
	}
	if err := s.StartBeta(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	b := step(a, "one", of("a", "first try\n"))
	c := step(b, "one", of("a", "2\n"))
	d := step(c, "two", of("a", "2\n", "b", "another's\n"))
	e := step(d, "one", of("a", "2\n", "b", "another's\n", "c", "3\n"))
	steps, diff, err := s.Work(ctx, "shop", "one")
	if err != nil || len(steps) != 2 || steps[0] != (Step{a, c}) || steps[1] != (Step{d, e}) {
		t.Fatalf("%v %v", steps, err)
	}
	if strings.Contains(diff, "first try") || strings.Contains(diff, "another's") || !strings.Contains(diff, "+2") || !strings.Contains(diff, "+3") {
		t.Fatalf("%s", diff)
	}
	if f, err := s.At(ctx, "shop", c); err != nil || !same(f, of("a", "2\n")) {
		t.Fatalf("%q %v", f, err)
	}
	if _, err := s.At(ctx, "shop", "HEAD"); !errors.Is(err, ErrBad) {
		t.Fatalf("a name that is no commit: %v", err)
	}
	if _, err := s.Release(ctx, "shop", a, e, ""); err != nil {
		t.Fatal(err)
	}
	if steps, _, err := s.Work(ctx, "shop", "one"); err != nil || len(steps) != 0 {
		t.Fatalf("released: %v %v", steps, err)
	}
}
