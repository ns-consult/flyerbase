package checker

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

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
// it. The gates, the hidden tests and a spec check come out as the local
// runner's do.
func TestCheckerImage(t *testing.T) {
	url := os.Getenv("FLYERBASE_CHECK_EXEC_URL")
	if url == "" {
		t.Skip("FLYERBASE_CHECK_EXEC_URL names no running checker image (hack/checker-image-smoke.sh)")
	}
	ctx := context.Background()
	for _, pull := range []string{rightDouble, fakeDouble, wrongDouble} {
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

// outcome is what a check found: each gate's result, then the hidden
// tests'.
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
	return append(out, fmt.Sprintf("passed: %t", r.Verdict.Passed))
}
