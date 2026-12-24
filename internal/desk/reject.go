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
// person turned it down, its work merged and was reverted, its pull request no
// longer merges, or the problem's branch fails its own checks with it.
type Rejected struct {
	// By is the person, Commit the commit that reverted it, ConflictsWith the
	// commit of the branch that it conflicts with, and Broke the tests or
	// checks of the branch that fail with it. One of them is set.
	By            string    `json:"by,omitempty"`
	Commit        string    `json:"commit,omitempty"`
	ConflictsWith string    `json:"conflictsWith,omitempty"`
	Broke         []string  `json:"broke,omitempty"`
	Reason        string    `json:"reason"`
	At            time.Time `json:"at,omitzero"`
}

// unfit says that the hand-in only stopped fitting in with what the branch
// has by now: they conflict, or something fails with both. It did what its
// task asks for, so it isn't one of the tries that a task has.
func (r *Rejected) unfit() bool {
	return r != nil && (r.ConflictsWith != "" || len(r.Broke) > 0)
}

// rejectedBy is why each hand-in that had passed doesn't count any more, by
// its id. One that stopped fitting in can be turned down as well, or merge all
// the same and be reverted: then that is why.
func rejectedBy(rejections []dataapi.Doc) map[string]*Rejected {
	out := map[string]*Rejected{}
	for _, doc := range rejections {
		if id := str(doc.Data, "handin"); out[id] == nil || out[id].unfit() {
			out[id] = &Rejected{By: str(doc.Data, "by"), Commit: str(doc.Data, "commit"), ConflictsWith: str(doc.Data, "conflictsWith"),
				Broke: strs(doc.Data, "broke"), Reason: str(doc.Data, "reason"), At: bornAt(doc)}
		}
	}
	return out
}

// mover is who took the hand-in's task back to the desk.
func (r *Rejected) mover() *Mover {
	if r.By == "" {
		return &Mover{Holder: MovedByChecker}
	}
	return mover(r.By, "")
}

// TurnedDown is a hand-in that passed and doesn't count any more.
type TurnedDown struct {
	Handin string `json:"handin"`
	Task   string `json:"task"`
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
	reason = strings.TrimSpace(reason)
	switch n := utf8.RuneCountInString(reason); {
	case n == 0:
		return TurnedDown{}, errors.New("say why you turn it down: whoever takes the task next reads it")
	case n > maxWhy:
		return TurnedDown{}, fmt.Errorf("the reason has %d characters, and at most %d fit", n, maxWhy)
	}
	h, err := as.Get(ctx, "handins/"+handin)
	if err != nil {
		return TurnedDown{}, fmt.Errorf("hand-in %s: %w", handin, err)
	}
	task := str(h.Data, "task")
	switch verified, _ := h.Data["verified"].(bool); {
	case str(h.Data, "problem") != problemID:
		return TurnedDown{}, fmt.Errorf("hand-in %s is for problem %s, not %s", handin, str(h.Data, "problem"), problemID)
	case !verified:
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
		onBranch = branchOf(p.Data) != ""
	}
	if s != "open" && !onBranch {
		return TurnedDown{}, fmt.Errorf("task %s is %s, so its hand-ins stand: to take merged work back, revert its pull request, and the checker puts the task back", task, s)
	}
	path := "rejections/" + handin
	at := d.now()
	_, err = as.Commit(ctx, dataapi.BatchWrite{Op: "create", Path: path, Data: map[string]any{"problem": problemID, "task": task, "handin": handin,
		"specHash": str(h.Data, "specHash"), "by": person, "reason": reason, "createdAt": stamp(at)}})
	switch p, _ := conflict(err); {
	case p == path:
		return TurnedDown{}, fmt.Errorf("hand-in %s has been turned down already", handin)
	case status(err) == http.StatusForbidden:
		return TurnedDown{}, fmt.Errorf("%w: only the owner of problem %s and its lockers turn a hand-in down: %w", ErrNotAllowed, problemID, err)
	case err != nil:
		return TurnedDown{}, err
	}
	if onBranch {
		// The desk's own write: a locker may not change the task. If it fails,
		// the checker opens the task when it next looks at the branch.
		_, err = d.Data.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: "tasks/" + task, Data: map[string]any{"status": "open"},
			UpdateMask: []string{"status"}, IfVersion: &t.Version})
		if err != nil && status(err) != http.StatusConflict {
			slog.WarnContext(ctx, "turned down, but its task isn't open yet", "problem", problemID, "task", task, "handin", handin, "err", err)
		}
	}
	d.moved(problemID)
	return TurnedDown{Handin: handin, Task: task, Patch: str(h.Data, "patch"), Rejected: Rejected{By: person, Reason: reason, At: at}}, nil
}

// rejections are the hand-ins on a spec of a task that passed and don't
// count any more, oldest first.
func (d *Desk) rejections(ctx context.Context, task, specHash string) ([]TurnedDown, error) {
	docs, err := d.Data.Query(ctx, query.Query{Collection: "rejections", Where: []query.Filter{{Field: "task", Op: "==", Value: task}}})
	if err != nil {
		return nil, err
	}
	docs = slices.DeleteFunc(docs, func(doc dataapi.Doc) bool { return str(doc.Data, "specHash") != specHash })
	var out []TurnedDown
	for id, r := range rejectedBy(docs) {
		h, err := d.Data.Get(ctx, "handins/"+id)
		if err != nil {
			return nil, err
		}
		out = append(out, TurnedDown{Handin: id, Task: task, Patch: str(h.Data, "patch"), Rejected: *r})
	}
	slices.SortFunc(out, func(x, y TurnedDown) int { return cmp.Or(x.At.Compare(y.At), strings.Compare(x.Handin, y.Handin)) })
	return out, nil
}
