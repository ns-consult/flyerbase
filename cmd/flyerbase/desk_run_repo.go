package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// errTaken is returned when another program already works in a directory or with a
// sign-in.
var errTaken = errors.New("taken")

// runMark is a file in the directory of a run that names its problem.
const runMark = ".flyerbase-run"

// setUp finds the problem and readies the directory, after making sure that nobody else
// works in there or with this sign-in.
func (r *runner) setUp(problemID, repo string) (unlock func(), err error) {
	if r.problem, err = r.find(problemID); err != nil {
		return nil, err
	}
	if r.repo = repo; repo == "" {
		// Git can do more with an address than fetch from it, and this one is what the
		// problem's owner wrote.
		if _, err := secureURL("", r.problem.Repository); err != nil {
			return nil, fmt.Errorf("problem %s names no repository that this could clone by itself (%q): say where it is with -repo", problemID, printable(r.problem.Repository, false))
		}
		r.repo = r.problem.Repository
	}
	if err := r.ownDir(); err != nil {
		return nil, err
	}
	unlock = func() {
		r.guard.ends()
		for _, l := range r.locks {
			_ = l.Close()
		}
	}
	for _, f := range []struct{ path, taken string }{
		{filepath.Join(r.dir, runMark), "another flyerbase desk run is at work in " + r.dir},
		{strings.TrimSuffix(r.config, filepath.Ext(r.config)) + ".run", "another flyerbase desk run works with this sign-in already (" + r.config + "): each one needs its own, for another client"},
	} {
		l, err := lockFile(f.path)
		if err != nil {
			unlock()
			if errors.Is(err, errTaken) {
				err = errors.New(f.taken)
			}
			return nil, err
		}
		r.locks = append(r.locks, l)
	}
	for _, step := range []func() error{r.readPieces, r.linkSelf, r.guards, r.ready, r.cloneOnce} {
		if err := step(); err != nil {
			unlock()
			return nil, err
		}
	}
	return unlock, nil
}

// find is the problem, if the agent may work on it.
func (r *runner) find(problemID string) (desk.ProblemInfo, error) {
	out, err := r.d.problemsOn(r.soon, r.config)
	if err != nil {
		return desk.ProblemInfo{}, err
	}
	i := slices.IndexFunc(out.Problems, func(p desk.ProblemInfo) bool { return p.ID == problemID })
	switch {
	case i < 0:
		return desk.ProblemInfo{}, fmt.Errorf("there is no problem %s on this desk that you can see", problemID)
	case !out.Problems[i].Works:
		return desk.ProblemInfo{}, fmt.Errorf("you may not take work on problem %s: its owner adds the people who do", problemID)
	}
	return out.Problems[i], nil
}

// problemsOn are those on the desk that the agent sees which is signed in here.
func (d *deskCLI) problemsOn(ctx context.Context, config string) (out desk.ProblemsOut, err error) {
	ctx, cancel := context.WithTimeout(ctx, callTime)
	defer cancel()
	err = d.callDesk(ctx, config, "", desk.ToolProblems, struct{}{}, &out)
	return out, err
}

// ownDir takes a directory that is new or empty, or that an earlier run on this problem
// made.
func (r *runner) ownDir() error {
	mark := filepath.Join(r.dir, runMark)
	b, err := os.ReadFile(mark)
	switch at := strings.TrimSpace(string(b)); {
	case err == nil && at != r.problem.ID:
		return fmt.Errorf("%s is for work on problem %s: name another directory with -dir", r.dir, printable(at, false))
	case errors.Is(err, fs.ErrNotExist):
		if emptyDir(r.dir) != nil {
			return fmt.Errorf("-dir %s: want a directory that is new or empty, or that flyerbase desk run made", r.dir)
		}
	case err != nil:
		return err
	}
	if err := os.MkdirAll(r.pieces(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(mark, []byte(r.problem.ID+"\n"), 0o600)
}

// linkSelf has the agents find this very program when they run flyerbase.
func (r *runner) linkSelf() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	r.path = filepath.Join(r.dir, "bin")
	if err := os.MkdirAll(r.path, 0o700); err != nil {
		return err
	}
	r.self = filepath.Join(r.path, "flyerbase")
	if runtime.GOOS == "windows" {
		r.self += ".exe"
	}
	if err := os.Remove(r.self); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(self, r.self); err != nil {
		r.path, r.self = filepath.Dir(self), self // where links need rights that few have
	}
	return nil
}

const (
	// cloneTime is how long it may take to get all of a repository, and gitTime what is
	// new in it, or anything else that git does here.
	cloneTime = 30 * time.Minute
	gitTime   = 5 * time.Minute
)

// git runs git, which asks nobody for a password, for up to limit and until ctx ends.
func (r *runner) git(ctx context.Context, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // git, with arguments from here
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil {
		what := args[0]
		if what == "-C" {
			what = args[2]
		}
		return "", fmt.Errorf("git %s: %w: %s", what, err, printable(strings.TrimSpace(said.String()), false))
	}
	return strings.TrimSpace(out.String()), nil
}

// mirror is where all of the problem's repository is, from which each agent gets a clone
// of its own.
func (r *runner) mirror() string { return filepath.Join(r.dir, "repo.git") }

// cloneOnce gets all of the repository, unless an earlier run did.
func (r *runner) cloneOnce() error {
	if _, err := os.Stat(r.mirror()); errors.Is(err, fs.ErrNotExist) {
		r.says("Cloning %s.", printable(r.repo, false))
		half := r.mirror() + ".new"
		if err := os.RemoveAll(half); err != nil {
			return err
		}
		if _, err := r.git(r.soon, cloneTime, "clone", "--quiet", "--bare", "--", r.repo, half); err != nil {
			return fmt.Errorf("%w\nIf you get at this repository some other way, such as over ssh, say how with -repo", err)
		}
		if err := os.Rename(half, r.mirror()); err != nil {
			return err
		}
	}
	if _, err := r.git(r.soon, gitTime, "-C", r.mirror(), "remote", "set-url", "origin", r.repo); err != nil {
		return err
	}
	var err error
	r.branch, err = r.git(r.soon, gitTime, "-C", r.mirror(), "symbolic-ref", "--short", "HEAD")
	return err
}

// checkout makes a clone for one piece of work, at the newest commit of the branch, or of
// the main one while the repository doesn't have that. It returns which one it was.
func (r *runner) checkout(to, branch string) (string, error) {
	if _, err := r.git(r.now, gitTime, "-C", r.mirror(), "fetch", "--quiet", "--prune", "origin", "+refs/heads/*:refs/heads/*"); err != nil {
		if r.now.Err() != nil {
			return "", err
		}
		r.says("The agent starts from what is here already: %s", err)
	}
	if branch != "" {
		if _, err := r.git(r.now, gitTime, "-C", r.mirror(), "rev-parse", "--quiet", "--verify", "refs/heads/"+branch); err != nil {
			branch = ""
		}
	}
	branch = cmpOr(branch, r.branch)
	for _, args := range [][]string{
		{"clone", "--quiet", "--no-checkout", "--", r.mirror(), to},
		{"-C", to, "remote", "set-url", "origin", r.repo},
		{"-C", to, "checkout", "--quiet", "--detach", "refs/remotes/origin/" + branch},
	} {
		if _, err := r.git(r.now, gitTime, args...); err != nil {
			return "", err
		}
	}
	return branch, nil
}
