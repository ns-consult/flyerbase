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

// fsToken is request.auth.token for the values the rules need: the
// caller's claims, and none for the user an agent acts for, who doesn't get
// the agent's claims.
func fsToken(p Principal) map[string]any {
	if p.Delegated() {
		return nil
	}
	return p.Token
}

// decideFirestore asks the rules about a document under a ruleset imported
// from Firestore Security Rules.
func (a *API) decideFirestore(ctx context.Context, p Principal, action, docPath string, old, next map[string]any, rctx map[string]any) (rules.Decision, error) {
	res, fctx, err := a.Firestore.Request(firestore.Op{Path: docPath, Old: old, Next: next, UID: fsUID(p), Token: fsToken(p)})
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
	typ, fctx, err := a.Firestore.ListAs(coll, firestore.Op{UID: fsUID(p), Token: fsToken(p)})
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
