package job

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// offer brings the release request up to date with what the branch has: a pull request
// into the main branch from a branch that has exactly the changes whose boxes are
// ticked in it, each in one commit. It is a draft until the CI has passed on that.
func (k *keeper) offer(ctx context.Context) error {
	s := k.tip.state
	if s == nil || k.tip.strange {
		return nil // keep has to build the branch first
	}
	open, err := k.gh.pullsFrom(ctx, releaseOf(k.branch), k.main, "open")
	if err != nil {
		return err
	}
	var p *pull
	if len(open) > 0 {
		p = &open[0]
	}

	var on []entry
	var st standing
	for _, c := range s.Changes {
		if e, ok := k.listed[c.Handin]; ok && e.Head == c.Head {
			on = append(on, e)
		} else {
			st.anew = append(st.anew, c.Task)
		}
	}
	if p == nil && len(st.anew) > 0 {
		return nil // there is one again once the branch is built without them
	}
	if has, err := k.landed(ctx); err != nil {
		return err
	} else if len(on) > 0 && len(has) > 0 {
		k.say("%s has %s since %s was built. The next release request comes once that is built on it.", k.main, some(has), k.branch)
		return nil
	}
	if len(on) == 0 {
		if p == nil {
			return nil
		}
		k.say("Nothing waits for a release any more, so #%d is closed.", p.Number)
		return k.gh.change(ctx, p.Number, map[string]any{"state": "closed", "title": title(k.branch, nil, true),
			"body": fmt.Sprintf("Nothing is on `%s` that `%s` doesn't have.\n", k.branch, k.main)})
	}
	l, err := k.line(ctx, s.Into, on)
	if err != nil {
		return err
	}
	off := map[string]bool{}
	if p != nil {
		off = unticked(p.Body)
	}
	items := choose(l, off, k.about, k.ch.GetsRead)
	if len(st.anew) == 0 {
		if st, err = k.ready(ctx, l, items); err != nil {
			return err
		}
	}
	return k.publish(ctx, p, off, items, st)
}

// ready gives the release's branch the changes that go, and says whether the CI passed
// on exactly these. It has it test them if nobody did.
func (k *keeper) ready(ctx context.Context, l line, items []item) (standing, error) {
	var goes []entry
	for _, it := range items {
		if it.goes() {
			goes = append(goes, it.entry)
		}
	}
	if len(goes) == 0 {
		return standing{}, nil
	}
	r, err := k.line(ctx, l.into, goes)
	if err != nil {
		return standing{}, err
	}
	if len(r.out) > 0 {
		return standing{broke: []string{r.out[0].Why}}, nil
	}
	t, err := k.onRelease(ctx)
	if err != nil {
		return standing{}, err
	}
	last, res := t.of(r.head())
	st := standing{ready: res == green, url: last.URL}
	switch res {
	case busy:
		k.wake = true
		k.say("The CI is testing %s: %s", t.what(goes), last.URL)
	case red:
		st.broke, err = k.gh.failed(ctx, last)
	case again:
		err = k.retry(ctx, t, r, len(goes), last)
	case untold:
		err = k.test(ctx, t, r, len(goes))
	}
	if err != nil {
		return standing{}, err
	}
	if k.heads[t.branch] != r.head() {
		return st, k.push(ctx, t.branch, r.head())
	}
	return st, nil
}

// onRelease is where the CI tests what a release brings. It has passed on all that the
// problem's branch has, before that went there, and may have on just this.
func (k *keeper) onRelease(ctx context.Context) (trial, error) {
	t := trial{branch: releaseOf(k.branch), what: func(on []entry) string {
		if k.tip.state != nil && len(on) < len(k.tip.state.Changes) {
			return "a release with only " + names(on)
		}
		return "a release with " + names(on)
	}}
	var err error
	if t.also, err = k.tested(ctx, nextOf(k.branch)); err != nil {
		return trial{}, err
	}
	t.runs, err = k.tested(ctx, t.branch)
	return t, err
}

// publish writes the release request, or opens it.
func (k *keeper) publish(ctx context.Context, p *pull, off map[string]bool, items []item, st standing) error {
	from, name, text := releaseOf(k.branch), title(k.branch, items, st.ready), k.text(items, st, k.Page)
	if p == nil {
		return k.request(ctx, from, name, text, !st.ready)
	}
	// Someone may have used its boxes while this run was at work.
	now, err := k.gh.pull(ctx, p.Number)
	if err != nil {
		return err
	}
	if now.State != "open" || !maps.Equal(unticked(now.Body), off) {
		k.say("Someone changed the release request #%d meanwhile. The next run goes on from there.", p.Number)
		k.wake = true
		return nil
	}
	if unix(now.Body) != unix(text) || now.Title != name {
		if err := k.gh.change(ctx, p.Number, map[string]any{"title": name, "body": text}); err != nil {
			return err
		}
	}
	if now.Draft == st.ready {
		// Its title says the same. GitHub may keep this step to people.
		if err := k.gh.draft(ctx, now, !st.ready); err != nil {
			k.say("#%d is still marked as %s: %v", p.Number, map[bool]string{true: "a draft, so press **Ready for review** there", false: "ready, and it isn't"}[st.ready], err)
		}
	}
	k.say("The release request is %s: %s", map[bool]string{true: "ready", false: "a draft for now"}[st.ready], p.URL)
	return nil
}

// request opens the release request, unless a person closed one with the same changes.
func (k *keeper) request(ctx context.Context, from, name, text string, draft bool) error {
	closed, err := k.gh.pullsFrom(ctx, from, k.main, "closed")
	if err != nil {
		return err
	}
	if len(closed) > 0 && closed[0].Merged == "" && maps.Equal(boxes(closed[0].Body), boxes(text)) {
		k.say("Someone closed the release request #%d, so there is a new one only for something else.", closed[0].Number)
		return nil
	}
	p, err := k.gh.open(ctx, from, k.main, name, text, draft)
	if isStatus(err, http.StatusForbidden) { // a repository's setting, which its owner may have chosen
		k.say("Open the release request by hand, and the next run goes on with it: %s", problems.ReleaseLink("https://github.com/"+k.Repository, k.main, k.branch))
		k.say("It can do that by itself if you let GitHub Actions create pull requests, in the repository's settings under Actions, General, Workflow permissions. (%v)", err)
		return nil
	}
	if err != nil {
		return err
	}
	k.say("Opened the release request: %s", p.URL)
	return nil
}

// unix is a text as this job writes it: GitHub changes how its lines end once a
// person has edited it.
func unix(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}
