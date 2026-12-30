package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// groupGate refuses a query on a collection group that no match with a leading
// wildcard opens, also where the query would find nothing.
func (a *API) groupGate(group string) error {
	if a.Firestore == nil || group == "" || a.Firestore.OpensGroup(group) {
		return nil
	}
	return fmt.Errorf("%w: no rules cover collection group %s", ErrDenied, group)
}

// planFirestoreGroup plans a collection group query under rules imported from
// Firestore. Only matches with a leading wildcard open it.
func (a *API) planFirestoreGroup(ctx context.Context, pl Planner, p Principal, group string, asked ruleQuery) (rulesFilter, error) {
	op, readErr := a.queryOp(ctx, p)
	plans, err := a.Firestore.PlanGroup(group, op)
	if err != nil {
		return rulesFilter{}, err
	}
	if err := readErr(); err != nil {
		return rulesFilter{}, err
	}
	name := "collection group " + group
	p = a.withShapedToken(p)
	var out rulesFilter
	for i, req := range plans {
		req.Context["offset"] = 0
		asked.into(req.Context)
		req.Subject = p.Ref()
		if i == 0 {
			if out, err = plannedFor(ctx, pl, p, req, name); err != nil {
				return rulesFilter{}, err
			}
			continue
		}
		// A policy that somebody added can forbid some documents of the group
		// by their type. A filter can't tell these from the others, and a count
		// would hold them.
		subjects := []rules.Ref{p.Ref()}
		if p.Delegated() {
			subjects = append(subjects, p.User())
		}
		for _, req.Subject = range subjects {
			plan, err := pl.Plan(ctx, req)
			if err != nil {
				return rulesFilter{}, err
			}
			if plan.Outcome == rules.PlanDenyAll || len(plan.Forbids) > 0 {
				return rulesFilter{}, fmt.Errorf("%w: the rules for %s forbid documents of %s, so it can only be queried one collection at a time", ErrDenied, req.ResourceType, name)
			}
		}
	}
	return out, nil
}

// decideList decides whether p may list a document that a query found. group is
// the collection group that the query is on, if it is on one: under imported
// Firestore rules a match on the document's own place has no say then.
func (a *API) decideList(ctx context.Context, p Principal, group, docPath string, doc, rctx map[string]any) (rules.Decision, error) {
	if a.Firestore == nil || group == "" {
		return a.decide(ctx, p, "list", docPath, doc, rctx)
	}
	if err := a.sharedGate(p, "list", docPath); err != nil {
		return rules.Decision{}, err
	}
	types, _ := ctx.Value(typesKey{}).(typesOfDoc)
	return a.decideWith(ctx, p, "list", rctx, func(a *API) (rules.Ref, map[string]any, error) {
		if err := a.groupGate(group); err != nil {
			return rules.Ref{}, nil, errUncovered{err}
		}
		op, readErr := a.queryOp(ctx, p)
		op.Path, op.Old, op.OldTypes = docPath, doc, types.old
		res, fctx, err := a.Firestore.GroupRequest(group, op)
		if err != nil {
			return rules.Ref{}, nil, err
		}
		return res, fctx, readErr()
	})
}

// errUncovered is the denial of a request that no match statement covers, which
// the rules can't be asked about.
type errUncovered struct{ error }

func (e errUncovered) Unwrap() error { return e.error }

// decideWith asks the rules about what shape makes of the request, in the
// context that the imported rules need and the request's own.
func (a *API) decideWith(ctx context.Context, p Principal, action string, rctx map[string]any, shape func(a *API) (rules.Ref, map[string]any, error)) (rules.Decision, error) {
	var uncovered error
	d, err := a.decideShaped(ctx, p, func(a *API) (rules.Request, error) {
		uncovered = nil
		res, fctx, err := shape(a)
		if errors.As(err, new(errUncovered)) && a.manifestID != "" {
			// Unless the ruleset that decides has another manifest, that's it.
			uncovered = err
			return rules.Request{Action: action}, nil
		}
		if err != nil {
			return rules.Request{}, err
		}
		merged := maps.Clone(fctx)
		if action == "list" {
			merged["offset"] = 0
		}
		maps.Copy(merged, rctx)
		return rules.Request{Action: action, Resource: res, Context: merged, At: writeTimeFrom(ctx)}, nil
	})
	if uncovered != nil && (err == nil || rules.IsBadInput(err)) {
		return d, uncovered
	}
	if err != nil {
		if rules.IsBadInput(err) {
			return d, fmt.Errorf("%w: %w", ErrBadInput, err)
		}
		return d, err
	}
	if !d.Allow {
		return d, ErrDenied
	}
	return d, nil
}
