package desk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Approving a release (#672). What passed collects on the problem's branch. From
// there to the main branch it takes the word of the problem's owner, who can see
// what each change does, and the desk writes that down for one change or for many at
// once. The desk has no access to the repository: a job there asks it what is
// approved, and takes that to the main branch, if the repository lets it.

// Approved is the yes of a problem's owner to a release with a change.
type Approved struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// TakenBack is how a change that had got to the main branch came off it again: a commit
// there took a release back that had brought it along with others.
type TakenBack struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	// Reason is what that commit says about why, if it says anything.
	Reason string `json:"reason,omitempty"`
}

// Seen is a change that the owner of a problem has looked at.
type Seen struct {
	Handin string `json:"handin" jsonschema:"the change's hand-in, from desk_changes"`
	View   string `json:"view,omitempty" jsonschema:"what desk_changes gave as its view when you looked at it, to approve it"`
}

// Approvals say where some of a problem's changes stand once its owner has said
// something about them.
type Approvals struct {
	Problem string `json:"problem"`
	// Changes are those that they named, and the other approved ones that can't go
	// out because of that.
	Changes []Approval `json:"changes"`
}

// Approval is whether the next release takes a change.
type Approval struct {
	Task   string `json:"task"`
	Handin string `json:"handin"`
	// Approved is the owner's yes, unless they took it back.
	Approved *Approved `json:"approved,omitempty"`
	// Waits are the tasks whose changes it doesn't merge without and that don't go
	// out: they aren't approved, or wait for one that isn't, or are held back.
	Waits []string `json:"waits,omitempty"`
}

// maxApprove is how many changes a person says something about at once.
const maxApprove = 100

// approvals are the changes that a problem's owner has approved, and those that the
// main branch took back, by the hand-in's id. What was said last of one counts, by the
// log: a release that is taken back takes the yes to it along.
func (d *Desk) approvals(ctx context.Context, problemID string) (map[string]*Approved, map[string]*TakenBack, error) {
	docs, err := d.byProblem(ctx, "releaseApprovals", problemID)
	if err != nil {
		return nil, nil, err
	}
	said, took := map[string]dataapi.Doc{}, map[string]dataapi.Doc{}
	keep := func(last map[string]dataapi.Doc, doc dataapi.Doc) {
		id := str(doc.Data, "handin")
		if was, ok := last[id]; !ok || newer(bornAt(doc), doc.Version, bornAt(was), was.Version) {
			last[id] = doc
		}
	}
	for _, doc := range docs {
		if keep(said, doc); str(doc.Data, "commit") != "" {
			keep(took, doc)
		}
	}
	approved, back := map[string]*Approved{}, map[string]*TakenBack{}
	for id, doc := range said {
		if yes, _ := doc.Data["approved"].(bool); yes {
			approved[id] = &Approved{By: str(doc.Data, "by"), At: bornAt(doc)}
		}
	}
	for id, doc := range took {
		back[id] = &TakenBack{Commit: str(doc.Data, "commit"), At: bornAt(doc), Reason: str(doc.Data, "reason")}
	}
	return approved, back, nil
}

// view names what a person can know of a change before they approve it: the
// hand-in, which stays at the commit that passed, the changes that it doesn't merge
// without, what its tests let through, what agents say that read it, whether the main
// branch had it and took it back, what somebody misses who saw its demo, and the risky areas that it touches, which a newer
// desk can see more of. A yes is for that, and not for what comes to light after they
// looked.
func (c Change) view() string {
	needs := slices.Clone(c.Needs)
	slices.Sort(needs)
	about := []any{c.Handin, needs, c.Gap, c.Readings, c.TakenBack, c.Touches}
	if c.Answer != nil && !c.Answer.Fits {
		about = append(about, c.Answer)
	}
	b, _ := json.Marshal(about) // these always marshal
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// waits says for each approved change, by its task, which of those that it doesn't
// merge without don't go out themselves. One that isn't among the changes any more is
// on the main branch, or else the job in the repository finds that out.
func waits(changes []Change) map[string][]string {
	stays, out := map[string]bool{}, map[string][]string{}
	for _, c := range changes {
		stays[c.Task] = c.Approved == nil || c.Held != ""
	}
	for more := true; more; {
		more = false
		for _, c := range changes {
			if c.Approved == nil {
				continue
			}
			var on []string
			for _, task := range c.Needs {
				if stays[task] {
					on = append(on, task)
				}
			}
			if len(on) > len(out[c.Task]) {
				out[c.Task], stays[c.Task], more = on, true, true
			}
		}
	}
	return out
}

// Approve writes down that person, whose credentials as carries, approves a release
// with the changes that they have seen, or takes that back. The rules hold that they
// own the problem, that each change passed its check, and that no release has taken
// it yet. It does all of them or none: when there is something new to see on one of
// them, or it doesn't merge without one that they haven't approved, it says so.
func (d *Desk) Approve(ctx context.Context, as Client, person, problemID string, seen []Seen, takeBack bool) (Approvals, error) {
	if person == "" {
		return Approvals{}, fmt.Errorf("%w: approving a release is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	switch n := len(seen); {
	case n == 0:
		return Approvals{}, errors.New("name at least one change, by its hand-in: desk_changes lists them")
	case n > maxApprove:
		return Approvals{}, fmt.Errorf("those are %d changes, and at most %d go at once", n, maxApprove)
	}
	p, err := d.problem(ctx, problemID)
	switch {
	case err != nil:
		return Approvals{}, err
	case !p.owns(person):
		return Approvals{}, fmt.Errorf("%w: only the owner of problem %s approves its releases", ErrNotAllowed, p.id)
	case p.branch == "":
		return Approvals{}, fmt.Errorf("problem %s names no branch for its finished work, so each change goes to the main branch when a person merges its pull request", p.id)
	}
	is, err := d.Changes(ctx, as, Caller{Person: person}, problemID)
	if err != nil {
		return Approvals{}, err
	}
	if !is.Releases && !takeBack {
		return Approvals{}, fmt.Errorf("nothing in the repository takes what you approve to the main branch: the job that keeps %s up to date isn't told to. To release it, merge a pull request from there", p.branch)
	}

	now := d.now()
	of, about := map[string]int{}, map[string]bool{} // the change of each task, and those that this is about
	for i, c := range is.Changes {
		of[c.Task] = i
	}
	var writes []dataapi.BatchWrite
	for _, s := range seen {
		i := slices.IndexFunc(is.Changes, func(c Change) bool { return c.Handin == s.Handin })
		if i < 0 {
			return Approvals{}, fmt.Errorf("hand-in %s doesn't wait for a release: it was released, turned down or taken off since you looked, or never passed. Look at the changes again", s.Handin)
		}
		c := &is.Changes[i]
		about[c.Task] = true
		if (c.Approved != nil) != takeBack {
			continue // they said so before
		}
		if !takeBack && s.View != c.View {
			return Approvals{}, fmt.Errorf("there is something new to see on the change for task %s since you looked, such as what an agent says that read it. Look at it again before you approve it", c.Task)
		}
		if c.Approved = nil; !takeBack {
			c.Approved = &Approved{By: person, At: now}
		}
		writes = append(writes, dataapi.BatchWrite{Op: "create", Path: fmt.Sprintf("releaseApprovals/%s-%d", c.Handin, now.UnixNano()),
			Data: map[string]any{"problem": p.id, "task": c.Task, "handin": c.Handin, "approved": !takeBack, "by": person, "createdAt": stamp(now)}})
	}
	for _, c := range is.Changes {
		for _, need := range c.Needs {
			if i, there := of[need]; !takeBack && about[c.Task] && there && is.Changes[i].Approved == nil {
				return Approvals{}, fmt.Errorf("the change for task %s doesn't merge without the one for %s, which you haven't approved: approve both, or neither", c.Task, need)
			}
		}
	}
	if len(writes) > 0 {
		res, err := as.Commit(ctx, writes...)
		if status(err) == http.StatusForbidden {
			return Approvals{}, fmt.Errorf("%w: only the owner of problem %s approves its releases, and only what no release has taken yet: %w", ErrNotAllowed, p.id, err)
		}
		if err != nil {
			return Approvals{}, err
		}
		d.moved(p.id)
		if err := d.shows(ctx, writes[0].Path, res); err != nil {
			return Approvals{}, err
		}
	}

	out, on := Approvals{Problem: p.id, Changes: []Approval{}}, waits(is.Changes)
	for _, c := range is.Changes {
		if about[c.Task] || takeBack && len(on[c.Task]) > 0 {
			out.Changes = append(out.Changes, Approval{Task: c.Task, Handin: c.Handin, Approved: c.Approved, Waits: on[c.Task]})
		}
	}
	return out, nil
}
