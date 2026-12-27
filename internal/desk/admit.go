package desk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Letting a member's change on the problem's branch (#337). Everybody's agents start
// from that branch, and run what is there on their people's machines. So a problem with
// holdMembers has what a member did wait until its owner has looked at it: the desk
// leaves it out of the list that the job in the repository goes by.

// Hold is whose work a change is that waits for the problem's owner.
type Hold struct {
	// Maker is the member who made the change, with an agent or without, if one did.
	Maker string `json:"maker,omitempty"`
	// Writers are the members who wrote some of the tests that it brings along.
	Writers []string `json:"writers,omitempty"`
}

// hold is why a task's change that passed waits for the problem's owner before it goes
// on the problem's branch, or nil if it doesn't. One that is there already stays: the
// desk's list would take it off otherwise.
func (b *board) hold(p problem, ts TaskStatus) *Hold {
	if !p.holdMembers || ts.passing == nil {
		return nil
	}
	if id := lastSegment(ts.passing.Path); b.admitted[id] != nil || b.branch.Has(id) {
		return nil
	}
	theirs := func(person string) bool { return person != "" && person != p.owner }
	var h Hold
	if maker := str(ts.passing.Data, "author"); theirs(maker) {
		h.Maker = maker
	}
	for spec, ok := b.specs[ts.Spec]; ok; spec, ok = b.specs[str(spec.Data, "adds")] {
		if w := str(spec.Data, "writer"); theirs(w) && !slices.Contains(h.Writers, w) {
			h.Writers = append(h.Writers, w)
		}
	}
	if h.Maker == "" && len(h.Writers) == 0 {
		return nil
	}
	return &h
}

// unseenTests says that a member wrote a version of a task's tests, on a problem whose
// owner looks at what members do before it reaches other people's agents. Then no rule
// makes them the task's own: a person's lock does.
func (p problem) unseenTests(spec dataapi.Doc) bool {
	w := str(spec.Data, "writer")
	return p.holdMembers && w != "" && w != p.owner
}

// onlyRead tells an agent what to do with something of a member's that the problem's
// owner has yet to look at. The agent's machine may have a network, and sign-ins on it.
const onlyRead = "a member did, and the problem's owner hasn't looked at it yet. So read it, and run it only in a sandbox that has no network and can't read your sign-ins. Without one, don't run it, and say so"

// admissions are the yeses of a problem's owner to members' changes, by the hand-in's id.
func (d *Desk) admissions(ctx context.Context, problemID string) (map[string]*Approved, error) {
	docs, err := d.byProblem(ctx, "admissions", problemID)
	if err != nil {
		return nil, err
	}
	out := map[string]*Approved{}
	for _, doc := range docs {
		out[str(doc.Data, "handin")] = &Approved{By: str(doc.Data, "by"), At: bornAt(doc)}
	}
	return out, nil
}

// toAdmit is what a member's change needs that passed: a look by the problem's owner,
// who lets it on the branch or turns it down.
func toAdmit(ts TaskStatus, p problem) []Attention {
	pull := str(ts.passing.Data, "patch")
	what := "brings tests that " + strings.Join(ts.Hold.Writers, " and ") + " wrote"
	if ts.Hold.Maker != "" {
		what = "is by " + ts.Hold.Maker
	}
	a := Attention{Reason: NeedsLook, Pull: pull,
		Detail: fmt.Sprintf("Its change passed every check. It %s, so it waits for the problem's owner to look at it before it goes on %s, where everybody's agents start from it.", what, p.branch),
		Fix: fmt.Sprintf("Look at %s, and at what this shows, then let it on: flyerbase desk admit -problem %s %s. Or turn it down: flyerbase desk reject -problem %s -task %s -why REASON",
			pull, p.id, ts.Task, p.id, ts.Task)}
	a.ReadFirst, a.Coverage = ts.verdict.toReview(pull)
	if rs := ts.read(); len(rs) > 0 && rs[0].Objects {
		a.Detail += " An agent that read it objects: " + clip(rs[0].Says)
		if r := rs[0]; r.shown() {
			a.Fix += fmt.Sprintf(". If the task asks for what the agent's tests check, which flyerbase desk card -card %s shows, lock those instead, which turns the change down as well", r.Test.Card)
		}
	}
	return []Attention{a}
}

// Admissions are the changes that a problem's owner let on its branch.
type Admissions struct {
	Problem string      `json:"problem"`
	Changes []Admission `json:"changes"`
}

// Admission is the yes to one change.
type Admission struct {
	Task     string   `json:"task"`
	Handin   string   `json:"handin"`
	Admitted Approved `json:"admitted"`
}

// Admit writes down that person, whose credentials as carries, has looked at these
// changes of members and lets them on the problem's branch. A yes is for one hand-in,
// at the commit that passed. It does all of them or none, and none if there is
// something new to see on one. There is no taking it back: whoever thinks better of it
// turns the change down.
func (d *Desk) Admit(ctx context.Context, as Client, person, problemID string, seen []Seen) (Admissions, error) {
	if person == "" {
		return Admissions{}, fmt.Errorf("%w: letting a member's change on the branch is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	switch n := len(seen); {
	case n == 0:
		return Admissions{}, errors.New("name at least one change, by its hand-in: desk_changes lists those that wait, under waiting")
	case n > maxApprove:
		return Admissions{}, fmt.Errorf("those are %d changes, and at most %d go at once", n, maxApprove)
	}
	p, err := d.problem(ctx, problemID)
	switch {
	case err != nil:
		return Admissions{}, err
	case person != p.owner:
		return Admissions{}, fmt.Errorf("%w: only the owner of problem %s lets members' changes on its branch", ErrNotAllowed, p.id)
	case !p.holdMembers:
		return Admissions{}, fmt.Errorf("members' changes don't wait for anyone on problem %s: its file doesn't set holdMembers", p.id)
	}
	is, err := d.Changes(ctx, as, Caller{Person: person}, problemID)
	if err != nil {
		return Admissions{}, err
	}
	now := d.now()
	out := Admissions{Problem: p.id, Changes: []Admission{}}
	var writes []dataapi.BatchWrite
	for _, s := range seen {
		i := slices.IndexFunc(is.Waiting, func(c Change) bool { return c.Handin == s.Handin })
		if i < 0 {
			return Admissions{}, fmt.Errorf("hand-in %s doesn't wait for your yes: you gave it already, it was turned down since you looked, or it never passed. Look at the changes again", s.Handin)
		}
		c := is.Waiting[i]
		if s.View != c.View {
			return Admissions{}, fmt.Errorf("there is something new to see on the change for task %s since you looked, such as what an agent says that read it. Look at it again before you let it on %s", c.Task, p.branch)
		}
		if slices.ContainsFunc(out.Changes, func(a Admission) bool { return a.Handin == c.Handin }) {
			continue // named twice
		}
		out.Changes = append(out.Changes, Admission{Task: c.Task, Handin: c.Handin, Admitted: Approved{By: person, At: now}})
		writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "admissions/" + c.Handin,
			Data: map[string]any{"problem": p.id, "task": c.Task, "handin": c.Handin, "by": person, "createdAt": stamp(now)}})
	}
	res, err := as.Commit(ctx, writes...)
	if path, _ := conflict(err); strings.HasPrefix(path, "admissions/") {
		return Admissions{}, fmt.Errorf("hand-in %s has had your yes in the meantime. Look at the changes again", lastSegment(path))
	}
	if status(err) == http.StatusForbidden {
		return Admissions{}, fmt.Errorf("%w: only the owner of problem %s lets members' changes on its branch, and only what passed: %w", ErrNotAllowed, p.id, err)
	}
	if err != nil {
		return Admissions{}, err
	}
	d.moved(p.id)
	return out, d.shows(ctx, writes[0].Path, res)
}
