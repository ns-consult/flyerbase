package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/repos"
)

func TestUnpackCode(t *testing.T) {
	ctx, store := t.Context(), &repos.Store{Dir: t.TempDir()}
	land := func(base, text string) string {
		t.Helper()
		m, err := store.Merge(ctx, "shop", repos.Change{Base: base, Files: map[string][]byte{"app/index.html": []byte(text)}, Message: text, Author: "Ann"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Land(ctx, "shop", m.On, m.Commit); err != nil {
			t.Fatal(err)
		}
		return m.Commit
	}
	first := land("", "one")
	if err := store.StartBeta(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	land(first, "two")
	var bundle bytes.Buffer
	if ok, err := store.Bundle(ctx, "shop", &bundle); err != nil || !ok {
		t.Fatal(ok, err)
	}
	dir := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(filepath.Join(dir+".part", "left"), 0o700); err != nil { // by a try before
		t.Fatal(err)
	}
	if err := unpackCode(ctx, &bundle, dir); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := git("branch", "--format=%(refname:short)"); got != "beta\nmain" {
		t.Errorf("branches: %q", got)
	}
	if got := git("show", "beta:app/index.html") + git("show", "main:app/index.html") + git("remote") + git("status", "--short"); got != "twoone" {
		t.Errorf("beta, main, remotes and changes: %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "app", "index.html")); err != nil || string(b) != "one" {
		t.Errorf("the folder has %q, %v", b, err)
	}

	if err := unpackCode(ctx, strings.NewReader("no bundle"), dir+"2"); err == nil {
		t.Error("something else was taken for a bundle")
	}
	if _, err := os.Stat(dir + "2"); err == nil {
		t.Error("a failed try left a folder that looks whole")
	}
}
