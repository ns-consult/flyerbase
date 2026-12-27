package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A problem's members (docs/problems.md#who-works-on-a-problem). Only its owner
// says who they are.

// Membership is who takes a problem's tasks besides its owner and its house
// agents, and what a call changed about that.
type Membership struct {
	Problem string   `json:"problem"`
	Members []string `json:"members"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	// Stopped are the tasks that those who were removed had, and lost.
	Stopped []string `json:"stopped,omitempty"`
}

// personID is what a person's id looks like: one word, and neither an email
// address nor an agent's name (client:claude-code:alice).
var personID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Members adds people to a problem and takes others off it, as person, whose
// credentials as carries. With neither, it says who they are. Whoever is taken
// off gets no more work, and loses what they have at once. What they handed in
// stays, and is checked like anybody's.
func (d *Desk) Members(ctx context.Context, as Client, person, problemID string, add, remove []string) (Membership, error) {
	if person == "" {
		return Membership{}, fmt.Errorf("%w: naming a problem's members is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	for _, id := range add {
		if !personID.MatchString(id) {
			return Membership{}, fmt.Errorf("%q is no person's id: whoever wants to join signs in on the desk's join page, which shows them theirs", id)
		}
		if slices.Contains(remove, id) {
			return Membership{}, fmt.Errorf("%s can't be added and removed at once", id)
		}
	}
	path := "problems/" + problemID
	var at uint64
	for range tries {
		doc, err := d.problemDoc(ctx, problemID, at)
		if err != nil {
			return Membership{}, err
		}
		p := problemOf(problemID, doc.Data)
		if person != p.owner {
			return Membership{}, fmt.Errorf("%w: only the owner of problem %s names its members", ErrNotAllowed, p.id)
		}
		out := Membership{Problem: p.id, Members: []string{}}
		for _, id := range p.members {
			if slices.Contains(remove, id) {
				out.Removed = append(out.Removed, id)
			} else {
				out.Members = append(out.Members, id)
			}
		}
		for _, id := range add {
			if id != p.owner && !slices.Contains(out.Members, id) {
				out.Members, out.Added = append(out.Members, id), append(out.Added, id)
			}
		}
		if len(out.Added)+len(out.Removed) > 0 {
			res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: path, Data: map[string]any{"members": out.Members},
				UpdateMask: []string{"members"}, IfVersion: ptr(doc.Version)})
			if of, v := conflict(err); of == path && v != 0 {
				at = v // something changed it meanwhile
				continue
			}
			if err != nil {
				return Membership{}, err
			}
			if err := d.shows(ctx, path, res); err != nil {
				return out, err
			}
		}
		// Those who aren't members any more, also if an earlier call removed them and
		// couldn't end what they had.
		if len(remove) > 0 {
			out.Stopped, err = d.stopPeople(ctx, p, slices.DeleteFunc(slices.Clone(remove), func(id string) bool { return id == p.owner }))
		}
		if len(out.Added)+len(out.Removed)+len(out.Stopped) > 0 {
			d.moved(p.id)
		}
		return out, err
	}
	return Membership{}, fmt.Errorf("problem %s kept changing; try again", problemID)
}

// problemDoc reads a problem's document, at version at or a newer one unless that is 0.
func (d *Desk) problemDoc(ctx context.Context, id string, at uint64) (dataapi.Doc, error) {
	var doc dataapi.Doc
	var err error
	if at == 0 {
		doc, err = d.Data.Get(ctx, "problems/"+id)
	} else {
		doc, err = d.Data.GetAt(ctx, "problems/"+id, at)
	}
	if status(err) == 404 {
		return doc, NoProblem(id)
	}
	return doc, err
}

// stopPeople ends the leases that these people and their agents have on a
// problem's tasks, and says which tasks those were.
func (d *Desk) stopPeople(ctx context.Context, p problem, people []string) ([]string, error) {
	docs, err := d.Data.QueryLatest(ctx, ofProblem("leases", p.id)) // one they took a moment ago too
	if err != nil {
		return nil, err
	}
	var stopped []string
	for _, doc := range docs {
		l := d.leaseOf(doc)
		if !slices.Contains(people, l.Holder) {
			continue
		}
		ended, err := d.stopHolder(ctx, l)
		if err != nil {
			return stopped, fmt.Errorf("%s has task %s until its lease ends, or until you remove them once more: %w", l.Holder, l.Task, err)
		}
		if ended {
			stopped = append(stopped, l.Task)
		}
	}
	slices.Sort(stopped)
	return stopped, nil
}

// stopHolder ends a lease of somebody who was removed. It is false if they
// don't have the task any more.
func (d *Desk) stopHolder(ctx context.Context, l Lease) (bool, error) {
	holder, err := l.Holder, error(nil)
	for range tries {
		err = d.end(ctx, l, ReasonRevoked, "", "The problem's owner took you off the problem.", 0, d.now())
		path, v := conflict(err)
		if path != "leases/"+l.Task || v == 0 {
			break
		}
		// They were heard from meanwhile, or gave it back.
		if l, err = d.leaseOn(ctx, l.Task, v); err != nil {
			break
		}
		if l.Holder != holder {
			return false, nil
		}
	}
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNotHolder), status(err) == 404:
		return false, nil
	}
	slog.WarnContext(ctx, "removed from the problem, but the lease goes on", "problem", l.Problem, "task", l.Task, "err", err)
	return false, err
}
