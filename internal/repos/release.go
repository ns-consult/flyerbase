package repos

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Releases. Tools' changes collect on the branch beta, and main has what is released.
//
//	main:  A ------- R1 ------- R2 --- U
//	        \       /          /
//	beta:    B --- C --- D ---E
//
// A release is a commit on main with exactly the files that beta had: what somebody tried
// is what goes out. Its last lines name the commit that it has the files of. To put an
// earlier version back (U, with the files of R1) is a commit like that too, so main's
// history only ever grows, and beta goes on with everything that it has.

const (
	sourceKey = "Flyerbase-Source"
	byKey     = "Flyerbase-By"
	taskKey   = "Flyerbase-Task"
	// maxReleases is how many releases Released gives, the newest first.
	maxReleases = 30
	maxWaiting  = 100
)

// Release is one version that was released.
type Release struct {
	// Commit is its commit on main, and Source the one whose files it has: on beta, or the
	// earlier release that it put back, in which case Back has that one's Commit.
	Commit string    `json:"commit"`
	Source string    `json:"source"`
	Back   string    `json:"back,omitempty"`
	At     time.Time `json:"at"`
	// By is who released it, as they were named then.
	By string `json:"by,omitempty"`
}

// Landed is a change on beta.
type Landed struct {
	Commit string    `json:"commit"`
	Title  string    `json:"title"`
	Task   string    `json:"task,omitempty"`
	Author string    `json:"author"`
	At     time.Time `json:"at"`
}

// Released is where a project stands.
type Released struct {
	// Beta is the newest commit on beta, or "" for a project without one, and Main that
	// of what is released.
	Beta string `json:"beta,omitempty"`
	Main string `json:"main,omitempty"`
	// Same says that both have the same files.
	Same bool `json:"same"`
	// Waiting are the changes on beta that the newest release doesn't have, the newest
	// first.
	Waiting []Landed `json:"waiting"`
	// Releases are the newest ones first, the last of them what there was before the first.
	Releases []Release `json:"releases"`
}

// StartBeta has the project's changes collect on a branch of their own from now on. What
// it has so far counts as released. It changes nothing where that is so already.
func (s *Store) StartBeta(ctx context.Context, project string) error {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return err
	}
	defer unlock()
	main, beta, err := refs(ctx, dir)
	if err != nil || beta != "" {
		return err
	}
	if main == "" {
		return fmt.Errorf("%w: the project has no version yet", ErrBad)
	}
	_, err = git(ctx, dir, nil, "update-ref", betaRef, main, strings.Repeat("0", 40))
	return err
}

// Released says what is on beta and what was released.
func (s *Store) Released(ctx context.Context, project string) (*Released, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return released(ctx, dir)
}

func released(ctx context.Context, dir string) (*Released, error) {
	out := &Released{Waiting: []Landed{}, Releases: []Release{}}
	var err error
	if out.Main, out.Beta, err = refs(ctx, dir); err != nil || out.Main == "" {
		return out, err
	}
	if out.Releases, err = releases(ctx, dir, out.Main); err != nil || out.Beta == "" {
		return out, err
	}
	if out.Same, err = sameFiles(ctx, dir, out.Main, out.Beta); err != nil {
		return nil, err
	}
	log, err := git(ctx, dir, nil, "log", "-z", "--max-count="+strconv.Itoa(maxWaiting), "--format=%H%x1f%ct%x1f%an%x1f%s%x1f%(trailers:key="+taskKey+",valueonly,separator=)", out.Beta, "^"+out.Releases[0].Source)
	if err != nil {
		return nil, err
	}
	for l := range strings.SplitSeq(string(log), "\x00") {
		if f := strings.Split(strings.TrimSpace(l), "\x1f"); len(f) == 5 {
			out.Waiting = append(out.Waiting, Landed{Commit: f[0], At: unix(f[1]), Author: f[2], Title: f[3], Task: strings.TrimSpace(f[4])})
		}
	}
	return out, nil
}

func unix(s string) time.Time {
	n, _ := strconv.ParseInt(s, 10, 64)
	return time.Unix(n, 0).UTC()
}

func sameFiles(ctx context.Context, dir, a, b string) (bool, error) {
	out, err := git(ctx, dir, nil, "rev-parse", a+"^{tree}", b+"^{tree}")
	x, y, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return x == y, err
}

// releases reads main's history, down to the commit before the first release.
func releases(ctx context.Context, dir, main string) ([]Release, error) {
	log, err := git(ctx, dir, nil, "log", "-z", "--first-parent", "--max-count="+strconv.Itoa(maxReleases),
		"--format=%H%x1f%ct%x1f%(trailers:key="+sourceKey+",valueonly,separator=)%x1f%(trailers:key="+byKey+",valueonly,separator=)", main)
	if err != nil {
		return nil, err
	}
	all := []Release{}
	for l := range strings.SplitSeq(string(log), "\x00") {
		f := strings.Split(strings.TrimSpace(l), "\x1f")
		if len(f) != 4 {
			continue
		}
		r := Release{Commit: f[0], Source: cmp.Or(strings.TrimSpace(f[2]), f[0]), At: unix(f[1]), By: strings.TrimSpace(f[3])}
		if from, back, ok := strings.Cut(r.Source, " "); ok {
			r.Source, r.Back = from, back
		}
		if all = append(all, r); r.Source == r.Commit {
			break // from before releases, when each change went out by itself
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no history of %s", main)
	}
	return all, nil
}

// FilesAt are the files of a version of the project: its newest one on beta, or one that
// was released.
func (s *Store) FilesAt(ctx context.Context, project, commit string) (map[string][]byte, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, _, err := source(ctx, dir, commit); err != nil {
		return nil, err
	}
	return read(ctx, dir, commit)
}

// source says which commit on beta a version has the files of, and which release that is,
// if it is one.
func source(ctx context.Context, dir, commit string) (from, back string, err error) {
	if !commitName.MatchString(commit) {
		return "", "", fmt.Errorf("%w: a commit has 40 hex digits", ErrBad)
	}
	now, err := released(ctx, dir)
	if err != nil {
		return "", "", err
	}
	if commit == now.Beta {
		return commit, "", nil
	}
	for _, r := range now.Releases {
		if r.Commit == commit {
			return r.Source, r.Commit, nil
		}
	}
	return "", "", fmt.Errorf("%w: %.12s is neither what is on beta now nor one of the last releases", ErrMoved, commit)
}

// Release records that a version is what is released from now on: beta's newest commit, or
// an earlier release. on is the release before it, so that of two at once the later one
// fails. The same call again gives the same release.
func (s *Store) Release(ctx context.Context, project, on, commit, by string) (*Release, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	main, beta, err := refs(ctx, dir)
	if err != nil {
		return nil, err
	}
	if beta == "" {
		return nil, fmt.Errorf("%w: the project has no beta", ErrBad)
	}
	from, back, err := source(ctx, dir, commit)
	if err != nil {
		return nil, err
	}
	all, err := releases(ctx, dir, main)
	if err != nil {
		return nil, err
	}
	if all[0].Source == from { // or it is released, and the answer was lost
		return &all[0], nil
	}
	if main != on {
		return nil, ErrMoved
	}
	message, trailer := "Release", from
	if back != "" {
		message, trailer = "Put an earlier release back", from+" "+back
	}
	message += "\n\n" + sourceKey + ": " + trailer
	if by = strings.Join(strings.Fields(by), " "); by != "" {
		message += "\n" + byKey + ": " + by
	}
	args := []string{"-c", "user.name=Flyerbase", "-c", "user.email=noreply@flyerbase.invalid", "commit-tree", "-m", message, "-p", main}
	if back == "" {
		args = append(args, "-p", from)
	}
	out, err := git(ctx, dir, nil, append(args, commit+"^{tree}")...)
	if err != nil {
		return nil, err
	}
	if _, err := git(ctx, dir, nil, "update-ref", mainRef, strings.TrimSpace(string(out)), main); err != nil {
		return nil, err
	}
	if all, err = releases(ctx, dir, strings.TrimSpace(string(out))); err != nil {
		return nil, err
	}
	return &all[0], nil
}

// Has says which of these commits a version has the changes of.
func (s *Store) Has(ctx context.Context, project, source string, commits []string) (map[string]bool, error) {
	dir, unlock, err := s.lock(project)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !commitName.MatchString(source) {
		return nil, fmt.Errorf("%w: a commit has 40 hex digits", ErrBad)
	}
	out := map[string]bool{}
	if len(commits) == 0 {
		return out, nil
	}
	list, err := git(ctx, dir, nil, "rev-list", source)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for c := range strings.Lines(string(list)) {
		in[strings.TrimSpace(c)] = true
	}
	for _, c := range commits {
		out[c] = in[c]
	}
	return out, nil
}
