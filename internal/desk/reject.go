package desk

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Turning a hand-in down (#344). The checker says that a hand-in passes its
// task's tests, which is all it can say. Whoever reviews the pull request
// may find that it suits the tests and doesn't do what the task asks for,
// above all when the spec's locker knew that its tests let such fixes
// through. Their no takes the task back to the desk, with the reason.

// Rejected says why a hand-in that had passed doesn't count any more: a
// person turned it down, or two agents did with a test that it fails, its work
// merged and was reverted, its pull request no longer merges, or the problem's
// branch fails its own checks with it, or whoever made it took it back.
type Rejected struct {
	// By is the person, Commit the commit that reverted it, ConflictsWith the
	// commit of the branch that it conflicts with, Broke the tests or checks of
	// the branch that fail with it, and Opinion the version of its task's tests
	// that it fails, where two agents agree on those and the problem's rules turned
	// it down. TakenBack says that it was whoever handed it in. One of them is set.
	By            string    `json:"by,omitempty"`
	Commit        string    `json:"commit,omitempty"`
	ConflictsWith string    `json:"conflictsWith,omitempty"`
	Broke         []string  `json:"broke,omitempty"`
	Opinion       string    `json:"opinion,omitempty"`
	TakenBack     bool      `json:"takenBack,omitempty"`
	Reason        string    `json:"reason"`
	At            time.Time `json:"at,omitzero"`
}

// Unfit says that the hand-in only stopped fitting in with what the branch
// has by now: they conflict, or something fails with both. It did what its
// task asks for, so it isn't one of the tries that a task has.
func (r *Rejected) Unfit() bool {
	return r != nil && (r.ConflictsWith != "" || len(r.Broke) > 0)
}

// rejectedBy is why each hand-in that had passed doesn't count any more, by
// its id. One that stopped fitting in can be turned down as well, or merge all
// the same and be reverted: then that is why.
func rejectedBy(rejections []dataapi.Doc) map[string]*Rejected {
	out := map[string]*Rejected{}
	for _, doc := range rejections {
		takenBack, _ := doc.Data["takenBack"].(bool)
		if id := str(doc.Data, "handin"); out[id] == nil || out[id].Unfit() {
			out[id] = &Rejected{By: str(doc.Data, "by"), Commit: str(doc.Data, "commit"), ConflictsWith: str(doc.Data, "conflictsWith"),
				Broke: strs(doc.Data, "broke"), Opinion: str(doc.Data, "opinion"), TakenBack: takenBack, Reason: str(doc.Data, "reason"), At: bornAt(doc)}
		}
	}
	return out
}

// mover is who took the task of hand-in h back to the desk. One that two agents turned
// down passed other tests than the ones that are locked since, so nobody asks.
func (r *Rejected) mover(h dataapi.Doc) *Mover {
	switch {
	case r.TakenBack:
		return mover(madeBy(h))
	case r.By == "":
		return &Mover{Holder: MovedByChecker}
	}
	return mover(r.By, "")
}

// TurnedDown is a hand-in that passed and doesn't count any more.
type TurnedDown struct {
	Handin  string `json:"handin"`
	Problem string `json:"problem,omitempty"`
	Task    string `json:"task"`
	// Patch is its pull request, which is still open unless someone closed
	// it: the desk doesn't.
	Patch string `json:"patch"`
	Rejected
}

// Reject turns down a hand-in that passed, as person, whose credentials as
// carries: the rules hold that they own the problem or are one of its
// lockers, that the hand-in passed and that its work isn't on the main branch.
// While it is on the problem's own branch, its task is done, and goes back on
// the desk as well.
func (d *Desk) Reject(ctx context.Context, as Client, person, problemID, handin, reason string) (TurnedDown, error) {
	if person == "" {
		return TurnedDown{}, fmt.Errorf("%w: turning a hand-in down is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	reason, err := whyNot(reason, "say why you turn it down")
	if err != nil {
		return TurnedDown{}, err
	}
	h, err := as.Get(ctx, "handins/"+handin)
	if err != nil {
		return TurnedDown{}, fmt.Errorf("hand-in %s: %w", handin, err)
	}
	if p := str(h.Data, "problem"); p != problemID {
		return TurnedDown{}, fmt.Errorf("hand-in %s is for problem %s, not %s", handin, p, problemID)
	}
	return d.turnDown(ctx, as, h, Rejected{By: person, Reason: reason}, fmt.Sprintf("only the owner of problem %s and its lockers turn a hand-in down", problemID))
}

// TakeBack takes back a hand-in that passed, as c, who made it and whose credentials as
// carries: they found a fault in it that its tests don't show. It is possible for as long
// as a person could turn it down, and does the same to its task.
func (d *Desk) TakeBack(ctx context.Context, as Client, c Caller, handin, reason string) (TurnedDown, error) {
	reason, err := whyNot(reason, "say why you take it back")
	if err != nil {
		return TurnedDown{}, err
	}
	h, err := as.Get(ctx, "handins/"+handin)
	if err != nil {
		return TurnedDown{}, fmt.Errorf("hand-in %s: %w", handin, err)
	}
	const only = "only whoever handed it in takes a change back"
	if c.Agent != "" && str(h.Data, "agent") != c.Agent || str(h.Data, "author") != c.Person {
		return TurnedDown{}, fmt.Errorf("%w: %s, and hand-in %s isn't yours", ErrNotAllowed, only, handin)
	}
	return d.turnDown(ctx, as, h, Rejected{TakenBack: true, Reason: reason}, only)
}

// whyNot is the reason for a no, which has to be there: otherwise ask says so.
func whyNot(reason, ask string) (string, error) {
	reason = strings.TrimSpace(reason)
	switch n := utf8.RuneCountInString(reason); {
	case n == 0:
		return "", errors.New(ask + ": whoever takes the task next reads it")
	case n > maxWhy:
		return "", fmt.Errorf("the reason has %d characters, and at most %d fit", n, maxWhy)
	}
	return reason, nil
}

// turnDown records that hand-in h, which has passed, doesn't count any more, and puts its
// task back on the desk. only says who may, for whoever may not.
func (d *Desk) turnDown(ctx context.Context, as Client, h dataapi.Doc, no Rejected, only string) (TurnedDown, error) {
	handin, task, problemID := lastSegment(h.Path), str(h.Data, "task"), str(h.Data, "problem")
	if verified, _ := h.Data["verified"].(bool); !verified {
		return TurnedDown{}, fmt.Errorf("hand-in %s hasn't passed the checker, so there is nothing to turn down", handin)
	}
	t, err := as.Get(ctx, "tasks/"+task)
	if err != nil {
		return TurnedDown{}, fmt.Errorf("task %s: %w", task, err)
	}
	s := str(t.Data, "status")
	onBranch := false
	if s == "done" && str(t.Data, "released") == "" {
		p, err := as.Get(ctx, "problems/"+problemID)
		if err != nil {
			return TurnedDown{}, fmt.Errorf("problem %s: %w", problemID, err)
		}
		onBranch = awaitsRelease(t, branchOf(p.Data))
	}
	if s != "open" && !onBranch {
		return TurnedDown{}, fmt.Errorf("task %s is %s, so its hand-ins stand: to take merged work back, revert its pull request, and the checker puts the task back", task, s)
	}
	no.At = d.now()
	write := rejection(h, no)
	_, err = as.Commit(ctx, write)
	switch p, _ := conflict(err); {
	case p == write.Path:
		return TurnedDown{}, fmt.Errorf("hand-in %s has been turned down already", handin)
	case status(err) == http.StatusForbidden:
		return TurnedDown{}, fmt.Errorf("%w: %s: %w", ErrNotAllowed, only, err)
	case err != nil:
		return TurnedDown{}, err
	}
	if onBranch {
		d.reopen(ctx, problemID, t)
	}
	d.moved(problemID)
	return turnedDown(h, no), nil
}

// turnedDown is a hand-in that doesn't count any more, for the reason in r.
func turnedDown(h dataapi.Doc, r Rejected) TurnedDown {
	return TurnedDown{Handin: lastSegment(h.Path), Problem: str(h.Data, "problem"), Task: str(h.Data, "task"), Patch: str(h.Data, "patch"), Rejected: r}
}

// rejection is what a person writes to turn a hand-in down, whoever made it to take it
// back, or the desk where two agents turn it down.
func rejection(h dataapi.Doc, r Rejected) dataapi.BatchWrite {
	id := lastSegment(h.Path)
	data := map[string]any{"problem": str(h.Data, "problem"), "task": str(h.Data, "task"), "handin": id,
		"specHash": str(h.Data, "specHash"), "reason": r.Reason, "createdAt": stamp(r.At)}
	switch {
	case r.Opinion != "":
		data["opinion"] = r.Opinion
	case r.TakenBack:
		data["takenBack"] = true
	default:
		data["by"] = r.By
	}
	return dataapi.BatchWrite{Op: "create", Path: "rejections/" + id, Data: data}
}

// reopen puts a task back on the desk that was done with work on the problem's
// branch, once that doesn't count any more. The desk writes it itself, since a
// locker may not change a task. If that fails, the checker opens the task when it
// next looks at the branch.
func (d *Desk) reopen(ctx context.Context, problemID string, task dataapi.Doc) {
	_, err := d.Data.Commit(ctx, opens(task))
	if err != nil && status(err) != http.StatusConflict {
		slog.WarnContext(ctx, "its change doesn't count any more, but the task isn't open yet", "problem", problemID, "task", lastSegment(task.Path), "err", err)
	}
}

// opens is what the desk writes to put a task back that is done.
func opens(task dataapi.Doc) dataapi.BatchWrite {
	return dataapi.BatchWrite{Op: "update", Path: task.Path, Data: map[string]any{"status": "open"}, UpdateMask: []string{"status"}, IfVersion: &task.Version}
}

// sentBack is what becomes of the changes that tests were brought against once
// those are locked.
type sentBack struct {
	// down are the changes that the lock turns down, since they count until then
	// and fail the tests, and writes what records that.
	down   []TurnedDown
	writes []dataapi.BatchWrite
	// done are the tasks that are done with one of them, and go back on the desk.
	done []dataapi.Doc
}

// sendsBack says what a lock on tests that were brought against changes does to
// those, where no says who turns them down and when. A lock that would lose work is
// refused: the change is on the main branch by now, or another one has passed
// instead.
func (d *Desk) sendsBack(ctx context.Context, b *board, problemID string, against []card, no Rejected) (sentBack, error) {
	var out sentBack
	if len(against) == 0 {
		return out, nil
	}
	branch, err := d.CollectsOn(ctx, problemID)
	if err != nil {
		return sentBack{}, err
	}
	of := func(task dataapi.Doc, newest bool) bool {
		return newest && slices.ContainsFunc(against, func(c card) bool { return c.task == lastSegment(task.Path) })
	}
	passed, err := d.passed(ctx, problemID, of)
	if err != nil {
		return sentBack{}, err
	}
	readings, err := d.readings(ctx, b, problemID)
	if err != nil {
		return sentBack{}, err
	}
	for _, c := range against {
		task := b.tasks[c.task]
		switch s := str(task.Data, "status"); {
		case awaitsRelease(task, branch):
			out.done = append(out.done, task)
		case s == "closed":
			return sentBack{}, fmt.Errorf("task %s is closed, so nobody makes another change for it: open it again first, or leave card %s", c.task, c.id)
		case s != "open":
			return sentBack{}, fmt.Errorf("the work on task %s is on the main branch already: add an item for what the tests on card %s show", c.task, c.id)
		}
		counts := slices.DeleteFunc(slices.Clone(passed), func(h Passed) bool { return h.Rejected != nil || lastSegment(h.Task.Path) != c.task })
		if len(counts) == 0 {
			continue // it was turned down before
		}
		handin := str(b.specs[c.spec].Data, "against")
		i := slices.IndexFunc(counts, func(h Passed) bool { return lastSegment(h.Handin.Path) == handin })
		if i < 0 {
			return sentBack{}, fmt.Errorf("another change has passed for task %s since, hand-in %s, and nobody has tried the tests on card %s with it: turn that one down first, if it is wrong as well",
				c.task, lastSegment(counts[0].Handin.Path), c.id)
		}
		why := "It fails tests that an agent brought against it."
		for _, r := range readings[handin] {
			if r.Test != nil && r.Test.Spec == c.spec {
				why = "It fails tests that an agent brought with its objection"
				if o := r.Test.Opinion; o != nil && o.Agrees {
					why += ", and another agent agrees with them"
				}
				why += ": " + r.Says
			}
		}
		no.Reason = head(why, maxWhy-1)
		out.down, out.writes = append(out.down, turnedDown(counts[i].Handin, no)), append(out.writes, rejection(counts[i].Handin, no))
	}
	return out, nil
}

// Line are the hashes of a version of a task's tests and of those that it adds to,
// the newest first: what a person found wrong with a change that passed one of them
// is still wrong. The checker asks it with its own credentials.
func (d *Desk) Line(ctx context.Context, spec dataapi.Doc) ([]string, error) {
	out := []string{str(spec.Data, "hash")}
	for str(spec.Data, "adds") != "" {
		var err error
		if spec, err = d.Data.Get(ctx, "specs/"+str(spec.Data, "adds")); err != nil {
			return nil, err
		}
		out = append(out, str(spec.Data, "hash"))
	}
	return out, nil
}

// rejections are the hand-ins that passed a version of a task's tests, or one
// that it adds to, and don't count any more, oldest first.
func (d *Desk) rejections(ctx context.Context, task string, spec dataapi.Doc) ([]TurnedDown, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "rejections", Where: []query.Filter{{Field: "task", Op: "==", Value: task}}})
	if err != nil || len(docs) == 0 {
		return nil, err
	}
	hashes := []string{}
	if spec.Path != "" { // or else the item goes by its own words, which don't change
		if hashes, err = d.Line(ctx, spec); err != nil {
			return nil, err
		}
	}
	docs = slices.DeleteFunc(docs, func(doc dataapi.Doc) bool {
		return spec.Path != "" && !slices.Contains(hashes, str(doc.Data, "specHash"))
	})
	var out []TurnedDown
	for id, r := range rejectedBy(docs) {
		h, err := d.Data.Get(ctx, "handins/"+id)
		if err != nil {
			return nil, err
		}
		out = append(out, turnedDown(h, *r))
	}
	slices.SortFunc(out, func(x, y TurnedDown) int { return cmp.Or(x.At.Compare(y.At), strings.Compare(x.Handin, y.Handin)) })
	return out, nil
}
