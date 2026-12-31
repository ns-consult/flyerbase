package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Planner partially evaluates the rules for a query. *rules.Engine and
// rules.Client both satisfy it. When the API's Rules is a Planner, queries
// are narrowed to what the rules allow instead of being rejected.
type Planner interface {
	Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error)
}

// ruleQuery is what the rules see of a query, as request.query in Firestore's.
type ruleQuery struct {
	limit  int // 0: none
	offset int
}

// into puts q into the rules' context. A query without a limit has none there,
// as request.query.limit is unset in Firestore's rules.
func (q ruleQuery) into(rctx map[string]any) {
	if q.limit > 0 {
		rctx["limit"] = q.limit
	}
	if q.offset > 0 {
		rctx["offset"] = q.offset
	}
}

// rulesFilter is what the rules add to a query.
type rulesFilter struct {
	pred    query.Pred // nil: no restriction
	omitted []string   // permit policies that could not be translated
}

// planFilter asks the rules engine which documents of the collection the
// caller may list and turns the answer into a predicate:
//
//	(permit1 OR permit2 ...) AND NOT (forbid1 OR forbid2 ...)
//
// A permit that cannot be translated is left out, which can only narrow the
// results; its id is reported. A forbid that cannot be translated rejects
// the query, since leaving it out would widen them.
func (a *API) planFilter(ctx context.Context, pl Planner, p Principal, coll string, limit int) (rulesFilter, error) {
	return a.planCollection(ctx, pl, p, coll, ruleQuery{limit: limit})
}

// planCollection is planFilter with all that the rules see of the query.
func (a *API) planCollection(ctx context.Context, pl Planner, p Principal, coll string, asked ruleQuery) (rulesFilter, error) {
	return a.planShaped(ctx, pl, func(a *API, pl Planner) (rulesFilter, error) {
		return a.planTop(ctx, pl, p, strings.SplitN(coll, "/", 2)[0], coll, asked)
	})
}

// planGroupFilter is planFilter for a collection group query. A document's
// rules are those of its top-level collection (its Cedar type, with parent
// Collection::"<top>"), and the group can appear under any of them, so each
// top-level collection with a type is planned on its own and the results
// are ORed, each limited to documents under that collection. A top-level
// collection whose rules allow nothing, or cannot be turned into a filter,
// is left out, which only narrows the results.
//
// A query of all collections (group is "") goes the same way, but for a server
// under imported rules, which may use documents that no rule covers too. With
// rules imported from Firestore, planFirestoreGroup plans one of a group.
func (a *API) planGroupFilter(ctx context.Context, pl Planner, p Principal, group string, asked ruleQuery) (rulesFilter, error) {
	return a.planShaped(ctx, pl, func(a *API, pl Planner) (rulesFilter, error) {
		return a.planGroup(ctx, pl, p, group, asked)
	})
}

func (a *API) planGroup(ctx context.Context, pl Planner, p Principal, group string, asked ruleQuery) (rulesFilter, error) {
	if group == "" && a.Firestore != nil && a.needsNoRule(p) {
		return rulesFilter{}, a.mayListAll(ctx, pl, p, asked)
	}
	if a.Firestore != nil && group != "" {
		return a.planFirestoreGroup(ctx, pl, p, group, asked)
	}
	var out rulesFilter
	var parts []query.Pred
	var denied error
	var named []query.Pred
	all := false
	for _, top := range slices.Sorted(maps.Keys(a.Types)) {
		if top == anyCollection {
			continue
		}
		named = append(named, query.Under(top))
	}
	for _, top := range slices.Sorted(maps.Keys(a.Types)) {
		rf, err := a.planTop(ctx, pl, p, top, top, asked)
		if errors.Is(err, ErrDenied) {
			denied = err
			continue
		}
		if err != nil {
			return rulesFilter{}, err
		}
		out.omitted = append(out.omitted, rf.omitted...)
		under := query.Under(top)
		if top == anyCollection {
			// The default type covers what no named collection does.
			under = query.Not(query.Or(named...))
			if len(named) == 0 {
				under = nil
			}
		}
		switch {
		case under == nil && rf.pred == nil:
			all = true // the default type alone, allowing everything
		case under == nil:
			parts = append(parts, rf.pred)
		case rf.pred != nil:
			parts = append(parts, query.And(under, rf.pred))
		default:
			parts = append(parts, under)
		}
	}
	if all {
		return out, nil
	}
	if len(parts) == 0 {
		what := "collection group " + group
		if group == "" {
			what = "a query of all collections"
		}
		if denied != nil {
			return rulesFilter{}, fmt.Errorf("%s: %w", what, denied)
		}
		return rulesFilter{}, fmt.Errorf("%w: no rules cover %s", ErrDenied, what)
	}
	// Even when every top-level collection allows everything, documents
	// under a collection without a type stay out, as get and list deny them.
	out.pred = query.Or(parts...)
	return out, nil
}

// mayListAll returns an error unless p may list every document under the
// imported rules. The import permits workloads everything, so this only fails if
// a policy beside the imported ones forbids some of it.
func (a *API) mayListAll(ctx context.Context, pl Planner, p Principal, asked ruleQuery) error {
	for _, t := range a.Firestore.Types {
		req := rules.PlanRequest{Subject: p.Ref(), Action: "list", ResourceType: t.Name, Context: map[string]any{}}
		asked.into(req.Context)
		if t.Collection != "" {
			req.Parents = []rules.Ref{{Type: "Collection", ID: t.Collection}}
		}
		plan, err := pl.Plan(ctx, req)
		if err != nil {
			return err
		}
		if plan.Outcome != rules.PlanAllowAll {
			return fmt.Errorf("%w: the rules hold back some of a query of all collections", ErrDenied)
		}
	}
	return nil
}

// planTop plans the rules of top-level collection top; coll names what is
// queried, for errors.
func (a *API) planTop(ctx context.Context, pl Planner, p Principal, top, coll string, asked ruleQuery) (rulesFilter, error) {
	var req rules.PlanRequest
	if a.Firestore != nil {
		r, free, err := a.firestorePlan(ctx, p, top, coll, asked)
		if err != nil {
			if errors.Is(err, firestore.ErrNoMatch) && a.needsNoRule(p) {
				return a.planCoveredSiblings(ctx, pl, p, top, coll, asked)
			}
			return rulesFilter{}, err
		}
		if free {
			return rulesFilter{}, nil
		}
		req = r
	} else {
		typ, ok := a.typeOf(top)
		if !ok {
			return rulesFilter{}, fmt.Errorf("%w: no rules cover collection %q", ErrDenied, top)
		}
		rctx := map[string]any{}
		asked.into(rctx)
		req = rules.PlanRequest{
			Subject: p.Ref(), Action: "list", ResourceType: typ,
			Context: rctx,
			Parents: []rules.Ref{{Type: "Collection", ID: top}},
		}
	}
	return plannedFor(ctx, pl, p, req, coll)
}

// plannedFor is planned for p, whom req names.
func plannedFor(ctx context.Context, pl Planner, p Principal, req rules.PlanRequest, coll string) (rulesFilter, error) {
	out, err := planned(ctx, pl, req, coll)
	if err != nil || !p.Delegated() {
		return out, err
	}
	// An agent acting for a user gets no more than that user: the agent's
	// own plan is often "everything" (a ruleset may permit any delegated
	// agent and leave the rest to the user), and an aggregation counts
	// what the plan lets through without looking at each document again.
	req.Subject = p.User()
	user, err := planned(ctx, pl, req, coll)
	if err != nil {
		return rulesFilter{}, err
	}
	out.omitted = append(out.omitted, user.omitted...)
	switch {
	case out.pred == nil:
		out.pred = user.pred
	case user.pred != nil:
		out.pred = query.And(out.pred, user.pred)
	}
	return out, nil
}

// planned turns the rules' plan for req into a filter. Where each document is
// held against the rules again, a rule about a document whose path has something
// of the found one in it needn't be a filter: `!exists(...)` lets all of them
// through, and the ones that it refuses are dropped later.
func planned(ctx context.Context, pl Planner, req rules.PlanRequest, coll string) (rulesFilter, error) {
	out, err := plannedAlone(ctx, pl, req, coll)
	if ctx.Value(checkedKey{}) == nil || len(out.omitted) == 0 || err != nil && !errors.Is(err, ErrDenied) {
		return out, err
	}
	missing := req
	missing.Unknown = slices.DeleteFunc(slices.Clone(req.Unknown), func(u rules.Unknown) bool { return firestore.IsLookup(u.Name) })
	if len(missing.Unknown) == len(req.Unknown) {
		return out, err
	}
	wide, werr := plannedAlone(ctx, pl, missing, coll)
	if errors.Is(werr, ErrDenied) {
		return out, err
	}
	if werr != nil {
		return rulesFilter{}, werr
	}
	wide.omitted = out.omitted
	if err == nil && wide.pred != nil {
		wide.pred = query.Or(out.pred, wide.pred)
	}
	return wide, nil
}

// plannedAlone is planned with a filter that lets nothing through that the rules
// refuse. If it is denied, omitted still names the rules that can't be filters.
func plannedAlone(ctx context.Context, pl Planner, req rules.PlanRequest, coll string) (rulesFilter, error) {
	plan, err := pl.Plan(ctx, req)
	if err != nil {
		return rulesFilter{}, err
	}
	switch plan.Outcome {
	case rules.PlanAllowAll:
		return rulesFilter{}, nil
	case rules.PlanDenyAll:
		if len(plan.Permits) > 0 {
			break // the rules that can't be filters are named below
		}
		return rulesFilter{}, fmt.Errorf("%w: the rules let you list no documents in %s with this query", ErrDenied, coll)
	}

	var out rulesFilter
	var permits []query.Pred
	if len(plan.AllowedBy) > 0 {
		permits = append(permits, query.Const(true))
	}
	var reasons []string
	for _, r := range plan.Permits {
		pr, err := toPred(r)
		if err != nil {
			out.omitted = append(out.omitted, r.PolicyID)
			reasons = append(reasons, fmt.Sprintf("%s: %v", r.PolicyID, err))
			continue
		}
		if r.Narrowed != "" {
			out.omitted = append(out.omitted, r.PolicyID)
		}
		permits = append(permits, pr)
	}
	if len(permits) == 0 {
		return rulesFilter{omitted: out.omitted}, fmt.Errorf("%w: no rule that allows listing %s could be turned into a filter (%s)", ErrDenied, coll, strings.Join(reasons, "; "))
	}
	var forbids []query.Pred
	for _, r := range plan.Forbids {
		pr, err := toPred(r)
		if err != nil {
			return rulesFilter{}, fmt.Errorf("%w: forbid rule %s could not be turned into a filter: %s", ErrDenied, r.PolicyID, err.Error())
		}
		forbids = append(forbids, pr)
	}
	out.pred = query.And(query.Or(permits...), query.Not(query.Or(forbids...)))
	return out, nil
}

func toPred(r rules.Residual) (query.Pred, error) {
	if r.Filter == nil {
		return nil, fmt.Errorf("%s", r.Untranslatable)
	}
	return filterPred(widenMembership(*r.Filter))
}

// widenMembership turns a list filter that Cedar wrote for a list of texts
// back into Firestore's `in`: a field of any kind can be in a claim list
// that has null, numbers or yes-or-no beside texts. A query's `in` does not
// match null, so a null in the list is asked as == null.
func widenMembership(f rules.Filter) rules.Filter {
	if len(f.And) > 0 {
		inField := map[string][]any{}
		for _, c := range f.And {
			if c.Op == "in" {
				if vs, ok := listElems(c.Value); ok {
					inField[c.Field] = vs
				}
			}
		}
		and := make([]rules.Filter, 0, len(f.And))
		for _, c := range f.And {
			if c.Op == "type" && c.Value == "string" {
				if vs, ok := inField[c.Field]; ok && mixedElems(vs) {
					continue
				}
			}
			and = append(and, widenMembership(c))
		}
		f.And = and
		return f
	}
	if len(f.Or) > 0 {
		or := make([]rules.Filter, len(f.Or))
		for i := range f.Or {
			or[i] = widenMembership(f.Or[i])
		}
		f.Or = or
		return f
	}
	if f.Not != nil {
		n := widenMembership(*f.Not)
		f.Not = &n
		return f
	}
	if f.Op == "in" {
		if vs, ok := listElems(f.Value); ok {
			return membershipFilter(f.Field, vs)
		}
	}
	return f
}

func listElems(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = firestore.DecodeListElem(e)
		}
		return out, true
	case []string:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = firestore.DecodeListElem(e)
		}
		return out, true
	}
	return nil, false
}

func mixedElems(vs []any) bool {
	for _, v := range vs {
		if _, ok := v.(string); !ok {
			return true
		}
	}
	return false
}

func membershipFilter(field string, vs []any) rules.Filter {
	var rest []any
	null := false
	for _, v := range vs {
		if v == nil {
			null = true
			continue
		}
		rest = append(rest, v)
	}
	in := rules.Filter{Field: field, Op: "in", Value: rest}
	if !null {
		if len(rest) == 0 {
			no := false
			return rules.Filter{Const: &no}
		}
		return in
	}
	eq := rules.Filter{Field: field, Op: "==", Value: nil}
	if len(rest) == 0 {
		return eq
	}
	return rules.Filter{Or: []rules.Filter{in, eq}}
}

func filterPred(f rules.Filter) (query.Pred, error) {
	switch {
	case f.Const != nil:
		return query.Const(*f.Const), nil
	case f.Op == "number", f.Op == "int":
		return numberPred(f)
	case f.Not != nil:
		p, err := filterPred(*f.Not)
		if err != nil {
			return nil, err
		}
		return query.Not(p), nil
	case f.And != nil, f.Or != nil:
		var ps []query.Pred
		for _, x := range append(f.And, f.Or...) {
			p, err := filterPred(x)
			if err != nil {
				return nil, err
			}
			ps = append(ps, p)
		}
		if f.And != nil {
			return query.And(ps...), nil
		}
		return query.Or(ps...), nil
	}
	if _, err := query.FieldPath(f.Field); err != nil {
		return nil, err
	}
	if f.Op == "has" {
		return query.Has(f.Field), nil
	}
	if f.Op == "type" {
		name, _ := f.Value.(string)
		return query.Type(f.Field, name)
	}
	return query.Cmp(f.Field, f.Op, f.Value), nil
}

// numberPred is what an imported rule asks of a number before it reads it.
func numberPred(f rules.Filter) (query.Pred, error) {
	if _, err := query.FieldPath(f.Field); err != nil {
		return nil, err
	}
	if f.Op == "int" {
		return query.Int(f.Field), nil
	}
	return query.Number(f.Field), nil
}
