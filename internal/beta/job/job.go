// Package job keeps the branch that a problem's verified work collects on, and the
// request that releases it (issue #669, ADR-0023). It runs in the repository, over
// and over, and each run takes whatever steps the last one's results allow:
//
//   - It asks the problem's desk what passed, and puts that on top of a commit of the
//     main branch that the CI passed on. A change that doesn't merge with those before
//     it is left out.
//   - The CI tests exactly that, on a branch of its own. If it fails twice, the job
//     finds the change that breaks it and leaves that out too.
//   - What passed goes on the problem's branch. Its newest commit says what is on it,
//     and what was left out and why. The checker reads that and tells the board.
//   - A pull request into the main branch has what the CI passed on. A person merges
//     it, all of it or without some of its changes. Or, if it is told to (Job.Releases),
//     the job itself takes to the main branch what the problem's owner approves on the
//     desk (issue #672).
//
// It keeps nothing between two runs: the branch says what is on it, and the CI what
// it found of each commit, which has the same id whenever it is made again.
//
// Agents wrote what it puts together. It runs none of that, and checks none out.
package job

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Job keeps the branch of one problem.
type Job struct {
	// Problem is the problem, and Changes asks its desk what passed on it and isn't
	// on the main branch yet.
	Problem string
	Changes func(ctx context.Context) (desk.Changes, error)
	// Diff reads a change that came to the desk without a pull request.
	Diff func(ctx context.Context, handin string) (beta.Diff, error)

	// Repository is the repository on GitHub, owner/name. Dir is a clone of it with
	// its whole history, and Remote what git calls GitHub there.
	Repository, Dir, Remote string
	// Main is the repository's main branch, and CI the file of the workflow that tests
	// its commits and those of pull requests. Candidates is the file of the one that the
	// job starts for what it puts together, on workflow_dispatch: CI, unless it is set.
	Main, CI, Candidates string
	// API and Token are for GitHub's API.
	API, Token string

	// Page is the problem's release page, if its desk has one.
	Page string
	// Every is how old the branch's last build may get while the main branch moves
	// on and nothing else is new.
	Every time.Duration
	// Newest builds the branch on the newest commit of the main branch that the CI passed
	// on, also when that isn't due and when the CI is still on an older one: a person asks
	// for that once, such as when what the CI fails on is mended on the main branch.
	Newest bool
	// Say gets each thing that a run did or waits for, in a sentence.
	Say func(line string)
	// Now is the clock.
	Now func() time.Time
	// Settle is how long to wait for GitHub to list a run that was just started.
	Settle time.Duration
	// Seen is what GitHub said to the runs of this job before, if there are more of them.
	Seen *Answers
	// Releases has the job take what the problem's owner approves on the desk to the
	// main branch, in place of a request that a person merges. Remote has to let it push
	// there.
	Releases bool
	// Dry has a run say what it would do. It pushes nothing and changes nothing on
	// GitHub.
	Dry bool
}

// Names of the job's own branches, next to the problem's.
func nextOf(branch string) string    { return branch + problems.NextSuffix }
func releaseOf(branch string) string { return branch + problems.ReleaseSuffix }

// How long the job waits at least before it runs again, and for each call that the last
// run took: the token of a repository's workflows has 1,000 calls an hour, for all of
// them together. Those that found nothing new don't count (Answers), so while the CI is at
// something the job looks often: what is finished waits for the next look.
const (
	soon    = 30 * time.Second
	perCall = 12 * time.Second
)

// How long the job stays awake for an agent to read a change that passed, and for what
// comes of an objection to one. After that it takes a person.
const (
	unread    = time.Hour
	unsettled = 4 * time.Hour
)

// transport is the job's own way to GitHub. The one that http.DefaultTransport holds is
// everybody's: whoever closes its idle connections, as a closing httptest.Server does, can
// end a request here.
var transport = http.DefaultTransport.(*http.Transport).Clone()

// Run takes the next steps for the problem's branch and its release request, as far as
// it gets now: the CI can take longer than a run should. If there is more to do soon,
// such as when the CI is through or the checker has its verdict on a hand-in, again is
// how long to wait before the next run, and else it is 0. Nothing but that would wake it:
// GitHub tells no workflow that a run is through which another one's token started, and
// knows nothing of the desk.
func (j Job) Run(ctx context.Context) (again time.Duration, err error) {
	if j.Dry {
		j.Settle = 0
		j.say("This is a dry run: it says what it would do, and does none of it.")
	}
	ch, err := j.Changes(ctx)
	if err != nil {
		return 0, fmt.Errorf("the desk: %w", err)
	}
	switch home := "https://github.com/" + j.Repository; {
	case !strings.EqualFold(strings.TrimSuffix(strings.TrimSuffix(ch.Repository, "/"), ".git"), home):
		return 0, fmt.Errorf("problem %s is about %s, not %s", j.Problem, firstOf(ch.Repository, "no repository"), home)
	case ch.Branch == "" || ch.Branch == j.Main:
		j.say("Problem %s names no branch for its finished work, so there is none to keep.", j.Problem)
		return 0, nil
	}
	if err := problems.CheckBranch(ch.Branch); err != nil {
		return 0, err
	}
	k := keeper{Job: j, ch: ch, builder: builder{main: j.Main, branch: ch.Branch, releases: j.Releases, held: map[string]string{}, repo: repo{run: j.exec, remote: j.Remote}},
		gh:    github{api: j.API, token: j.Token, name: j.Repository, ci: j.CI, candidates: firstOf(j.Candidates, j.CI), dry: j.Dry, http: &http.Client{Timeout: time.Minute, Transport: transport}, calls: new(int), seen: j.Seen},
		heads: map[string]string{}, listed: map[string]entry{}, about: map[string]desk.Change{}, writers: map[string]bool{}}
	j.Seen.turn()
	errs, err := k.look(ctx)
	if err != nil {
		return 0, err
	}
	out := k.offer
	if j.Releases {
		out = k.release
	}
	// What failed in one of these doesn't stop the next one.
	err = errors.Join(append(errs, k.finish(ctx), k.keep(ctx), out(ctx), k.mark(ctx))...)
	for _, what := range k.awaits() {
		k.say("%s. The next run goes on from there.", what)
		k.wake = true
	}
	if k.wake && !k.Dry {
		again = max(soon, time.Duration(*k.gh.calls)*perCall)
	}
	return again, err
}

func (j Job) say(format string, args ...any) {
	if j.Say != nil {
		j.Say(fmt.Sprintf(format, args...))
	}
}

func (j Job) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// exec runs git in the clone, with hooks off.
func (j Job) exec(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.quotepath=off", "-C", j.Dir}, args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if says := strings.TrimSpace(stderr.String()); says != "" {
			err = fmt.Errorf("git %s: %w: %s", args[0], err, says)
		} else {
			err = fmt.Errorf("git %s: %w", args[0], err)
		}
	}
	return out, err
}

// keeper is one run of a job.
type keeper struct {
	Job
	builder
	gh github
	ch desk.Changes
	// heads are the newest commits of the branches that a run looks at, and "" for
	// one that the repository doesn't have.
	heads map[string]string
	tip   tip
	// below are the commits of the main branch that the problem's branch never goes
	// back behind: the one it is built on, and that of the last release, whose changes
	// aren't on the desk's list any more.
	below []string
	// newest is the newest commit of the main branch that the CI passed on and that
	// the problem's can be built on, or "".
	newest string
	// listed are the hand-ins that passed and aren't on the main branch, by their
	// ids, in the order that order has them. about is what the desk says of each.
	listed map[string]entry
	order  []string
	about  map[string]desk.Change
	// writers are the people that GitHub was asked about, and whether each may push to
	// the repository.
	writers map[string]bool
	// wake says that another run has to follow soon: the CI or the desk is at something
	// that the next steps wait for, or this one changed what they go by.
	wake bool
}

// awaits says what the desk's checker and its agents are at that can put a change on the
// list that this run went by, or take one off.
func (k *keeper) awaits() []string {
	var what []string
	switch n := k.ch.Checking; {
	case n == 1:
		what = append(what, "A hand-in waits for the checker's verdict")
	case n > 1:
		what = append(what, fmt.Sprintf("%d hand-ins wait for the checker's verdict", n))
	}
	var fresh, disputed []string
	for _, c := range k.ch.Changes {
		if k.ch.GetsRead && len(c.Readings) == 0 && k.now().Sub(c.PassedAt) < unread {
			fresh = append(fresh, c.Task)
		}
		if slices.ContainsFunc(c.Readings, func(r desk.Reading) bool { return open(r) && k.now().Sub(r.At) < unsettled }) {
			disputed = append(disputed, c.Task)
		}
	}
	if len(fresh) > 0 {
		what = append(what, "No agent has read what passed for "+some(fresh)+" yet")
	}
	if len(disputed) > 0 {
		what = append(what, "An agent's test against what passed for "+some(disputed)+" isn't settled yet")
	}
	return what
}

// open says that the desk can still turn a change down for what an agent found that read
// it: the checker hasn't tried the agent's test on it yet, or the change fails that and
// no other agent disagrees with it.
func open(r desk.Reading) bool {
	return r.Test != nil && r.Test.Result != desk.TestsShowNothing && (r.Test.Opinion == nil || r.Test.Opinion.Agrees)
}

// ref is where the clone keeps a branch.
func ref(branch string) string { return "refs/flyerbase/heads/" + branch }

// look fetches what the repository has, and reads it. It also returns what is wrong
// with changes that nobody can put on the branch, which the others don't wait for.
func (k *keeper) look(ctx context.Context) ([]error, error) {
	branches := []string{k.main, k.branch, nextOf(k.branch), releaseOf(k.branch)}
	args := []string{"ls-remote", k.remote}
	for _, b := range branches {
		args = append(args, "refs/heads/"+b)
	}
	out, err := k.git(ctx, args...)
	if err != nil {
		return nil, err
	}
	var fetch []string
	for l := range strings.Lines(out) {
		id, name, _ := strings.Cut(strings.TrimSpace(l), "\t")
		name = strings.TrimPrefix(name, "refs/heads/")
		k.heads[name] = id
		fetch = append(fetch, "+refs/heads/"+name+":"+ref(name))
	}
	if k.heads[k.main] == "" {
		return nil, fmt.Errorf("the repository has no branch %s", k.main)
	}
	if err := k.fetch(ctx, fetch...); err != nil {
		return nil, err
	}
	k.run = remember(k.run)
	if k.tip, err = k.builder.tip(ctx, k.Problem, k.heads[k.branch]); err != nil {
		return nil, err
	}
	if s := k.tip.state; s != nil && k.Releases {
		for _, c := range s.Changes { // until this run knows better
			k.held[c.Handin] = c.Held
		}
	}
	var commits []string
	for _, c := range k.ch.Changes {
		if (beta.Work{Base: c.Base, Head: c.Head}).Check() == nil {
			commits = append(commits, c.Base)
			if !strings.HasPrefix(c.Pull, beta.OnBoard) { // whose commit only the checker has
				commits = append(commits, c.Head)
			}
		}
	}
	var below []string
	if s := k.tip.state; s != nil {
		below = append(below, s.Into)
	}
	if last := k.ch.Last; last != nil {
		below = append(below, last.Commit)
	}
	gone := k.bring(ctx, append(commits, below...)...)
	for _, c := range below {
		if err := gone[c]; err != nil {
			return nil, err
		}
		if ok, err := k.under(ctx, c, ref(k.main)); err != nil {
			return nil, err
		} else if ok { // or else someone forced the main branch back
			k.below = append(k.below, c)
		}
	}
	var errs []error
	for _, c := range k.ch.Changes {
		e, err := k.entry(ctx, c, gone)
		switch {
		case err == nil:
			k.listed[c.Handin], k.about[c.Handin] = e, c
			k.order = append(k.order, c.Handin)
			if c.Approved == nil {
				delete(k.held, c.Handin)
			}
		case ctx.Err() != nil || k.tip.state != nil && slices.ContainsFunc(k.tip.state.Changes, func(on beta.Change) bool { return on.Handin == c.Handin }):
			// It would come off the branch as if it didn't count any more.
			return nil, fmt.Errorf("the change for %s: %w", c.Task, err)
		default:
			errs = append(errs, fmt.Errorf("the change for %s stays off for now: %w", c.Task, err))
		}
	}
	return errs, nil
}

// remember asks git only once what some commits have and what they make together,
// which doesn't change while a run is at work.
func remember(git problems.Git) problems.Git {
	type answer struct {
		out []byte
		err error
	}
	had := map[string]answer{}
	return func(ctx context.Context, env []string, args ...string) ([]byte, error) {
		if !slices.Contains([]string{"commit-tree", "diff-tree", "log", "merge-base", "merge-tree"}, args[0]) {
			return git(ctx, env, args...)
		}
		asks := strings.Join(slices.Concat(env, args), "\x00")
		a, ok := had[asks]
		if !ok {
			a.out, a.err = git(ctx, env, args...)
			var exit *exec.ExitError
			if a.err == nil || errors.As(a.err, &exit) && exit.ExitCode() == 1 {
				had[asks] = a
			}
		}
		return a.out, a.err
	}
}

func (r repo) fetch(ctx context.Context, refs ...string) error {
	_, err := r.git(ctx, append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", r.remote}, refs...)...)
	return err
}

// bring makes sure that the clone has these commits, which a branch or a pull request
// may have lost since, and says of each that it can't get why.
func (r repo) bring(ctx context.Context, commits ...string) map[string]error {
	if len(commits) == 0 {
		return nil
	}
	has, err := r.git(ctx, append([]string{"rev-list", "--no-walk", "--ignore-missing"}, commits...)...)
	if err != nil {
		has = ""
	}
	missing := slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(commits))), func(c string) bool { return strings.Contains(has, c) })
	if len(missing) == 0 || r.fetch(ctx, missing...) == nil {
		return nil
	}
	gone := map[string]error{}
	for _, c := range missing { // one that isn't there has all of them fail
		if err := r.fetch(ctx, c); err != nil {
			gone[c] = err
		}
	}
	return gone
}

// entry is a change that the desk lists as the branch takes it. gone are the commits
// that the repository doesn't have.
func (k *keeper) entry(ctx context.Context, c desk.Change, gone map[string]error) (entry, error) {
	if strings.HasPrefix(c.Pull, beta.OnBoard) {
		return k.onBoard(ctx, c, gone)
	}
	n, err := beta.PullRequest("https://github.com/"+k.Repository, c.Pull)
	if err != nil {
		return entry{}, fmt.Errorf("its hand-in %w", err)
	}
	e := entry{task: c.Task, handin: c.Handin, title: c.Title, about: c.Objective, pull: n, at: c.PassedAt, Work: beta.Work{Base: c.Base, Head: c.Head}}
	if err := errors.Join(e.change().Check(), e.Check(), gone[e.Base], gone[e.Head]); err != nil {
		return entry{}, err
	}
	p, err := k.gh.pull(ctx, n)
	if err != nil {
		return entry{}, err
	}
	e.by, e.from, e.now = p.by(), p.User.Login, p.Head.SHA
	return e, nil
}

// onBoard is entry for a change that came to the desk as a diff. The commit that this
// makes of it has to be the one that the checker made and passed, or else the desk gives
// another diff now than it did then.
func (k *keeper) onBoard(ctx context.Context, c desk.Change, gone map[string]error) (entry, error) {
	e := entry{task: c.Task, handin: c.Handin, title: c.Title, about: c.Objective, by: bot, at: c.PassedAt, Work: beta.Work{Base: c.Base, Head: c.Head}}
	if err := errors.Join(e.change().Check(), e.Check(), gone[e.Base]); err != nil {
		return entry{}, err
	}
	d, err := k.Diff(ctx, c.Handin)
	if err != nil {
		return entry{}, fmt.Errorf("its diff: %w", err)
	}
	if err := d.Check(); err != nil {
		return entry{}, err
	}
	if err := k.bring(ctx, d.Base)[d.Base]; err != nil {
		return entry{}, err
	}
	head, err := d.Commit(ctx, k.run)
	if err != nil {
		return entry{}, err
	}
	if head != e.Head {
		return entry{}, fmt.Errorf("the desk's diff makes commit %s, and %s passed the check", short(head), short(e.Head))
	}
	e.now = e.Head
	return e, nil
}

// push moves the problem's branch, one of the job's own, or the main one. Agents start
// from the first, and everyone from the last, so these only ever move on to something on
// top of what they have. The others can go anywhere from where this run found them.
func (k *keeper) push(ctx context.Context, branch, commit string) error {
	into, err := k.git(ctx, "merge-base", ref(k.main), commit)
	if err != nil {
		return err
	}
	if own, err := k.workflows(ctx, into, commit); err != nil {
		return err
	} else if len(own) > 0 {
		return fmt.Errorf("%s would have another %s than %s", branch, some(own), k.main)
	}
	args := []string{"push", "--quiet", k.remote, commit + ":refs/heads/" + branch}
	if branch != k.branch && branch != k.main {
		args = slices.Insert(args, 2, fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", branch, k.heads[branch]))
	}
	if !k.Dry {
		if _, err := k.git(ctx, args...); err != nil {
			return err
		}
	}
	k.heads[branch] = commit
	return nil
}

// finish closes the pull requests whose changes a release brought to the main
// branch. GitHub can't tell: the release has the changes, but not their commits.
func (k *keeper) finish(ctx context.Context) error {
	if k.tip.commit == "" {
		return nil
	}
	back := "--since=" + k.now().AddDate(0, 0, -60).UTC().Format(time.RFC3339)
	released, err := k.taken(ctx, back, ref(k.main))
	if err != nil {
		return err
	}
	// The branch keeps every commit that it ever had for a change, each with the
	// number of its pull request. A release's own has the release request's.
	made, err := k.taken(ctx, back, "--committer="+bot.email, "--fixed-strings", k.tip.commit)
	if err != nil {
		return err
	}
	ids := slices.DeleteFunc(slices.Sorted(maps.Keys(made)), func(id string) bool {
		_, waits := k.listed[id] // as it does after someone took the whole release back
		return waits || released[id].commit == ""
	})
	if len(ids) == 0 {
		return nil
	}
	open, err := k.gh.allOpen(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		n, _ := strconv.Atoi(strings.Trim(number.FindString(made[id].subject), " (#)"))
		if slices.Contains(open, n) {
			errs = append(errs, k.closeReleased(ctx, n, released[id].commit))
		}
	}
	return errors.Join(errs...)
}

func (k *keeper) closeReleased(ctx context.Context, n int, commit string) error {
	if err := k.gh.comment(ctx, n, fmt.Sprintf("Released: `%s` has this change since %s. It came there with a release, not with this pull request's own commits, "+
		"so GitHub can't tell that it is merged.", k.main, commit)); err != nil {
		return err
	}
	if err := k.gh.change(ctx, n, map[string]any{"state": "closed"}); err != nil {
		return err
	}
	k.say("Closed #%d: %s has its change since %s.", n, k.main, short(commit))
	return nil
}

// takes is a commit that says it has a hand-in's change.
type takes struct {
	commit, subject string
}

// taken are the hand-ins whose changes some commits say they have, each with the
// newest of these. which are the commits, as git log takes them.
func (r repo) taken(ctx context.Context, which ...string) (map[string]takes, error) {
	out, err := r.run(ctx, nil, append([]string{"log", "-z", "--format=%H%n%B"}, which...)...)
	if err != nil {
		return nil, err
	}
	got := map[string]takes{}
	for _, c := range split(out) {
		id, message, _ := strings.Cut(c, "\n")
		subject, _, _ := strings.Cut(message, "\n")
		for _, h := range beta.Taken(message) {
			if _, ok := got[h]; !ok {
				got[h] = takes{id, strings.TrimSpace(subject)}
			}
		}
	}
	return got, nil
}
