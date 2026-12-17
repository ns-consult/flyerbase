package dataapi

import (
	"context"
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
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
	top := strings.SplitN(coll, "/", 2)[0]
	typ, ok := a.Types[top]
	if !ok {
		return rulesFilter{}, fmt.Errorf("%w: no rules cover collection %q", ErrDenied, top)
	}
	plan, err := pl.Plan(ctx, rules.PlanRequest{
		Subject: p.Ref(), Action: "list", ResourceType: typ,
		Context: map[string]any{"limit": limit},
		Parents: []rules.Ref{{Type: "Collection", ID: top}},
	})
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
	return query.Cmp(f.Field, f.Op, f.Value), nil
}
