package checker

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// imagePods hands out the one check executor of a running checker image.
// It serves the phases one after another, as fresh pods would.
type imagePods struct{ url string }

func (p imagePods) Claim(context.Context, time.Duration) (string, func(), error) {
	return p.url, func() {}, nil
}

// TestCheckerImage checks hand-ins in the checker image (deploy/checker),
// with the image's Go and git, a read-only root and no network:
// hack/checker-image-smoke.sh starts the image and runs this test against
// it. The gates, the second run, the hidden tests, the coverage and a spec
// check come out as the local runner's do.
func TestCheckerImage(t *testing.T) {
	url := imageURL(t)
	ctx := context.Background()
	for _, pull := range []string{rightDouble, fakeDouble, wrongDouble, forgedDouble} {
		j := sandboxJob(t, pull, true)
		local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.Run(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		res, err := (&Sandbox{Pods: imagePods{url}}).Run(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		got, want := outcome(res), outcome(local)
		t.Logf("%v", got)
		if !slices.Equal(got, want) || res.Verdict.Runner.Kind != "sandbox" {
			t.Errorf("in the image %v, locally %v", got, want)
		}
	}
	j := specJob(t)
	local, err := Local{Checker: problems.Checker{TempDir: t.TempDir()}}.SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	card, err := (&Sandbox{Pods: imagePods{url}}).SpecCheck(ctx, j)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(card.Summary())
	// The image's Go can be another release than this test's.
	t.Logf("go: %s in the image, %s here", card.Runner.Go, local.Runner.Go)
	card.Runner.Go = local.Runner.Go
	if card.Runner.Kind != "sandbox" || !sameCard(t, card, local) {
		t.Errorf("the spec check in the image:\n%s\nlocally:\n%s", card.Summary(), local.Summary())
	}
}

// A hand-in that takes ever more memory fails the test that runs into it, and the gate says
// that this is why. The executor is still there after it, and so is its pod.
func TestCheckerImageMemory(t *testing.T) {
	url := imageURL(t)
	const hungry = `package calc

var all [][]byte

// Double doubles n.
func Double(n int) int {
	for {
		b := make([]byte, 1<<20)
		for i := range b {
			b[i] = 1
		}
		all = append(all, b)
	}
}
`
	res, err := (&Sandbox{Pods: imagePods{url}}).Run(context.Background(), sandboxJob(t, hungry, false))
	if err != nil {
		t.Fatal(err)
	}
	v := res.Verdict
	i := slices.IndexFunc(v.Gates, func(g problems.Gate) bool { return g.Name == problems.GateMustPass })
	if v.Passed || v.Unfinished || i < 0 || !strings.Contains(v.Gates[i].Detail, "since the test binary crashed: fatal error: ") || !strings.HasSuffix(v.Gates[i].Detail, "memory") {
		t.Errorf("%+v\n%+v", v.Gates, v.Tests)
	}
}

// A hand-in to this repository passes in the image, in a package that
// builds with a few hundred of other modules: the image has them all. The
// smoke check then counts what the checks compiled. A program that a test
// leaves behind is gone there once it has ended.
func TestCheckerImageModules(t *testing.T) {
	url := imageURL(t)
	top, repo := git(t, ".", "rev-parse", "--show-toplevel"), t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "fetch", "-q", "--depth=1", "file://"+top, "HEAD")
	git(t, repo, "reset", "-q", "--hard", "FETCH_HEAD")
	git(t, repo, "checkout", "-q", "-b", "hand-in")
	const locked = `package sandbox

import (
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNamed(t *testing.T) {
	if !named() {
		t.Fatal("no name")
	}
}

func TestLeftBehind(t *testing.T) {
	out, err := exec.Command("sh", "-c", "sleep 300 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); syscall.Kill(pid, syscall.SIGKILL) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it is still there after its end")
		}
	}
}
`
	writeFile(t, repo, "internal/sandbox/named.go", "package sandbox\n\nfunc named() bool { return true }\n")
	writeFile(t, repo, "internal/sandbox/named_test.go", locked)
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "Name it")

	file, err := writeFiles(t.TempDir(), desk.SpecFile, fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: named
spec:
  problem: p1
  brief:
    objective: The sandbox package has a name.
    doneWhen:
    - id: named
      text: It has one.
  allowedPaths: ["internal/sandbox/**"]
  tests:
    files:
    - path: internal/sandbox/named_test.go
      source: tests/named_test.go
      sha256: %s
    mustPass:
    - package: ./internal/sandbox
      tests: [TestNamed, TestLeftBehind]
  timeout: 5m
`, sha(locked)), map[string]any{"tests/named_test.go": locked})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := problems.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&Sandbox{Pods: imagePods{url}}).Run(context.Background(), Job{Spec: spec, Repo: repo, Base: "main", Head: "hand-in"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Verdict.Passed || res.Verdict.CoverageText() != "The tests run its one new statement." {
		t.Errorf("in the image: %v\n%+v", outcome(res), res.Verdict.Gates)
	}
}

// imageURL is the running image's executor, from the smoke check.
func imageURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("FLYERBASE_CHECK_EXEC_URL")
	if url == "" {
		t.Skip("FLYERBASE_CHECK_EXEC_URL names no running checker image (hack/checker-image-smoke.sh)")
	}
	return url
}

// outcome is what a check found: each gate's result, then the hidden
// tests', and how much of the new code the tests run.
func outcome(r Result) []string {
	var out []string
	for _, g := range r.Verdict.Gates {
		out = append(out, fmt.Sprintf("%s: %t", g.Name, g.Passed))
	}
	if h := r.Hidden; h != nil {
		for _, tr := range h.Tests {
			out = append(out, fmt.Sprintf("hidden %s %s: %s", tr.Package, tr.Test, tr.Result))
		}
	}
	return append(out, fmt.Sprintf("passed: %t", r.Verdict.Passed), r.Verdict.CoverageText())
}
