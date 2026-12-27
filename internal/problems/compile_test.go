package problems

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// To compile what a spec's tests need runs none of it: neither the repository's own code
// nor the locked tests, which each leave a file behind when they run.
func TestCompileRunsNothing(t *testing.T) {
	ran := t.TempDir()
	leaves := func(who string) string {
		return fmt.Sprintf("_ = os.WriteFile(%q, nil, 0o600)", filepath.Join(ran, who))
	}
	who := func() (names []string) {
		t.Helper()
		files, err := os.ReadDir(ran)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			names = append(names, f.Name())
		}
		return names
	}
	const main = "package calc\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) {\n\t%s\n\tos.Exit(m.Run())\n}\n"
	locked := strings.Replace(lockedAdd, "import \"testing\"\n", "", 1)
	locked = strings.Replace(locked, "package calc\n", fmt.Sprintf(main, leaves("a locked test")), 1)
	// What go is given to compile has the locked tests in it.
	given, noted := filepath.Join(t.TempDir(), "given"), filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(noted, fmt.Appendf(nil, "#!/bin/sh\ncase \"$*\" in \"test -exec true \"*) cp calc/add_test.go %q;; esac\nexec go \"$@\"\n", given), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, lacks := range []bool{false, true} {
		tests := locked
		if lacks { // what the base has not: the change is to bring it
			tests += "\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.Fatal()\n\t}\n}\n"
		}
		task := fixtureTask()
		task.Spec.Tests.Files[0].SHA256 = sum(tests)
		f := newFixture(t, task, map[string]string{"tests/add_test.go": tests})
		writeFiles(t, f.repo, map[string]string{
			"report/init.go":      "package report\n\nimport \"os\"\n\nfunc init() {\n\t" + leaves("the package") + "\n}\n",
			"report/init_test.go": "package report\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestLeaves(t *testing.T) {\n\t" + leaves("its test") + "\n}\n",
		})
		git(t, f.repo, "add", "-A")
		git(t, f.repo, "commit", "-q", "-m", "packages that leave something")
		in, c := SpecInput{Spec: f.spec, Repo: f.repo, Runs: 1}, Checker{TempDir: t.TempDir()}
		compiler := c
		compiler.Go = noted
		if err := compiler.Compile(t.Context(), in); err != nil {
			t.Errorf("lacks %v: %v", lacks, err)
		}
		if b, err := os.ReadFile(given); err != nil || string(b) != tests || os.Remove(given) != nil {
			t.Errorf("lacks %v: go compiled other tests than the locked ones (%v):\n%s", lacks, err, b)
		}
		if names := who(); len(names) > 0 {
			t.Errorf("lacks %v: to compile ran %v", lacks, names)
		}
		if left, err := os.ReadDir(c.TempDir); err != nil || len(left) > 0 {
			t.Errorf("lacks %v: it left %v (%v)", lacks, left, err)
		}
		// The same with the tests run, so that this would notice.
		if _, _, err := c.SpecBase(t.Context(), in); err != nil {
			t.Fatal(err)
		}
		want := "[a locked test its test the package]"
		if lacks {
			want = "[its test the package]"
		}
		if names := who(); fmt.Sprint(names) != want {
			t.Errorf("lacks %v: the check of the base ran %v, want %s", lacks, names, want)
		}
		for _, name := range who() {
			if err := os.Remove(filepath.Join(ran, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// What can't be compiled at all is an error, of the kind that a check's own would be.
func TestCompileRefuses(t *testing.T) {
	f := newFixture(t, fixtureTask(), nil)
	in := SpecInput{Spec: f.spec, Repo: f.repo}
	c := Checker{TempDir: t.TempDir()}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Compile(gone, in); !errors.Is(err, context.Canceled) {
		t.Errorf("nobody waits for it any more, and it says %v", err)
	}
	other := in
	other.Base = "nowhere"
	if err := c.Compile(t.Context(), other); err == nil || !strings.Contains(err.Error(), "base nowhere") {
		t.Errorf("on a commit that isn't there: %v", err)
	}
	noGo := c
	noGo.Go = "no-such-go"
	if err := noGo.Compile(t.Context(), in); err == nil || !strings.Contains(err.Error(), "no-such-go") {
		t.Errorf("without go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.spec.Dir, "tests", "add_test.go"), []byte("package calc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Compile(t.Context(), in); !errors.Is(err, ErrSpec) {
		t.Errorf("with another locked test than the spec's: %v", err)
	}
	g := newFixture(t, fixtureTask(), nil)
	missing := g.branch("missing-module", edits(map[string]string{"go.mod": nowhereMod, "go.sum": goSumNowhere, "calc/uses.go": uses("calc")}))
	if err := c.Compile(t.Context(), SpecInput{Spec: g.spec, Repo: g.repo, Base: missing}); !errors.Is(err, ErrEnvironment) {
		t.Errorf("on a base that go can't load: %v", err)
	}
	if left, err := os.ReadDir(c.TempDir); err != nil || len(left) > 0 {
		t.Errorf("it left %v (%v)", left, err)
	}
}
