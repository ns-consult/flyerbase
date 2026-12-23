package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems"
)

const cliLockedTest = `package calc

import "testing"

func TestDouble(t *testing.T) {
	if Double(4) != 8 {
		t.Fatalf("Double(4) = %d", Double(4))
	}
}
`

// problemsFixture makes a repository whose Double is wrong and a task
// whose locked test wants it fixed. It returns the repository and spec.
func problemsFixture(t *testing.T) (string, string) {
	t.Helper()
	repo, specDir := t.TempDir(), t.TempDir()
	write := func(root, rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(repo, "go.mod", "module example.com/cli\n\ngo 1.22\n")
	write(repo, "calc/calc.go", "package calc\n\nfunc Double(n int) int { return n }\n")
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write(specDir, "tests/double_test.go", cliLockedTest)
	h := sha256.Sum256([]byte(cliLockedTest))
	write(specDir, "task.yaml", fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: fix-double
spec:
  allowedPaths: ["calc/**"]
  tests:
    files:
    - path: calc/double_test.go
      source: tests/double_test.go
      sha256: %s
    mustPass:
    - package: ./calc
      tests: [TestDouble]
`, hex.EncodeToString(h[:])))
	return repo, filepath.Join(specDir, "task.yaml")
}

func diffFor(body string) string {
	return `diff --git a/calc/calc.go b/calc/calc.go
--- a/calc/calc.go
+++ b/calc/calc.go
@@ -1,3 +1,3 @@
 package calc
 
-func Double(n int) int { return n }
+func Double(n int) int { return ` + body + ` }
`
}

func TestProblemsCheckCmd(t *testing.T) {
	repo, spec := problemsFixture(t)

	var out, errb bytes.Buffer
	err := problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", "-", "-runner", "ci"}, strings.NewReader(diffFor("2 * n")), &out, &errb)
	if err != nil {
		t.Fatal(err, errb.String())
	}
	var v problems.Verdict
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err, out.String())
	}
	if !v.Passed || v.Task != "fix-double" || v.Runner.Kind != "ci" {
		t.Fatalf("verdict %+v", v)
	}
	if !strings.Contains(errb.String(), "hand-in for fix-double passed") || !strings.Contains(errb.String(), "must-pass     passed") {
		t.Errorf("summary %q", errb.String())
	}

	patch := filepath.Join(t.TempDir(), "wrong.diff")
	if err := os.WriteFile(patch, []byte(diffFor("n + 2")), 0o644); err != nil {
		t.Fatal(err)
	}
	verdict := filepath.Join(t.TempDir(), "verdict.json")
	out.Reset()
	errb.Reset()
	err = problemsCmd([]string{"check", "-spec", spec, "-repo", repo, "-patch", patch, "-out", verdict}, nil, &out, &errb)
	if !errors.Is(err, errHandInFailed) {
		t.Fatalf("wrong fix: %v", err)
	}
	b, err := os.ReadFile(verdict)
	if err != nil || json.Unmarshal(b, &v) != nil || v.Passed || out.Len() != 0 {
		t.Fatalf("verdict file %s: %v, stdout %q", b, err, out.String())
	}
	if !strings.Contains(errb.String(), "must-pass     failed: ./calc TestDouble failed") {
		t.Errorf("summary %q", errb.String())
	}
}

func TestProblemsCmdUsage(t *testing.T) {
	repo, spec := problemsFixture(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "want a subcommand"},
		{[]string{"judge"}, "want a subcommand"},
		{[]string{"check", "-patch", "x.diff"}, "-spec is required"},
		{[]string{"check", "-spec", spec}, "give one of -patch and -head"},
		{[]string{"check", "-spec", spec, "-patch", "x.diff", "-head", "main"}, "give one of -patch and -head"},
		{[]string{"check", "-spec", spec, "-head", "main", "-runner", "laptop"}, "-runner"},
		{[]string{"check", "-spec", spec, "-head", "main", "-env", "NOEQUALS"}, "not K=V"},
		{[]string{"check", "-spec", spec, "-head", "main", "extra"}, "unexpected arguments"},
		{[]string{"check", "-spec", spec, "-repo", repo, "-head", "no-such-branch"}, "no-such-branch"},
	} {
		var out, errb bytes.Buffer
		err := problemsCmd(c.args, nil, &out, &errb)
		if err == nil || errors.Is(err, errHandInFailed) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want an error with %q", c.args, err, c.want)
		}
	}
}
