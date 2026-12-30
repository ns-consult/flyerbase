package desk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Letting a change that waits on the problem's branch (#337). Everybody's agents start
// from that branch, and run what is there on their people's machines. So a problem with
// holdMembers has what a member did wait until its owner has looked at it: the desk
// leaves it out of the list that the job in the repository goes by.
//
// So does every change that an agent has shown to let something through that should
// be refused, whoever made it, until a second agent or a person has weighed that. It
// leaves the branch as well if it is there already, and no release brings it meanwhile.

// Hold is why a change waits for the problem's owner: whose work it is, or what an
// agent has shown to be wrong with it.
type Hold struct {
	// Maker is the member who made the change, with an agent or without, if one did.
	Maker string `json:"maker,omitempty"`
	// Writers are the members who wrote some of the tests that it brings along.
	Writers []string `json:"writers,omitempty"`
	// Fault is what it lets through that should be refused, the newest such finding.
	Fault *Fault `json:"fault,omitempty"`

	cards []string // of all the tests that show one
}

// members says that the change, or some of its tests, are a member's.
func (h *Hold) members() bool { return h != nil && (h.Maker != "" || len(h.Writers) > 0) }

// Fault is what an agent that read a change says that it lets through, and what the
// checker saw of the test that shows it.
type Fault struct {
	Handin string    `json:"handin"`
	Agent  string    `json:"agent"`
	Model  string    `json:"model,omitempty"`
	Says   string    `json:"says"`
	Card   string    `json:"card"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// lets is how an agent begins what it says of a change that lets something through.
// These are words and no field, so that command lines from before can say it too.
const lets = "lets in:"

// letsIn says that what an agent has against a change is that it lets something
// through that should be refused.
func letsIn(objects bool, says string) bool {
	return objects && len(says) >= len(lets) && strings.EqualFold(says[:len(lets)], lets)
}

// faults is what keeps a task's change off the problem's branch and out of a release
// whoever made it, or nil. Only what a test shows does, and only until a second agent
// or an owner of the problem has weighed it.
func (b *board) faults(p problem, ts TaskStatus) *Hold {
	if p.branch == "" || ts.passing == nil || ts.Released != nil {
		return nil
	}
	var h *Hold
	id := lastSegment(ts.passing.Path)
	for _, r := range b.readings[id] {
		if !r.LetsIn || !r.shown() || r.Test.Opinion != nil || b.admitted[harmless(id, r.Test.Card)] != nil {
			continue
		}
		if h == nil {
			h = &Hold{}
		}
		if h.cards = append(h.cards, r.Test.Card); h.Fault == nil || r.At.After(h.Fault.At) {
			h.Fault = &Fault{Handin: id, Agent: r.Agent, Model: r.Model, Says: r.Says, Card: r.Test.Card, Detail: r.Test.Detail, At: r.At}
		}
	}
	return h
}

// harmless is the id of a person's yes to a hand-in although the tests with this card
// show that it lets something through. It is for those alone: neither a yes from before
// they came nor one to other tests counts for it.
func harmless(handin, card string) string { return handin + "-" + card }

// letOn is the newest yes to a hand-in, or nil.
func (b *board) letOn(handin string) *Approved {
	out := b.admitted[handin]
	for _, r := range b.readings[handin] {
		if r.Test == nil {
			continue
		}
		if a := b.admitted[harmless(handin, r.Test.Card)]; a != nil && (out == nil || a.At.After(out.At)) {
			out = a
		}
	}
	return out
}

// hold is why a task's change that passed waits for the problem's owner before it goes
// on the problem's branch, or nil if it doesn't.
func (b *board) hold(p problem, ts TaskStatus) *Hold {
	h, faults := b.holdMembers(p, ts), b.faults(p, ts)
	if h == nil || faults == nil {
		return cmp.Or(h, faults)
	}
	h.Fault, h.cards = faults.Fault, faults.cards
	return h
}

// holdMembers is whose work a member's change is that waits. One that is on the branch
// already stays: the desk's list would take it off otherwise.
func (b *board) holdMembers(p problem, ts TaskStatus) *Hold {
	if !p.holdMembers || ts.passing == nil {
		return nil
	}
	if id := lastSegment(ts.passing.Path); b.admitted[id] != nil || b.branch.Has(id) {
		return nil
	}
	theirs := func(person string) bool { return person != "" && !p.owns(person) }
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
	return p.holdMembers && w != "" && !p.owns(w)
}

// onlyRead tells an agent what to do with something of a member's that the problem's
// owner has yet to look at. The agent's machine may have a network, and sign-ins on it.
const onlyRead = "a member did, and the problem's owner hasn't looked at it yet. So read it, and run it only in a sandbox that has no network and can't read your sign-ins. Without one, don't run it, and say so"

// admissions are the yeses of a problem's owner to members' changes, by the hand-in's id,
// and to what an agent has shown to let something through, as harmless names them.
func (d *Desk) admissions(ctx context.Context, problemID string) (map[string]*Approved, error) {
	docs, err := d.byProblem(ctx, "admissions", problemID)
	if err != nil {
		return nil, err
	}
	out := map[string]*Approved{}
	for _, doc := range docs {
		out[lastSegment(doc.Path)] = &Approved{By: str(doc.Data, "by"), At: bornAt(doc)}
	}
	return out, nil
}

// toLetOn is what a change needs that is held.
func toLetOn(ts TaskStatus, p problem, now time.Time) []Attention {
	if ts.Hold.Fault != nil {
		return toWeigh(ts, p, now)
	}
	return toAdmit(ts, p)
}

// FaultWithin is how long a second agent has to weigh what a change lets through,
// before it is a person's turn.
const FaultWithin = time.Hour

// toWeigh is what a change needs that an agent has shown to let something through.
func toWeigh(ts TaskStatus, p problem, now time.Time) []Attention {
	f, pull := ts.Hold.Fault, str(ts.passing.Data, "patch")
	a := Attention{Reason: NeedsFaultWeighed, Pull: pull,
		Detail: fmt.Sprintf("Its change passed every check, but a test that an agent brought shows that it lets something through. So it stays off %s, and no release brings it, until somebody has weighed that. The agent says: %s", p.branch, clip(f.Says)),
		Fix: fmt.Sprintf("Look at the test: flyerbase desk card -card %s. If the task asks for what it checks, lock those tests, which turns the change down. If it is no harm, let the change on: flyerbase desk admit -problem %s %s",
			f.Card, p.id, ts.Task)}
	if p.getsRead() && ts.Agreed < maxAgreed && now.Sub(f.At) < FaultWithin {
		a.Turn = TurnJudge
	}
	a.ReadFirst, a.Coverage = ts.verdict.toReview(pull)
	return []Attention{a}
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
// changes that wait, a member's or one that an agent has shown to let something
// through, and lets them on the problem's branch. A yes is for one hand-in,
// at the commit that passed. It does all of them or none, and none if there is
// something new to see on one. There is no taking it back: whoever thinks better of it
// turns the change down.
func (d *Desk) Admit(ctx context.Context, as Client, person, problemID string, seen []Seen) (Admissions, error) {
	if person == "" {
		return Admissions{}, fmt.Errorf("%w: letting a change on the branch is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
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
	case !p.owns(person):
		return Admissions{}, fmt.Errorf("%w: only the owner of problem %s lets changes that wait on its branch", ErrNotAllowed, p.id)
	case p.branch == "":
		return Admissions{}, fmt.Errorf("no change waits for anyone on problem %s: its file names no branch", p.id)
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
		var ids []string
		if c.Hold.members() {
			ids = append(ids, c.Handin)
		}
		for _, card := range c.Hold.cards {
			ids = append(ids, harmless(c.Handin, card))
		}
		for _, id := range ids {
			writes = append(writes, dataapi.BatchWrite{Op: "create", Path: "admissions/" + id,
				Data: map[string]any{"problem": p.id, "task": c.Task, "handin": c.Handin, "by": person, "createdAt": stamp(now)}})
		}
	}
	res, err := as.Commit(ctx, writes...)
	if path, _ := conflict(err); strings.HasPrefix(path, "admissions/") {
		return Admissions{}, fmt.Errorf("hand-in %s has had your yes in the meantime. Look at the changes again", lastSegment(path))
	}
	if status(err) == http.StatusForbidden {
		return Admissions{}, fmt.Errorf("%w: only the owner of problem %s lets changes that wait on its branch, and only what passed: %w", ErrNotAllowed, p.id, err)
	}
	if err != nil {
		return Admissions{}, err
	}
	d.moved(p.id)
	return out, d.shows(ctx, writes[0].Path, res)
}
