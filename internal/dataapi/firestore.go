package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// fsUID is request.auth.uid for get() paths: the uid as the app sees it.
func fsUID(p Principal) string {
	if p.Delegated() {
		return p.OnBehalfOf
	}
	if p.UID != "" {
		return p.UID
	}
	return p.ID
}

// decideFirestore asks the rules about a document under a ruleset imported
// from Firestore Security Rules.
func (a *API) decideFirestore(ctx context.Context, p Principal, action, docPath string, old, next map[string]any, rctx map[string]any) (rules.Decision, error) {
	op := firestore.Op{Path: docPath, Old: old, Next: next, UID: fsUID(p), Token: p.Token}
	if a.Firestore.UsesAfter() {
		op.After = maps.Clone(afterFrom(ctx))
		if op.After == nil {
			op.After = map[string]map[string]any{}
		}
		switch action {
		case "create", "update", "delete", "erase":
			op.After[docPath] = next // nil on a delete
		}
		op.Read = func(path string) (map[string]any, error) { return a.storedDoc(ctx, path) }
	}
	res, fctx, err := a.Firestore.Request(op)
	if errors.Is(err, firestore.ErrNoMatch) {
		return rules.Decision{}, fmt.Errorf("%w: no match statement covers %s", ErrDenied, docPath)
	}
	if err != nil {
		return rules.Decision{}, err
	}
	merged := maps.Clone(fctx)
	maps.Copy(merged, rctx)
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{Action: action, Resource: res, Context: merged})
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

// firestorePlan is the plan request for a query on collection coll.
func (a *API) firestorePlan(p Principal, top, coll string, limit int) (rules.PlanRequest, error) {
	typ, fctx, err := a.Firestore.List(coll, fsUID(p))
	if err != nil {
		return rules.PlanRequest{}, fmt.Errorf("%w: no match statement covers %s", ErrDenied, coll)
	}
	if limit > 0 { // an aggregation without a limit has none, as request.query.limit
		fctx["limit"] = limit
	}
	return rules.PlanRequest{
		Subject: p.Ref(), Action: "list", ResourceType: typ, Context: fctx,
		Parents: []rules.Ref{{Type: "Collection", ID: top}},
	}, nil
}

type afterKey struct{}

// withAfter carries the finished state of a batch's documents, by path
// (nil: deleted), to the rules of each of its writes.
func withAfter(ctx context.Context, after map[string]map[string]any) context.Context {
	return context.WithValue(ctx, afterKey{}, after)
}

func afterFrom(ctx context.Context) map[string]map[string]any {
	m, _ := ctx.Value(afterKey{}).(map[string]map[string]any)
	return m
}

// storedDoc reads a document as the log has it now, nil when there is none,
// for getAfter() of a document that the request doesn't write.
func (a *API) storedDoc(ctx context.Context, path string) (map[string]any, error) {
	if err := checkDocPath(path); err != nil {
		return nil, nil //nolint:nilerr // a path that can't be a document names none
	}
	l, err := a.log(path)
	if err != nil {
		return nil, err
	}
	cur, _, exists, err := l.Current(ctx, path)
	if err != nil || !exists {
		return nil, err
	}
	dd, err := cur.Document()
	if err != nil {
		return nil, err
	}
	return dd.New, nil
}
