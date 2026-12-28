package deskcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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
	if r.inBackground {
		if labelIn(r.dir) == "" {
			return nil, fmt.Errorf("%s was taken away, and so this is over", r.dir)
		}
		// When somebody has just logged in, there may be no network yet.
		if err := r.answers(); err != nil {
			return nil, err
		}
	}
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
	if err := r.holds(); err != nil {
		return nil, err
	}
	unlock = func() {
		if r.awake != nil {
			r.awake()
		}
		r.guard.ends()
		r.letsGo()
	}
	isHere := func() error { return r.notes(func(s *runState) { s.PID = os.Getpid() }) }
	for _, step := range []func() error{isHere, r.readPieces, r.linkSelf, r.guards, r.ready, r.cloneOnce, r.pushes} {
		if err := step(); err != nil {
			if r.soon.Err() == nil {
				err = r.ends(err)
			}
			unlock()
			return nil, err
		}
	}
	// With nobody at the keyboard a machine soon goes to sleep, and gets no work then.
	if r.d.awake != nil {
		r.awake = r.d.awake()
	}
	if r.awake != nil {
		r.says("This machine doesn't go to sleep by itself while this runs, as long as it is plugged in.")
	}
	return unlock, nil
}

// holds makes sure that nobody else works in the directory or with the sign-in, until
// letsGo.
func (r *runner) holds() error {
	here := "another flyerbase desk run is at work in " + r.dir
	if signalsOthers {
		here += ", and this stops it: " + stopCommand(r.dir)
	}
	for _, f := range []struct{ path, taken string }{
		{filepath.Join(r.dir, runMark), here},
		{strings.TrimSuffix(r.config, filepath.Ext(r.config)) + ".run", "another flyerbase desk run works with this sign-in already (" + r.config + "): each one needs its own, for another client"},
	} {
		l, err := lockFile(f.path)
		if err != nil {
			r.letsGo()
			if errors.Is(err, errTaken) {
				err = errors.New(f.taken)
			}
			return err
		}
		r.locks = append(r.locks, l)
	}
	return nil
}

func (r *runner) letsGo() {
	for _, l := range r.locks {
		_ = l.Close()
	}
	r.locks = nil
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
	self, err := r.d.self()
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
		return "", fmt.Errorf("git %s: %w: %s", what, err, printable(strings.Join(strings.Fields(said.String()), " "), false))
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
	gits := [][]string{
		{"clone", "--quiet", "--no-checkout", "--", r.mirror(), to},
		{"-C", to, "remote", "set-url", "origin", r.repo},
	}
	without := r.agent.knows.without()
	if len(without) > 0 {
		gits = append(gits,
			[]string{"-C", to, "config", "core.sparseCheckout", "true"},
			[]string{"-C", to, "config", "core.sparseCheckoutCone", "false"})
	}
	for _, args := range gits {
		if _, err := r.git(r.now, gitTime, args...); err != nil {
			return "", err
		}
	}
	if len(without) > 0 {
		// Git says of these files that they are there and unchanged.
		if err := leavesOut(to, without); err != nil {
			return "", err
		}
	}
	_, err := r.git(r.now, gitTime, "-C", to, "checkout", "--quiet", "--detach", "refs/remotes/origin/"+branch)
	return branch, err
}

// leavesOut has git not check out what is at the top of a clone under these names.
func leavesOut(clone string, names []string) error {
	info := filepath.Join(clone, ".git", "info")
	if err := os.MkdirAll(info, 0o700); err != nil {
		return err
	}
	all := "/*\n"
	for _, name := range names {
		all += "!/" + name + "\n"
	}
	return os.WriteFile(filepath.Join(info, "sparse-checkout"), []byte(all), 0o600)
}

// pushes leaves changes out of the work that this machine takes if an agent couldn't bring
// one to the problem's repository from here, which would only show once it has made one. A
// person who names the kinds of work knows better, as when their agents push to a fork.
func (r *runner) pushes() error {
	if len(r.only) > 0 {
		return nil
	}
	allButChanges := []string{desk.WorkJudge, desk.WorkAttack, desk.WorkSplit, desk.WorkRead, desk.WorkTests, desk.WorkIdea}
	if why := r.agent.knows.noChanges(); why != "" {
		r.says("This takes no changes to make: %s makes none so far, since %s.", r.agent.name, why)
		r.only = allButChanges
		return nil
	}
	what, other, err := "push to", "If git gets there some other way, such as over ssh, say how with -repo. If agents push to a fork", r.triesToPush()
	if err == nil && onGitHub(r.repo) {
		what, other, err = "open a pull request on", "If agents do that some other way than with gh", r.signedIn()
	}
	if err == nil || r.soon.Err() != nil {
		return r.soon.Err()
	}
	r.says("This takes no changes to make, since no agent could %s %s from here: %s. Once one can, start this again. %s, name the kinds of work that they take with -only.",
		what, printable(r.repo, false), inShort(err.Error()), other)
	r.only = allButChanges
	return nil
}

// triesToPush does all of a push but that. An error is why it wouldn't work, if the
// repository can be reached at all.
func (r *runner) triesToPush() error {
	_, err := r.git(r.soon, gitTime, "-C", r.mirror(), "push", "--quiet", "--dry-run", "--no-verify", "origin", "HEAD:refs/heads/flyerbase-desk-run")
	if err == nil {
		return nil
	}
	if _, away := r.git(r.soon, gitTime, "-C", r.mirror(), "ls-remote", "--quiet", "origin", "HEAD"); away != nil {
		return nil // which says nothing about later
	}
	return err
}

// gitHub is where agents open their pull requests with gh.
const gitHub = "github.com"

// onGitHub says whether a repository with this address is there, for git over https or ssh.
func onGitHub(repo string) bool {
	if u, err := url.Parse(repo); err == nil && u.Host != "" {
		return strings.EqualFold(u.Hostname(), gitHub)
	}
	host, _, short := strings.Cut(repo, ":") // git@github.com:acme/app.git
	return short && strings.EqualFold(host[strings.LastIndex(host, "@")+1:], gitHub)
}

// signedIn returns an error if nobody is signed in to GitHub with gh here, or there is no
// gh. The token that it prints goes nowhere. It may have to renew that first, and could lose
// it if it were ended in the middle (https://cli.github.com/manual/gh_auth_token). So if it
// takes long, it goes on alone.
func (r *runner) signedIn() error {
	cmd := exec.Command("gh", "auth", "token", "--hostname", gitHub)
	var said bytes.Buffer
	cmd.Stderr = &said
	apart(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	ctx, cancel := context.WithCancel(r.soon)
	defer cancel()
	late := make(chan struct{})
	go func() {
		defer close(late)
		_ = r.d.sleep(ctx, time.Minute)
	}()
	select {
	case err := <-ended:
		if err != nil {
			return fmt.Errorf("gh auth token: %w: %s", err, strings.Join(strings.Fields(said.String()), " "))
		}
	case <-late:
	}
	return nil
}

// staysAwake keeps a Mac from going to sleep by itself while this program runs and it is
// plugged in, until what it returns is called. Elsewhere it returns nil.
func staysAwake() (end func()) {
	cmd := exec.Command("caffeinate", "-s", "-w", strconv.Itoa(os.Getpid())) //nolint:gosec // which every Mac has
	if cmd.Start() != nil {
		return nil
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}
