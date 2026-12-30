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
	return a.planTop(ctx, pl, p, strings.SplitN(coll, "/", 2)[0], coll, limit)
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
// under imported rules, which may use documents that no rule covers too.
func (a *API) planGroupFilter(ctx context.Context, pl Planner, p Principal, group string, limit int) (rulesFilter, error) {
	if a.Firestore != nil && group != "" {
		return a.planFirestoreGroup(ctx, pl, p, group, limit)
	}
	if group == "" && a.Firestore != nil && a.needsNoRule(p) {
		return rulesFilter{}, a.mayListAll(ctx, pl, p, limit)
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
		rf, err := a.planTop(ctx, pl, p, top, top, limit)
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
func (a *API) mayListAll(ctx context.Context, pl Planner, p Principal, limit int) error {
	for _, t := range a.Firestore.Types {
		req := rules.PlanRequest{Subject: p.Ref(), Action: "list", ResourceType: t.Name, Context: map[string]any{}}
		if limit > 0 {
			req.Context["limit"] = limit
		}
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

// planFirestoreGroup plans a collection group query under imported rules.
// Only matches with a leading recursive wildcard open the group; a match
// for one place does not, and does not widen a covering match. Each
// covering match is planned with its own wildcard bindings. A workload
// sees every document of a covered group, unless the rules were imported
// with -no-workloads.
func (a *API) planFirestoreGroup(ctx context.Context, pl Planner, p Principal, group string, limit int) (rulesFilter, error) {
	if !a.Firestore.CoversGroup(group) {
		return rulesFilter{}, fmt.Errorf("%w: no rules cover collection group %s", ErrDenied, group)
	}
	if a.needsNoRule(p) {
		return rulesFilter{}, nil
	}
	op, readErr := a.listOp(ctx, p)
	plans, err := a.Firestore.ListGroup(group, op)
	if err != nil {
		return rulesFilter{}, fmt.Errorf("%w: no rules cover collection group %s", ErrDenied, group)
	}
	if err := readErr(); err != nil {
		return rulesFilter{}, fmt.Errorf("%w: read a document for the rules: %w", rules.ErrUnavailable, err)
	}
	var out rulesFilter
	var parts []query.Pred
	var denied error
	allowAll := false
	for _, gp := range plans {
		rf, err := a.planFirestoreGroupType(ctx, pl, p, group, gp, limit)
		if errors.Is(err, ErrDenied) {
			denied = err
			continue
		}
		if err != nil {
			return rulesFilter{}, err
		}
		out.omitted = append(out.omitted, rf.omitted...)
		if rf.pred == nil {
			allowAll = true
			continue
		}
		parts = append(parts, rf.pred)
	}
	if err := readErr(); err != nil {
		return rulesFilter{}, fmt.Errorf("%w: read a document for the rules: %w", rules.ErrUnavailable, err)
	}
	if allowAll {
		return out, nil
	}
	if len(parts) == 0 {
		if denied != nil {
			return rulesFilter{}, denied
		}
		return rulesFilter{}, fmt.Errorf("%w: no rules cover collection group %s", ErrDenied, group)
	}
	out.pred = query.Or(parts...)
	return out, nil
}

func (a *API) planFirestoreGroupType(ctx context.Context, pl Planner, p Principal, group string, gp firestore.GroupPlan, limit int) (rulesFilter, error) {
	fctx := maps.Clone(gp.Context)
	if fctx == nil {
		fctx = map[string]any{}
	}
	if limit > 0 {
		fctx["limit"] = limit
	}
	req := rules.PlanRequest{
		Subject: a.withShapedToken(p).Ref(), Action: "list", ResourceType: gp.Type, Context: fctx,
		Unknown: a.unknownLookups(ctx, gp.Type, fctx), Fitted: true,
	}
	out, err := planned(ctx, pl, req, "collection group "+group)
	if err != nil || !p.Delegated() {
		return out, err
	}
	// An agent acting for a user gets no more than that user, including
	// when the agent's token carries a narrowed scope.
	req.Subject = p.User()
	user, err := planned(ctx, pl, req, "collection group "+group)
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

// planTop plans the rules of top-level collection top; coll names what is
// queried, for errors.
func (a *API) planTop(ctx context.Context, pl Planner, p Principal, top, coll string, limit int) (rulesFilter, error) {
	var req rules.PlanRequest
	if a.Firestore != nil {
		r, free, err := a.firestorePlan(ctx, p, top, coll, limit)
		if err != nil {
			if errors.Is(err, firestore.ErrNoMatch) && a.needsNoRule(p) {
				return a.planCoveredSiblings(ctx, pl, p, top, coll, limit)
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
		// An aggregation without a limit has none in the context, as
		// request.query.limit is unset in Firestore's rules.
		rctx := map[string]any{}
		if limit > 0 {
			rctx["limit"] = limit
		}
		req = rules.PlanRequest{
			Subject: p.Ref(), Action: "list", ResourceType: typ,
			Context: rctx,
			Parents: []rules.Ref{{Type: "Collection", ID: top}},
		}
	}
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

// planned turns the rules' plan for req into a filter.
func planned(ctx context.Context, pl Planner, req rules.PlanRequest, coll string) (rulesFilter, error) {
	plan, err := pl.Plan(ctx, req)
	if err != nil {
		return rulesFilter{}, err
	}
	switch plan.Outcome {
	case rules.PlanAllowAll:
		return rulesFilter{}, nil
	case rules.PlanDenyAll:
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
		permits = append(permits, pr)
	}
	if len(permits) == 0 {
		return rulesFilter{}, fmt.Errorf("%w: no rule that allows listing %s could be turned into a filter (%s)", ErrDenied, coll, strings.Join(reasons, "; "))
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
	return filterPred(*r.Filter)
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
