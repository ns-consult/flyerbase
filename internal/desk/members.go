package desk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A problem's members and owners (docs/problems.md#who-works-on-a-problem). Only one of
// its owners says who they are.

// Membership is who takes a problem's tasks besides its owner and its house
// agents, and what a call changed about that.
type Membership struct {
	Problem string `json:"problem"`
	// Owner is who opened the problem, for good. Owners are those of its members who own
	// it as well and may do all that the owner may.
	Owner  string   `json:"owner,omitempty"`
	Owners []string `json:"owners,omitempty"`
	// ProductOwners are those of its members who add items to it as well.
	ProductOwners []string `json:"productOwners,omitempty"`
	Members       []string `json:"members"`
	Added         []string `json:"added,omitempty"`
	Removed       []string `json:"removed,omitempty"`
	// AddedOwners own the problem now, and RemovedOwners don't any more: they are
	// members like others.
	AddedOwners   []string `json:"addedOwners,omitempty"`
	RemovedOwners []string `json:"removedOwners,omitempty"`
	// AddedProductOwners may add items now, and RemovedProductOwners can't any more.
	AddedProductOwners   []string `json:"addedProductOwners,omitempty"`
	RemovedProductOwners []string `json:"removedProductOwners,omitempty"`
	// Stopped are the tasks that those who were removed had, and lost.
	Stopped []string `json:"stopped,omitempty"`
}

// personID is what a person's id looks like: one word, and neither an email
// address nor an agent's name (client:claude-code:alice).
var personID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Members changes who works on a problem and who owns it, as person, whose credentials
// as carries: one of its owners. With nothing to change, it says who they are. Whoever
// is taken off gets no more work, and loses what they have at once. What they handed in
// stays, and is checked like anybody's.
func (d *Desk) Members(ctx context.Context, as Client, person string, in MembersIn) (Membership, error) {
	if person == "" {
		return Membership{}, fmt.Errorf("%w: naming a problem's members is a person's act; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	if err := in.check(); err != nil {
		return Membership{}, err
	}
	path := "problems/" + in.Problem
	var at uint64
	for range tries {
		doc, err := d.problemDoc(ctx, in.Problem, at)
		if err != nil {
			return Membership{}, err
		}
		p := problemOf(in.Problem, doc.Data)
		if !p.owns(person) {
			return Membership{}, fmt.Errorf("%w: only the owner of problem %s names its members", ErrNotAllowed, p.id)
		}
		if slices.Contains(in.RemoveOwners, p.owner) {
			return Membership{}, fmt.Errorf("%w: %s opened problem %s and stays its owner", ErrNotAllowed, p.owner, p.id)
		}
		out, fields := p.with(in)
		if len(fields) > 0 {
			res, err := as.Commit(ctx, dataapi.BatchWrite{Op: "update", Path: path, Data: fields,
				UpdateMask: slices.Sorted(maps.Keys(fields)), IfVersion: ptr(doc.Version)})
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
		if len(in.Remove) > 0 {
			out.Stopped, err = d.stopPeople(ctx, p, slices.DeleteFunc(slices.Clone(in.Remove), func(id string) bool { return id == p.owner }))
		}
		if len(fields)+len(out.Stopped) > 0 {
			d.moved(p.id)
		}
		return out, err
	}
	return Membership{}, fmt.Errorf("problem %s kept changing; try again", in.Problem)
}

// check refuses what can't be a person, and somebody of whom two things are asked at once.
func (in MembersIn) check() error {
	for _, id := range slices.Concat(in.Add, in.AddOwners, in.AddProductOwners) {
		if !personID.MatchString(id) {
			return fmt.Errorf("%q is no person's id: whoever wants to join signs in on the desk's join page, which shows them theirs", id)
		}
	}
	asked := map[string]string{}
	for _, l := range []struct {
		what string
		ids  []string
	}{{"added", in.Add}, {"removed", in.Remove}, {"made an owner", in.AddOwners}, {"made a member only", in.RemoveOwners},
		{"made a product owner", in.AddProductOwners}, {"no product owner any more", in.RemoveProductOwners}} {
		for _, id := range l.ids {
			if was := asked[id]; was != "" && was != l.what {
				return fmt.Errorf("%s can't be %s and %s at once", id, was, l.what)
			}
			asked[id] = l.what
		}
	}
	return nil
}

// with is who works on the problem and owns it once in is done, and the problem's fields
// that change by it. An owner is a member and a locker as well, so that whatever lets
// those in lets owners in. A product owner is a member too, and nothing more than an owner
// is, so no owner is one.
func (p problem) with(in MembersIn) (Membership, map[string]any) {
	out := Membership{Problem: p.id, Owner: p.owner}
	owners, members, lockers := slices.Clone(p.owners), append([]string{}, p.members...), slices.Clone(p.lockers)
	product := slices.Clone(p.productOwners)
	has := slices.Contains[[]string]
	drop := func(from []string, id string) []string {
		return slices.DeleteFunc(from, func(who string) bool { return who == id })
	}
	for _, id := range in.Remove {
		if id == p.owner || !has(members, id) && !has(owners, id) {
			continue
		}
		if has(owners, id) {
			owners, lockers = drop(owners, id), drop(lockers, id)
		}
		members, product, out.Removed = drop(members, id), drop(product, id), append(out.Removed, id)
	}
	for _, id := range in.RemoveOwners {
		if has(owners, id) {
			owners, lockers, out.RemovedOwners = drop(owners, id), drop(lockers, id), append(out.RemovedOwners, id)
		}
	}
	for _, id := range in.AddOwners {
		if p.owner == id || has(owners, id) {
			continue
		}
		owners, product, out.AddedOwners = append(owners, id), drop(product, id), append(out.AddedOwners, id)
		if !has(members, id) {
			members = append(members, id)
		}
		if !has(lockers, id) {
			lockers = append(lockers, id)
		}
	}
	for _, id := range in.RemoveProductOwners {
		if has(product, id) {
			product, out.RemovedProductOwners = drop(product, id), append(out.RemovedProductOwners, id)
		}
	}
	for _, id := range in.AddProductOwners {
		if id == p.owner || has(owners, id) || has(product, id) {
			continue
		}
		product, out.AddedProductOwners = append(product, id), append(out.AddedProductOwners, id)
		if !has(members, id) {
			members = append(members, id)
		}
	}
	for _, id := range in.Add {
		if id != p.owner && !has(members, id) {
			members, out.Added = append(members, id), append(out.Added, id)
		}
	}
	out.Members = members
	if len(owners) > 0 {
		out.Owners = owners
	}
	if len(product) > 0 {
		out.ProductOwners = product
	}
	fields := map[string]any{}
	for f, l := range map[string][2][]string{"owners": {p.owners, owners}, "members": {p.members, members}, "lockers": {p.lockers, lockers},
		"productOwners": {p.productOwners, product}} {
		if !slices.Equal(l[0], l[1]) {
			fields[f] = append([]string{}, l[1]...)
		}
	}
	return out, fields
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
		ended, err := d.stopHolder(ctx, l, "The problem's owner took you off the problem.")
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

// stopHolder ends a lease of somebody who was removed, and says why in note. It is
// false if they don't have the task any more.
func (d *Desk) stopHolder(ctx context.Context, l Lease, note string) (bool, error) {
	holder, err := seat{l.Holder, l.Agent}, error(nil)
	for range tries {
		err = d.end(ctx, l, ReasonRevoked, "", note, 0, d.now())
		path, v := conflict(err)
		if path != "leases/"+l.Task || v == 0 {
			break
		}
		// They were heard from meanwhile, or gave it back.
		if l, err = d.leaseOn(ctx, l.Task, v); err != nil {
			break
		}
		if (seat{l.Holder, l.Agent}) != holder {
			return false, nil
		}
	}
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNotHolder), status(err) == 404:
		return false, nil
	}
	slog.WarnContext(ctx, "removed, but the lease goes on", "problem", l.Problem, "task", l.Task, "err", err)
	return false, err
}
