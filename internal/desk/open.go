package desk

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// Opening a problem (#347): a repository describes a problem in a file
// beside its tasks, and a person opens it as themselves. The file names no
// one: whoever opens the problem owns it and is its first locker. Opening
// it again brings the problem up to date with the file.

// openFields are the fields of a problem that its file sets and its owner
// may change, in the order Opened lists them.
var openFields = []string{"title", "description", "visibility", "houseAgents", "maxLeases", "maxAttempts", "budget", "budgetPer", "budgetCounts", "lockAfterAttacks", "closeGaps", "branch", "holdMembers", "epics"}

// Opened is a problem brought up to date with its file.
type Opened struct {
	Problem string `json:"problem"`
	Title   string `json:"title"`
	// New says the problem was opened, and Changed names the fields that
	// changed on one that was open already.
	New     bool     `json:"new,omitempty"`
	Changed []string `json:"changed,omitempty"`
	// Checked says nothing was written: New and Changed say what would be.
	Checked bool `json:"checked,omitempty"`
}

// Open opens the problem a problem file describes, as person, whose
// credentials as carries, or brings it up to date with the file if person
// owns it already. Its members and lockers stay as they are. With check, it
// only says what it would do.
func (d *Desk) Open(ctx context.Context, as Client, person, file string, check bool) (Opened, error) {
	if person == "" {
		return Opened{}, fmt.Errorf("%w: opening a problem is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	p, err := problems.ParseProblem(problems.ProblemFile, []byte(file))
	if err != nil {
		return Opened{}, err
	}
	path := "problems/" + p.Metadata.Name
	out, err := d.open(ctx, as, person, p, check)
	if at, v := conflict(err); at == path {
		// It was opened or changed a moment ago, and the projection hadn't
		// shown it yet.
		if _, err := d.Data.GetAt(ctx, path, v); err != nil {
			return Opened{}, err
		}
		out, err = d.open(ctx, as, person, p, check)
	}
	return out, err
}

func (d *Desk) open(ctx context.Context, as Client, person string, p problems.Problem, check bool) (Opened, error) {
	path, want := "problems/"+p.Metadata.Name, problemFields(p.Spec)
	out := Opened{Problem: p.Metadata.Name, Title: p.Spec.Title, Checked: check}
	have, err := d.Data.Get(ctx, path)
	if err != nil && status(err) != 404 {
		return Opened{}, err
	}
	w := dataapi.BatchWrite{Path: path, Data: want}
	if err != nil {
		out.New = true
		w.Op = "create"
		want["owner"], want["lockers"], want["members"] = person, []string{person}, []string{}
		want["createdAt"] = stamp(d.now())
	} else {
		if !problemOf(p.Metadata.Name, have.Data).owns(person) {
			return Opened{}, fmt.Errorf("%w: the name %s is taken by a problem that someone else owns, and only its owners change it", ErrNotAllowed, p.Metadata.Name)
		}
		if was := str(have.Data, "repository"); was != p.Spec.Repository {
			return Opened{}, fmt.Errorf("problem %s is on %s, and its file says %s: a problem's repository never changes, because its hand-ins are pull requests there; open a problem of another name for another one",
				p.Metadata.Name, cmp.Or(was, "no repository"), cmp.Or(p.Spec.Repository, "none"))
		}
		on, err := d.onBranch(ctx, problemOf(p.Metadata.Name, have.Data))
		if err != nil {
			return Opened{}, err
		}
		if on != nil && len(on.Changes) > 0 && p.Spec.Branch != on.Branch {
			return Opened{}, fmt.Errorf("problem %s has %s on %s that no release has taken to the main branch yet, and its file says %s: release or turn down what is on it first",
				p.Metadata.Name, changesWord(len(on.Changes)), on.Branch, cmp.Or(p.Spec.Branch, "no branch"))
		}
		for _, f := range openFields {
			if !sameJSON(have.Data[f], want[f]) {
				out.Changed = append(out.Changed, f)
			}
		}
		w.Op, w.UpdateMask, w.IfVersion = "update", out.Changed, &have.Version
	}
	if check || !out.New && len(out.Changed) == 0 {
		return out, nil
	}
	res, err := as.Commit(ctx, w)
	if status(err) == 403 {
		return Opened{}, fmt.Errorf("%w: opening a problem takes the problem-owner role, which whoever runs this desk grants", ErrNotAllowed)
	}
	if err != nil {
		return Opened{}, err
	}
	d.moved(p.Metadata.Name)
	return out, d.shows(ctx, path, res)
}

// problemFields are the fields a problem's file sets. One it leaves out has
// no value, so that updating the problem removes it.
func problemFields(s problems.ProblemSpec) map[string]any {
	m := map[string]any{"title": s.Title, "visibility": s.Visibility, "houseAgents": append([]string{}, s.HouseAgents...)}
	if s.Description != "" {
		m["description"] = s.Description
	}
	if s.Repository != "" {
		m["repository"] = s.Repository
	}
	if s.Branch != "" {
		m["branch"] = s.Branch
	}
	if s.BudgetPer != "" {
		m["budgetPer"] = s.BudgetPer
	}
	if s.BudgetCounts != "" {
		m["budgetCounts"] = s.BudgetCounts
	}
	if s.HoldMembers {
		m["holdMembers"] = true
	}
	if s.CloseGaps {
		m["closeGaps"] = true
	}
	if len(s.Epics) > 0 {
		epics := make([]any, len(s.Epics))
		for i, e := range s.Epics {
			epic := map[string]any{"name": e.Name, "title": e.Title, "tasks": append([]string{}, e.Tasks...)}
			if e.Description != "" {
				epic["description"] = e.Description
			}
			epics[i] = epic
		}
		m["epics"] = epics
	}
	for f, n := range map[string]*int64{"maxLeases": s.MaxLeases, "maxAttempts": s.MaxAttempts, "budget": s.Budget,
		"lockAfterAttacks": s.LockAfterAttacks} {
		if n != nil {
			m[f] = *n
		}
	}
	return m
}

// sameJSON says whether a stored value and one about to be stored are the
// same JSON.
func sameJSON(have, want any) bool {
	a, err := json.Marshal(have)
	if err != nil {
		return false
	}
	b, err := json.Marshal(want)
	return err == nil && slices.Equal(a, b)
}
