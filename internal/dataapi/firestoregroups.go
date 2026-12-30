package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/projection"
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
	return a.decideWith(ctx, p, "list", rctx, shapeGroupDoc(ctx, p, group, docPath, doc))
}

func shapeGroupDoc(ctx context.Context, p Principal, group, docPath string, doc map[string]any) shape {
	types, _ := ctx.Value(typesKey{}).(typesOfDoc)
	return func(ctx context.Context, a *API) (rules.Ref, map[string]any, error) {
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
	}
}

// errUncovered is the denial of a request that no match statement covers, which
// the rules can't be asked about.
type errUncovered struct{ error }

func (e errUncovered) Unwrap() error { return e.error }

// decideWith asks the rules about what shape makes of the request, in the
// context that the imported rules need and the request's own.
func (a *API) decideWith(ctx context.Context, p Principal, action string, rctx map[string]any, ask shape) (rules.Decision, error) {
	d, uncovered, err := a.decideShaped(ctx, p, action, asking(ctx, action, rctx, ask))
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

// shapeRequest makes a whole question to the rules, as a shape does its parts.
type shapeRequest func(ctx context.Context, a *API) (rules.Request, error)

func asking(ctx context.Context, action string, rctx map[string]any, ask shape) shapeRequest {
	at := writeTimeFrom(ctx)
	return func(ctx context.Context, a *API) (rules.Request, error) {
		res, fctx, err := ask(ctx, a)
		if err != nil {
			return rules.Request{}, err
		}
		merged := maps.Clone(fctx)
		if action == "list" {
			merged["offset"] = 0
		}
		maps.Copy(merged, rctx)
		return rules.Request{Action: action, Resource: res, Context: merged, At: at}, nil
	}
}

// mayListImported is mayList under rules imported from Firestore: one batch of
// questions for the page. What a batch can't settle is asked on its own.
func (a *API) mayListImported(ctx context.Context, p Principal, group string, docs []projection.Doc, rctx map[string]any) ([]bool, error) {
	may := make([]bool, len(docs))
	alone, err := a.mayListAtOnce(ctx, p, group, docs, rctx, may)
	if err != nil {
		return nil, err
	}
	for _, i := range alone {
		d := docs[i]
		_, err := a.decideList(withDocTypes(ctx, d.Types, nil), p, group, d.Path, d.Data, rctx)
		if err != nil && !errors.Is(err, ErrDenied) {
			return nil, err
		}
		may[i] = err == nil
	}
	return may, nil
}

// mayListAtOnce fills in may, and returns the places of the documents that it
// didn't decide: those that no match statement of this manifest covers and,
// while a canary decides one caller's questions with two rulesets, all of them.
func (a *API) mayListAtOnce(ctx context.Context, p Principal, group string, docs []projection.Doc, rctx map[string]any, may []bool) ([]int, error) {
	var alone []int
	err := a.shaped(ctx, func(a *API) error {
		ctx := withSharedReads(ctx)
		alone = nil
		var asked []int
		var rs []rules.Request
		var asks []shapeRequest
		for i, d := range docs {
			may[i] = false
			if err := a.sharedGate(p, "list", d.Path); err != nil {
				if errors.Is(err, ErrDenied) {
					continue
				}
				return err
			}
			ctx := withDocTypes(ctx, d.Types, nil)
			ask := shapeDoc(ctx, p, "list", d.Path, d.Data, nil)
			if group != "" {
				ask = shapeGroupDoc(ctx, p, group, d.Path, d.Data)
			}
			whole := asking(ctx, "list", rctx, ask)
			r, err := whole(ctx, a)
			switch {
			case errors.Is(err, errNoRuleNeeded):
				may[i] = true
			case errors.As(err, new(errUncovered)):
				alone = append(alone, i)
			case errors.Is(err, ErrDenied):
			case err != nil:
				return err
			default:
				r.Manifest = a.manifestID
				asked, rs, asks = append(asked, i), append(rs, r), append(asks, whole)
			}
		}
		shaped := a.withShapedToken(p)
		ds, err := caller.DecideAllEach(ctx, a.Rules, p, len(rs), func(n int, as caller.As) rules.Request {
			r := as(shaped, rs[n])
			r.Reshape = a.reshape(p, as, asks[n])
			return r
		})
		if rules.IsBadInput(err) {
			return fmt.Errorf("%w: %w", ErrBadInput, err)
		}
		if err != nil {
			return err
		}
		for n, i := range asked {
			may[i] = ds[n].Allow
		}
		return nil
	})
	if errors.Is(err, errKeepsChanging) {
		alone = nil
		for i := range docs {
			alone = append(alone, i)
		}
		return alone, nil
	}
	return alone, err
}
