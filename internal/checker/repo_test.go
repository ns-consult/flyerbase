package checker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestPullRequest(t *testing.T) {
	r := &Repo{URL: repoURL + "/"}
	for patch, want := range map[string]int{
		repoURL + "/pull/7":                       7,
		repoURL + "/pull/12/":                     12,
		"https://GitHub.com/Acme/Calc/pull/3":     3,
		repoURL + "/pull/0":                       0,
		repoURL + "/pull/07":                      0,
		repoURL + "/pull/-1":                      0,
		repoURL + "/pull/7/files":                 0,
		repoURL + "/pull/":                        0,
		repoURL + "/pulls/7":                      0,
		repoURL + "x/pull/7":                      0,
		"https://github.com/acme/other/pull/7":    0,
		"http://github.com/acme/calc/pull/7":      0,
		"https://github.com/acme/calc/pull/7?x=1": 0,
		"0123456789abcdef":                        0,
	} {
		n, err := r.PullRequest(patch)
		if n != want || (want == 0) != (err != nil) {
			t.Errorf("%s: %d, %v; want %d", patch, n, err, want)
		}
		if err != nil && !strings.Contains(err.Error(), "isn't a pull request on "+repoURL) {
			t.Errorf("%s: %v", patch, err)
		}
	}
}

// Fetch brings the branch and the pull request's head into the mirror,
// and a pull request that moved on brings its new head.
func TestFetch(t *testing.T) {
	remote := newRemote(t, map[int]string{1: rightDouble})
	r := &Repo{URL: repoURL, Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
	ctx := context.Background()
	base, head, err := r.Fetch(ctx, 1)
	if err != nil || base != git(t, remote, "rev-parse", "main") || head != git(t, remote, "rev-parse", "refs/pull/1/head") {
		t.Fatalf("base %s head %s: %v", base, head, err)
	}
	moved := pullRequest(t, remote, 1, otherRight)
	if _, head, err = r.Fetch(ctx, 1); err != nil || head != moved {
		t.Fatalf("head %s, want %s: %v", head, moved, err)
	}
	if _, _, err := r.Fetch(ctx, 2); !errors.Is(err, ErrNoPullRequest) {
		t.Fatalf("pull request 2: %v", err)
	}
	r.Branch = "release"
	if _, _, err := r.Fetch(ctx, 1); err == nil || errors.Is(err, ErrNoPullRequest) {
		t.Fatalf("a branch the remote doesn't have: %v", err)
	}
	if _, _, err := (&Repo{URL: repoURL, Remote: remote}).Fetch(ctx, 1); err == nil {
		t.Fatal("a repository with no mirror")
	}
	// An empty directory becomes the mirror.
	empty := &Repo{URL: repoURL, Remote: remote, Dir: t.TempDir()}
	if _, head, err := empty.Fetch(ctx, 1); err != nil || head != moved {
		t.Fatalf("an empty mirror directory: head %s, %v", head, err)
	}
}
