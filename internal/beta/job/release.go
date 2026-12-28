package job

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// release takes what the problem's owner approved on the desk from the problem's branch
// to the main one, once the CI has passed on exactly that. A yes is for changes, and not
// for a build: which others are on the branch meanwhile, and what the main one has
// gained, makes no difference as long as the approved ones pass without the rest and
// still merge. One that doesn't is held back, and the others go without it.
func (k *keeper) release(ctx context.Context) error {
	if err := k.withdraw(ctx); err != nil {
		return err
	}
	s := k.tip.state
	if s == nil || k.tip.strange {
		return nil // keep has to build the branch first
	}
	var on []entry
	stay, approved := map[string]bool{}, false
	for _, c := range s.Changes {
		e, ok := k.listed[c.Handin]
		if !ok || e.Head != c.Head {
			continue // it comes off the branch
		}
		on = append(on, e)
		if stay[e.handin] = k.about[e.handin].Approved == nil; !stay[e.handin] {
			approved = true
		}
	}
	if !approved {
		return nil
	}
	if has, err := k.landed(ctx); err != nil {
		return err
	} else if len(has) > 0 {
		k.say("%s has %s since %s was built. The next release comes once that is built on it.", k.main, some(has), k.branch)
		return nil
	}
	if ok, err := k.sound(ctx); err != nil || !ok {
		return err
	}

	held := map[string]string{} // what this run finds out
	hold := func(e entry, why string) {
		stay[e.handin], held[e.handin] = true, why
		k.held[e.handin] = why
		k.say("%s is approved, but doesn't go out yet. %s", upper(e.String()), why)
	}
	for _, e := range on {
		if stay[e.handin] {
			continue
		}
		why, err := k.usedUp(ctx, e)
		if err == nil && why == "" {
			why, err = k.unvouched(ctx, e)
		}
		if err != nil {
			return err
		}
		if why != "" {
			hold(e, why)
		}
	}
	whole, err := k.line(ctx, s.Into, on)
	if err != nil {
		return err
	}
	t, err := k.onRelease(ctx)
	if err != nil {
		return err
	}
	for {
		var goes []entry
		for _, it := range choose(whole, stay, k.about, false) {
			if it.goes() {
				goes = append(goes, it.entry)
			}
		}
		l, err := k.line(ctx, s.Into, goes)
		if err != nil {
			return err
		}
		if len(l.out) > 0 { // rare: what it needs on the branch says less than that
			e := k.listed[l.out[0].Handin]
			lacks, err := k.lacks(ctx, l, e, "does")
			if err != nil {
				return err
			}
			hold(e, "It doesn't merge with only what is approved."+lacks)
			continue
		}
		good, bad := t.passed(l)
		if good == len(goes) {
			k.held = held // what else the branch said doesn't hold any more
			if good == 0 {
				return nil
			}
			last, _ := t.of(l.head())
			return k.land(ctx, l, last)
		}
		if more, err := k.probe(ctx, t, l, good, bad); err != nil || more {
			return err
		}
		e := l.on[bad-1]
		last, _ := t.of(l.at(bad))
		broke, err := k.gh.failed(ctx, last)
		if err != nil {
			return err
		}
		lacks, err := k.lacks(ctx, l, e, "passes")
		if err != nil {
			return err
		}
		hold(e, fmt.Sprintf("With only what is approved, this fails: %s.%s", some(broke), lacks))
	}
}

// withdraw closes a release request that is still open from before the job released by
// itself: whoever merged that would release what nobody approved on the desk.
func (k *keeper) withdraw(ctx context.Context) error {
	open, err := k.gh.pullsFrom(ctx, releaseOf(k.branch), k.main, "open")
	if err != nil {
		return err
	}
	where := "on its desk"
	if k.Page != "" {
		where = "on [the release page](" + k.Page + ")"
	}
	for _, p := range open {
		// Without its boxes, it doesn't look like one that a person closed.
		if err := k.gh.change(ctx, p.Number, map[string]any{"state": "closed", "title": title(k.branch, nil, true),
			"body": fmt.Sprintf("Nobody has to merge this any more. The owner of problem %s approves changes %s, and those go from `%s` to `%s` by themselves.\n",
				k.Problem, where, k.branch, k.main)}); err != nil {
			return err
		}
		k.say("Closed the release request #%d: what is approved on the desk goes to %s without one.", p.Number, k.main)
	}
	return nil
}

// sound says whether the main branch passes, as far as the CI has got there. If it
// doesn't, nobody could tell what a release breaks, so none goes on top of that.
func (k *keeper) sound(ctx context.Context) (bool, error) {
	runs, err := k.gh.runs(ctx, k.gh.ci, url.Values{"branch": {k.main}})
	if err != nil {
		return false, err
	}
	runs = slices.DeleteFunc(runs, func(r run) bool { return strings.HasPrefix(r.Event, "pull_request") }) // from a fork's branch of the same name
	for _, r := range runs {
		last, res := of(runs, r.Head)
		switch {
		case res == green:
			return true, nil
		case res == red:
			k.say("The CI fails on %s of %s, so what is approved waits until that passes again: %s", short(r.Head), k.main, last.URL)
			return false, nil
		case res == again:
			if err := k.gh.retry(ctx, last); err != nil {
				return false, fmt.Errorf("the CI failed on %s of %s, and doesn't try again: %w", short(r.Head), k.main, err)
			}
		case res != busy || last.Attempt < 2:
			continue // the one before tells more
		}
		k.wake = true
		k.say("The CI failed once on %s of %s, and tries again. What is approved waits for that: %s", short(r.Head), k.main, last.URL)
		return false, nil
	}
	return true, nil
}

// usedUp says that an approval has had its turn, if it has: the main branch got the
// change after its owner approved it, and took it back, or else that wouldn't wait for a
// release. Whoever did that wouldn't want to find it there again. The checker has such a
// change wait for a new approval, but it may be late.
func (k *keeper) usedUp(ctx context.Context, e entry) (string, error) {
	came := []string{ref(k.main)}
	was, err := k.git(ctx, "rev-list", "--first-parent", "--max-count=1", "--before="+k.about[e.handin].Approved.At.UTC().Format(time.RFC3339), ref(k.main))
	if err != nil {
		return "", err
	}
	if was != "" {
		came = append(came, "^"+was)
	}
	since, err := k.taken(ctx, came...)
	if err != nil || since[e.handin].commit == "" {
		return "", err
	}
	return fmt.Sprintf("%s has had it since that was approved, and took it back. So it waits for a new approval.", k.main), nil
}

// unvouched says why a person has to look at a change on GitHub before it can go to
// the main branch, or nothing. The desk alone doesn't decide what goes there, or whoever
// got into that could release anything: the change has to be in a pull request by
// someone who could push it there anyway.
func (k *keeper) unvouched(ctx context.Context, e entry) (string, error) {
	if e.pull == 0 {
		return fmt.Sprintf("It came to the desk without a pull request, so nobody who may push to the repository stands behind it on GitHub. So a person has to bring it to %s.", k.main), nil
	}
	writes, asked := k.writers[e.from]
	if !asked && e.from != "" {
		var err error
		if writes, err = k.gh.writes(ctx, e.from); err != nil {
			return "", err
		}
		k.writers[e.from] = writes
	}
	if !writes {
		return fmt.Sprintf("Its pull request #%d is by %s, who may not push to the repository. So a person has to bring it to %s.", e.pull, firstOf(e.from, "someone who has left GitHub"), k.main), nil
	}
	if e.now != e.Head {
		if err := k.bring(ctx, e.now)[e.now]; err != nil {
			return "", err
		}
		if ok, err := k.under(ctx, e.Head, e.now); err != nil || !ok {
			return fmt.Sprintf("Its pull request #%d doesn't have the commit any more that passed. So what that has now needs a check of its own, or a person has to bring it to %s.", e.pull, k.main), err
		}
	}
	return "", nil
}

// lacks says what a change was made on top of that a release doesn't bring, or else that
// it does with all that is on the branch what it doesn't do there.
func (k *keeper) lacks(ctx context.Context, l line, e entry, does string) (string, error) {
	under, err := k.buildsOn(ctx, l.into, e)
	if err != nil {
		return "", err
	}
	var on []string
	for _, u := range under {
		if x, ok := k.listed[u.handin]; ok && slices.ContainsFunc(k.tip.state.Changes, func(c beta.Change) bool { return c.Handin == u.handin }) &&
			!slices.ContainsFunc(l.on, func(x entry) bool { return x.handin == u.handin }) {
			on = append(on, x.String())
		}
	}
	if len(on) == 0 {
		return fmt.Sprintf(" With all that is on %s it %s, so something else from there has to go out with it.", k.branch, does), nil
	}
	return fmt.Sprintf(" It was made on top of %s, which may have to go out with it.", some(on)), nil
}

// land puts a line that the CI passed on the main branch, as one merge of the changes'
// own commits. passed is the CI's run on it.
func (k *keeper) land(ctx context.Context, l line, passed run) error {
	// Its owner may have taken a yes back while the CI was at it, or an agent may have
	// shown that a change is wrong.
	now, err := k.Changes(ctx)
	if err != nil {
		return fmt.Errorf("the desk: %w", err)
	}
	for _, e := range l.on {
		if !slices.ContainsFunc(now.Changes, func(c desk.Change) bool { return c.Handin == e.handin && c.Head == e.Head && c.Approved != nil }) {
			k.say("%s isn't approved any more. The next run goes on from there.", upper(e.String()))
			k.wake = true
			return nil
		}
	}
	var refused error
	for was := ""; ; {
		if err := k.fetch(ctx, "+refs/heads/"+k.main+":"+ref(k.main)); err != nil {
			return err
		}
		at, err := k.git(ctx, "rev-parse", ref(k.main))
		if err != nil {
			return err
		}
		if at == was { // so it isn't that someone else was faster
			return fmt.Errorf("%s takes no push from this job: %w", k.main, refused)
		}
		was = at
		tree, conflicts, ok, err := beta.Merge(ctx, k.run, at, l.head())
		if err != nil {
			return err
		}
		if !ok {
			k.say("What is approved conflicts with %s by now%s. It goes out once %s is built on that.", k.main, beta.Where(conflicts), k.branch)
			return nil
		}
		if has, err := k.git(ctx, "rev-parse", at+"^{tree}"); err != nil {
			return err
		} else if tree == has { // it got these commits meanwhile, whatever became of them there
			k.say("What is approved would change nothing on %s by now.", k.main)
			return nil
		}
		commit, err := k.commit(ctx, tree, k.brings(l, passed), bot, k.now(), at, l.head())
		if err != nil {
			return err
		}
		if refused = k.push(ctx, k.main, commit); refused == nil {
			k.wake = true // once the desk knows, its pull requests can be closed
			k.say("Released %s: %s has %s since %s.", names(l.on), k.main, plural(len(l.on), "it", "them"), short(commit))
			return nil
		}
	}
}

// brings is the message of the commit that puts a line on the main branch. Agents wrote
// the titles of what it brings, so it has only the names of the tasks.
func (k *keeper) brings(l line, passed run) string {
	what := fmt.Sprintf("%d changes", len(l.on))
	if len(l.on) == 1 {
		what = l.on[0].task
	}
	var m strings.Builder
	fmt.Fprintf(&m, "Release %s from %s\n\nThe owner of problem %s approved on its desk:\n\n", what, k.branch, k.Problem)
	for _, e := range l.on {
		fmt.Fprintf(&m, "- %s%s\n", e.task, e.number())
	}
	fmt.Fprintf(&m, "\nThe CI passed on exactly that, on top of %s:\n%s", short(l.into), passed.URL)
	return m.String()
}

// mark has the problem's branch say what is new about the changes that it has, such as
// why one that is approved doesn't go out yet. The board shows that to whoever approved it.
func (k *keeper) mark(ctx context.Context) error {
	s := k.tip.state
	if s == nil || k.tip.strange {
		return nil
	}
	var on []entry
	for _, c := range s.Changes {
		if e, ok := k.listed[c.Handin]; ok {
			on = append(on, e)
		}
	}
	l, err := k.line(ctx, s.Into, on)
	if err != nil || !k.tip.has(l.into, l.on) { // or else it is being built anew
		return err
	}
	for _, o := range s.Out {
		l.out = append(l.out, left{Out: o})
	}
	return k.promote(ctx, l)
}
