package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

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
	res, fctx, err := a.Firestore.Request(firestore.Op{Path: docPath, Old: old, Next: next, UID: fsUID(p)})
	if errors.Is(err, firestore.ErrNoMatch) {
		return rules.Decision{}, fmt.Errorf("%w: no match statement covers %s", ErrDenied, docPath)
	}
	if err != nil {
		return rules.Decision{}, err
	}
	merged := maps.Clone(fctx)
	maps.Copy(merged, rctx)
	if m, ok := merged["updateMask"].([]any); ok {
		merged["updateMask"] = visibleMask(m)
	}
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

// visibleMask drops stored-alongside fields such as the _fstypes sidecar
// from an update mask: diff().affectedKeys() is about the app's fields.
func visibleMask(mask []any) []any {
	out := make([]any, 0, len(mask))
	for _, f := range mask {
		s, _ := f.(string)
		top, _, _ := strings.Cut(s, ".")
		if !firestore.HiddenFields[top] {
			out = append(out, f)
		}
	}
	return out
}
