package job

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// want is what the desk's list asks of the branch.
type want struct {
	// on are the changes that should be on it, in the order they go on, and out the
	// ones that can't be, whatever else is there.
	on  []entry
	out []beta.Out
}

// keep takes the next step for the problem's branch: a line of changes goes to the
// CI, comes back, and goes on the branch.
func (k *keeper) keep(ctx context.Context) error {
	w, err := k.wanted(ctx)
	if err != nil {
		return err
	}
	runs, err := k.tested(ctx, nextOf(k.branch))
	if err != nil {
		return err
	}
	l, err := k.pick(ctx, w, runs)
	if err != nil || l == nil {
		return err
	}
	for _, e := range l.waits {
		if len(e.needs) > 0 {
			k.say("%s waits for another change for %s, which it builds on: %s doesn't have the last one any more.", upper(e.String()), list(e.needs), k.branch)
			continue
		}
		k.say("%s waits until %s is built on a newer commit of %s.", upper(e.String()), k.branch, k.main)
	}
	return k.sift(ctx, *l, w, runs)
}

// wanted are the changes that the branch has and that still count, after them those that
// the CI is testing, and then the new ones. A new one waits until the CI is through with
// its own pull request, which runs anyway: one that fails there never gets in the way of
// the others.
func (k *keeper) wanted(ctx context.Context) (want, error) {
	var w want
	seen := map[string]bool{}
	still := func(c beta.Change) (entry, bool) {
		e, ok := k.listed[c.Handin]
		seen[c.Handin] = ok
		return e, ok
	}
	if s := k.tip.state; s != nil {
		for _, c := range s.Changes {
			if e, ok := still(c); ok {
				w.on = append(w.on, e)
			}
		}
		for _, o := range s.Out {
			// The checker hasn't sent it back yet. What only conflicts is tried
			// again, since what it conflicts with may be gone.
			if len(o.Broke) == 0 {
				continue
			}
			if _, ok := still(o.Change); ok {
				w.out = append(w.out, o)
			}
		}
	}
	if next := k.heads[nextOf(k.branch)]; next != "" {
		messages, err := k.git(ctx, "log", "--reverse", "--format=%B", next, "^"+ref(k.main))
		if err != nil {
			return want{}, err
		}
		for _, id := range beta.Taken(messages) {
			if e, ok := k.listed[id]; ok && !seen[id] {
				seen[id], w.on = true, append(w.on, e)
			}
		}
	}
	for _, id := range k.order {
		if seen[id] {
			continue
		}
		e := k.listed[id]
		why, broke, err := k.stays(ctx, e)
		switch {
		case err != nil:
			return want{}, fmt.Errorf("%s: %w", e, err)
		case broke != nil:
			w.out = append(w.out, beta.Out{Change: e.change(), Broke: broke, Why: why})
		case why != "":
			k.say("%s %s.", upper(e.String()), why)
		default:
			w.on = append(w.on, e)
		}
	}
	return w, nil
}

// stays says why a new change stays off the branch for now, or for good if it says
// what is broken too.
func (k *keeper) stays(ctx context.Context, e entry) (why string, broke []string, err error) {
	runs, err := k.gh.runs(ctx, k.gh.ci, url.Values{"head_sha": {e.Head}})
	if err != nil {
		return "", nil, err
	}
	switch r, res := of(runs, e.Head); res {
	case busy: // GitHub says when that is through, since a person's push started it
		return "waits for the CI on its own pull request", nil, nil
	case again:
		p, err := k.gh.pull(ctx, e.pull)
		if err != nil {
			return "", nil, err
		}
		if p.Head.SHA != e.Head {
			// The CI has one run for a pull request at a time. A second try here would
			// cancel the first one of the newer commit, and nothing starts that again.
			broke, err := k.gh.failed(ctx, r)
			return "Its pull request has a newer commit by now. This one failed the CI: " + some(broke) + ".", broke, err
		}
		if err := k.gh.retry(ctx, r); err != nil {
			k.say("%s failed the CI on its own pull request, which can't try again: %v. So it is tested with the others.", upper(e.String()), err)
			return "", nil, nil
		}
		k.wake = true
		return "failed the CI on its own pull request, which tries once more", nil, nil
	case red:
		broke, err := k.gh.failed(ctx, r)
		return "The CI of its own pull request fails: " + some(broke) + ".", broke, err
	default: // if nobody has tested it, that comes with the others
		return "", nil, nil
	}
}

// some names the first few of what failed.
func some(what []string) string {
	const most = 5
	if n := len(what) - most; n > 1 {
		what = append(slices.Clone(what[:most]), fmt.Sprintf("%d more", n))
	}
	return list(what)
}

// pick chooses the commit of the main branch to build on, and puts the changes on top
// of it. It returns nil while there is none. runs are the CI's runs on the branch that
// it tests.
func (k *keeper) pick(ctx context.Context, w want, runs []run) (*line, error) {
	// With nothing on it, the branch follows without a test. It may go back from a commit
	// that turned out to fail by itself.
	if s := k.tip.state; s != nil && len(s.Changes) == 0 && (k.ch.Last == nil || k.ch.Last.Commit != s.Into) {
		if _, res := of(runs, s.Into); res == red {
			k.below = slices.DeleteFunc(k.below, func(c string) bool { return c == s.Into })
		}
	}
	var err error
	if k.newest, err = k.green(ctx, runs); err != nil {
		return nil, err
	}
	if k.Newest && k.newest != "" {
		l, _, err := k.lineOf(ctx, k.newest, w)
		return &l, err
	}
	// What the CI is on stays as it is until it is through: a line on a newer commit
	// would start all over, and the main branch may move faster than the CI runs.
	if next := k.heads[nextOf(k.branch)]; next != "" {
		into, err := k.git(ctx, "merge-base", ref(k.main), next)
		if err != nil {
			return nil, err
		}
		if ok, err := k.fits(ctx, into); err != nil {
			return nil, err
		} else if ok {
			l, _, err := k.lineOf(ctx, into, w)
			if err != nil {
				return nil, err
			}
			if k.underway(l, runs) {
				return &l, nil
			}
		}
	}
	if s := k.tip.state; s != nil && !k.tip.strange {
		if ok, err := k.fits(ctx, s.Into); err != nil {
			return nil, err
		} else if ok {
			l, more, err := k.lineOf(ctx, s.Into, w)
			if err != nil {
				return nil, err
			}
			if k.tip.has(l.into, l.on) && !more {
				// Someone may have changed files in the commit that says what is there.
				if k.tip.strange, err = k.differ(ctx, k.tip.commit, l.head()); err != nil {
					return nil, err
				}
				if due, err := k.due(ctx); err != nil || !due && !k.tip.strange {
					return &l, err
				}
			}
		}
	}
	if k.newest == "" {
		k.say("Waiting for the CI to pass on %s%s.", k.main, map[bool]string{true: ", with the last release in it"}[k.ch.Last != nil])
		return nil, nil
	}
	l, _, err := k.lineOf(ctx, k.newest, w)
	return &l, err
}

// lineOf is the line of the changes that are wanted, on a commit of the main branch. One
// that only doesn't merge there isn't left out, but waits: it may merge on the newest
// commit that the CI passed on, in which case more is true, or it may have started from
// one that is newer still. So does one that only lacks a change that it builds on: agents
// make that anew, and there is nothing to mend in this one.
func (k *keeper) lineOf(ctx context.Context, into string, w want) (l line, more bool, err error) {
	if l, err = k.line(ctx, into, w.on); err != nil {
		return line{}, false, err
	}
	newest := l
	if len(l.out) > 0 && k.newest != "" && k.newest != into {
		if newest, err = k.line(ctx, k.newest, w.on); err != nil {
			return line{}, false, err
		}
	}
	conflicts := l.out
	l.out = nil
	for _, o := range w.out {
		l.out = append(l.out, left{Out: o})
	}
	for _, o := range conflicts {
		e := k.listed[o.Handin]
		waits := slices.ContainsFunc(newest.on, func(x entry) bool { return x.handin == e.handin })
		more = more || waits
		if !waits {
			if waits, err = k.ahead(ctx, e); err != nil {
				return line{}, false, err
			}
		}
		switch {
		case waits:
			l.waits = append(l.waits, waiting{e, nil})
		case len(o.needs) > 0:
			l.waits = append(l.waits, waiting{e, o.needs})
		default:
			l.out = append(l.out, o)
		}
	}
	return l, more, nil
}

// ahead says whether a change started from a newer commit of the main branch than the
// newest one that the CI passed on.
func (k *keeper) ahead(ctx context.Context, e entry) (bool, error) {
	if k.newest == "" {
		return true, nil
	}
	fork, err := problems.Fork(ctx, k.run, e.Base, e.Head)
	if err != nil {
		return false, err
	}
	from, err := k.git(ctx, "merge-base", ref(k.main), fork)
	if err != nil {
		return false, err
	}
	has, err := k.under(ctx, from, k.newest)
	return !has, err
}

// fits says whether the branch can be built on a commit of the main one, which has
// what it must not go back behind.
func (k *keeper) fits(ctx context.Context, commit string) (bool, error) {
	if ok, err := k.under(ctx, commit, ref(k.main)); err != nil || !ok {
		return false, err
	}
	for _, c := range k.below {
		if ok, err := k.under(ctx, c, commit); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// green is the newest commit of the main branch that the CI passed on and that the
// branch can be built on, or "". It isn't one that failed on the branch that the CI
// tests, with nothing else on it.
func (k *keeper) green(ctx context.Context, tested []run) (string, error) {
	runs, err := k.gh.runs(ctx, k.gh.ci, url.Values{"branch": {k.main}, "status": {"success"}})
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if strings.HasPrefix(r.Event, "pull_request") {
			continue // from a fork's branch of the same name
		}
		if _, err := k.git(ctx, "cat-file", "-e", r.Head+"^{commit}"); err != nil {
			continue // the main branch lost it, as below
		}
		if ok, err := k.under(ctx, r.Head, ref(k.main)); err != nil {
			return "", err
		} else if !ok {
			continue
		}
		if ok, err := k.fits(ctx, r.Head); err != nil || !ok {
			return "", err // the older ones don't fit either
		}
		if bad, res := of(tested, r.Head); res == red {
			k.say("The CI fails on %s of %s with nothing else on it, so %s isn't built on that: %s", short(r.Head), k.main, k.branch, bad.URL)
			continue
		}
		return r.Head, nil
	}
	return "", nil
}

// due says whether a branch with nothing new on it is to be built again on the newest
// commit of the main one: once it is old, or if the two conflict. Agents start from the
// branch, so it also follows when that takes no test, and when someone took back what
// they would build on.
func (k *keeper) due(ctx context.Context) (bool, error) {
	s, on := k.tip.state, k.newest
	if on == "" || on == s.Into {
		return false, nil
	}
	if len(s.Changes) == 0 || k.now().Sub(k.tip.at) >= k.Every {
		return true, nil
	}
	back, err := k.git(ctx, "log", "--max-count=1", "--format=%h", "--extended-regexp", "--grep=^This reverts commit [0-9a-f]", `--grep=^Revert "`, on, "^"+s.Into)
	if err != nil || back != "" {
		return true, err
	}
	_, _, ok, err := beta.Merge(ctx, k.run, on, k.tip.commit)
	return !ok, err
}

// landed are the tasks whose changes are on the branch, and also came to the main one
// since the branch was built.
func (k *keeper) landed(ctx context.Context) ([]string, error) {
	s := k.tip.state
	came, err := k.taken(ctx, ref(k.main), "^"+s.Into)
	if err != nil {
		return nil, err
	}
	var tasks []string
	for _, c := range s.Changes {
		if came[c.Handin].commit != "" {
			tasks = append(tasks, c.Task)
		}
	}
	return tasks, nil
}

// tested are the CI's runs on one of the job's branches. Only those that someone who
// may write to the repository started count: anyone can open a pull request from a
// branch of the same name.
func (k *keeper) tested(ctx context.Context, branch string) ([]run, error) {
	return k.gh.runs(ctx, k.gh.candidates, url.Values{"branch": {branch}, "event": {"workflow_dispatch"}})
}

// underway says whether the CI is on a line, or has said something of it that the
// branch doesn't show yet.
func (k *keeper) underway(l line, runs []run) bool {
	for i := range len(l.on) + 1 {
		switch _, res := of(runs, l.at(i)); {
		case res == red:
			return i > 0 // or else the main branch's own commit fails
		case res == busy || res == again:
			return true
		case res == green && i > 0 && (!k.tip.starts(l.into, l.on) || len(k.tip.state.Changes) < i):
			return true
		}
	}
	return false
}

// trial is where the CI tests lines for the job: a branch of its own.
type trial struct {
	branch string
	// runs are the CI's there so far, newest first, and also those that tell of the
	// same commits.
	runs, also []run
	// what is the first changes of a line in a sentence, as the CI tests them there.
	what func(on []entry) string
}

// of is what the CI says of a commit, and the run that says it.
func (t trial) of(commit string) (run, result) { return of(slices.Concat(t.runs, t.also), commit) }

// passed is how many of a line's first changes the CI passed on, and at how many more
// it failed first, or 0.
func (t trial) passed(l line) (good, bad int) {
	for i := len(l.on); i > 0 && good == 0; i-- {
		switch _, res := t.of(l.at(i)); res {
		case green:
			good = i
		case red:
			bad = i
		}
	}
	return good, bad
}

// probe has the CI find out more about a line that it doesn't pass on as a whole, or
// waits for that. It returns false when there is nothing left to find out: the CI passes
// on the first good changes, and fails with the one after them.
func (k *keeper) probe(ctx context.Context, t trial, l line, good, bad int) (bool, error) {
	n := len(l.on)
	for _, is := range []result{busy, again} {
		for i := n; i >= good; i-- {
			r, res := t.of(l.at(i))
			if res != is {
				continue
			}
			if is == busy {
				k.wake = true
				k.say("The CI is testing %s: %s", t.what(l.on[:i]), r.URL)
				return true, nil
			}
			return true, k.retry(ctx, t, l, i, r)
		}
	}
	switch {
	case bad == 0:
		return true, k.test(ctx, t, l, n)
	case bad > good+1:
		return true, k.test(ctx, t, l, good+(bad-good)/2)
	}
	return false, nil
}

// sift finds out how many of a line's changes the CI passes, puts those on the branch
// and has it test more. If it fails, a change breaks it. The job looks for that one
// between the last commit that passed and the first that didn't, by testing the one
// halfway, and goes on without it.
func (k *keeper) sift(ctx context.Context, l line, w want, runs []run) error {
	t := trial{branch: nextOf(k.branch), runs: runs, what: k.with}
	for {
		good, bad := t.passed(l)
		if err := k.advance(ctx, l, good); err != nil || good == len(l.on) {
			return err
		}
		if more, err := k.probe(ctx, t, l, good, bad); err != nil || more {
			return err
		}
		if good == 0 {
			// The main branch's commit has passed its own run of the CI, but that may
			// have tested less, or been lucky.
			if _, res := t.of(l.into); res != green {
				return k.test(ctx, t, l, 0)
			}
		}
		e := l.on[bad-1]
		r, _ := t.of(l.at(bad))
		broke, err := k.gh.failed(ctx, r)
		if err != nil {
			return err
		}
		w.on = slices.DeleteFunc(slices.Clone(w.on), func(x entry) bool { return x.handin == e.handin })
		w.out = append(w.out, beta.Out{Change: e.change(), Broke: broke,
			Why: fmt.Sprintf("With it on %s this fails: %s. Without it, that passes.", k.branch, some(broke))})
		if l, _, err = k.lineOf(ctx, l.into, w); err != nil {
			return err
		}
	}
}

// with is the problem's branch with some changes on it, for a sentence.
func (k *keeper) with(on []entry) string {
	return fmt.Sprintf("%s with %s on it", k.branch, firstOf(names(on), "nothing"))
}

// names are the tasks of some changes, for a sentence.
func names(on []entry) string {
	var tasks []string
	for _, e := range on {
		tasks = append(tasks, e.task)
	}
	return some(tasks)
}

// advance puts the first changes of a line on the branch, which the CI passed, unless
// one that still counts would come off for that.
func (k *keeper) advance(ctx context.Context, l line, n int) error {
	if s := k.tip.state; s != nil && !k.tip.strange && slices.ContainsFunc(l.on[n:], func(e entry) bool {
		return slices.ContainsFunc(s.Changes, func(c beta.Change) bool { return c.Handin == e.handin })
	}) {
		return nil
	}
	return k.promote(ctx, l.first(n))
}

// promote gives the branch a line that the CI passed, or has it say what is new about
// the one that it has.
func (k *keeper) promote(ctx context.Context, l line) error {
	was := k.tip
	commit, err := k.put(ctx, k.Problem, was, l, k.now())
	if err != nil || commit == was.commit {
		return err
	}
	if err := k.push(ctx, k.branch, commit); err != nil {
		return err
	}
	if k.tip, err = k.builder.tip(ctx, k.Problem, commit); err != nil {
		return err
	}
	if !was.has(l.into, l.on) {
		k.wake = true // what waited for this may go on now
		k.say("%s has %s, on %s of %s.", k.branch, firstOf(names(l.on), "no change yet"), short(l.into), k.main)
	}
	for _, o := range l.out {
		if was.state == nil || !sameOut(was.state.Out, []beta.Out{o.Out}) {
			k.wake = true
			k.say("Left out %s: %s", o.Task, o.Why)
		}
	}
	return nil
}

// retry has the CI try again on a line's first n changes, on which a run failed once, or
// start a new one if GitHub doesn't let it.
func (k *keeper) retry(ctx context.Context, t trial, l line, n int, r run) error {
	what := t.what(l.on[:n])
	if err := k.gh.retry(ctx, r); err != nil {
		k.say("The CI failed once on %s, and GitHub doesn't run that again: %v", what, err)
		return k.test(ctx, t, l, n)
	}
	k.wake = true
	k.say("The CI failed once on %s, and tries again: %s", what, r.URL)
	return nil
}

// tries is how often the CI may end without an answer on one commit, such as when
// someone cancels it, before a person has to look.
const tries = 3

// test has the CI test the first n changes of a line.
func (k *keeper) test(ctx context.Context, t trial, l line, n int) error {
	branch, commit, what := t.branch, l.at(n), t.what(l.on[:n])
	had, cut := 0, 0
	for _, r := range t.runs {
		switch {
		case r.Head == commit:
			had++
			if !r.failed() {
				cut++
			}
		case r.Status != "completed": // nobody waits for it any more, and it holds up the next
			if err := k.gh.cancel(ctx, r); err != nil {
				return err
			}
		}
	}
	if cut >= tries {
		return fmt.Errorf("the CI ended %d times on %s without an answer. Its runs are at https://github.com/%s/actions?query=branch%%3A%s",
			cut, what, k.Repository, url.QueryEscape(branch))
	}
	if k.heads[branch] != commit {
		if err := k.push(ctx, branch, commit); err != nil {
			return err
		}
	}
	if err := k.gh.start(ctx, branch); err != nil {
		return err
	}
	k.wake = true
	k.say("The CI starts testing %s.", what)

	// The next run goes by GitHub's list, which can take a moment.
	for until := time.Now().Add(k.Settle); ; {
		runs, err := k.tested(ctx, branch)
		if err != nil {
			return err
		}
		n := 0
		for _, r := range runs {
			if r.Head == commit {
				n++
			}
		}
		if n > had || !time.Now().Before(until) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(2*time.Second, k.Settle/10)):
		}
	}
}
