package firestore

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Only a match that covers every document of a collection group, wherever it
// is, opens a query on the group, as in Firestore: /{path=**}/posts/{id} or
// /{document=**}. A match on one place, such as /users/{u}/posts/{id}, has no
// say in it.

// groupTemplate is where the documents of a collection group are.
func groupTemplate(group string) Template {
	return Template{{Var: "path", Recursive: true}, {Lit: group}, {Var: "id"}}
}

// opensGroup tells whether t covers all that g does.
func opensGroup(t, g Template) bool {
	cs, ok := covers(t, g)
	return ok && len(cs) == 0
}

// groupRules are the matches that open a collection group.
type groupRules struct {
	matches []any          // their keys, for context.matches
	opens   []Template     // the matches themselves
	params  map[string]any // what is known of their wildcards
	own     *TypeInfo      // the most specific type with documents of the whole group
}

func (m *Manifest) group(group string) (groupRules, error) {
	g := groupTemplate(group)
	var opens []Template
	var keys []string
	for _, s := range m.Matches {
		if t := ParseTemplate(s); opensGroup(t, g) {
			opens, keys = append(opens, t), append(keys, t.key())
		}
	}
	var own *TypeInfo
	var ownT Template
	for i := range m.Types {
		if t := ParseTemplate(m.Types[i].Template); opensGroup(t, g) && (own == nil || moreSpecific(t, ownT)) {
			own, ownT = &m.Types[i], t
		}
	}
	if own == nil {
		return groupRules{}, fmt.Errorf("%w: collection group %s", ErrNoMatch, group)
	}
	slices.Sort(keys)
	matches := []any{}
	for _, k := range slices.Compact(keys) {
		matches = append(matches, k)
	}
	return groupRules{matches, opens, groupParams(group, opens...), own}, nil
}

// PlanGroup is PlanQuery for a query on collection group group. The first plan is
// the query's own. The others are for the documents that have a type of their
// own because a match on their place covers them too: the same rules, so only
// what forbids something there can have another answer.
func (m *Manifest) PlanGroup(group string, op Op) ([]rules.PlanRequest, error) {
	gr, err := m.group(group)
	if err != nil {
		return nil, err
	}
	plan := func(ti *TypeInfo, params map[string]any, ts ...Template) rules.PlanRequest {
		unbound := map[string]bool{"__id__": true}
		for _, t := range ts {
			for _, s := range t {
				if _, known := params[s.Var]; s.Var != "" && !known {
					unbound[s.Var] = true
				}
			}
		}
		r := m.planRequest(ti, params, unbound, op)
		if m.usesMatches() {
			r.Context["matches"] = gr.matches
		}
		return r
	}
	plans := []rules.PlanRequest{plan(gr.own, gr.params, gr.opens...)}
	for i := range m.Types {
		ti := &m.Types[i]
		t := ParseTemplate(ti.Template)
		if ti == gr.own || !overlaps(t, groupTemplate(group)) {
			continue
		}
		// The type's own wildcards say if a rule for the group is about it.
		with := groupParams(group, t)
		maps.Copy(with, gr.params)
		plans = append(plans, plan(ti, with, append([]Template{t}, gr.opens...)...))
	}
	return plans, nil
}

// groupParams are the wildcards that have the same value for every document of
// the group: one for the collection right above the document.
func groupParams(group string, ts ...Template) map[string]any {
	out, unknown := map[string]any{}, map[string]bool{}
	for _, t := range ts {
		n := len(t)
		for i, s := range t {
			switch {
			case s.Var == "", s.Recursive:
				// A path isn't a text, so no rule reads the value of {x=**}. It
				// doesn't stand in the way of another match's {x}.
			case i == n-2 && !t[n-1].Recursive:
				out[s.Var] = group
			default:
				unknown[s.Var] = true
			}
		}
	}
	maps.DeleteFunc(out, func(name string, _ any) bool { return unknown[name] })
	return out
}

// OpensGroup tells whether a match statement opens a query on the group.
func (m *Manifest) OpensGroup(group string) bool {
	_, err := m.group(group)
	return err == nil
}

// GroupRequest is Request for a document that a query on its collection group
// found: only the rules that PlanGroup asks have a say.
func (m *Manifest) GroupRequest(group string, op Op) (rules.Ref, map[string]any, error) {
	gr, err := m.group(group)
	if err != nil {
		return rules.Ref{}, nil, err
	}
	op = op.withDoubles()
	segs := strings.Split(strings.Trim(op.Path, "/"), "/")
	// The document's own wildcards are there for what the rules look up. They
	// stay out of params, by which a match for one document only would count.
	params := bindAll(gr.opens, segs)
	maps.Copy(params, gr.params)
	ctx := m.context(gr.own, params, gr.matches, op)
	ctx["params"], ctx["paramSizes"] = gr.params, paramSizes(gr.params)
	return rules.Ref{
		Type: gr.own.Name, ID: strings.Join(segs[1:], "/"), Properties: shapeDoc(op.Old, op.OldTypes, gr.own),
		Parents: []rules.Ref{{Type: "Collection", ID: segs[0]}},
	}, ctx, nil
}
