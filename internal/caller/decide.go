package caller

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Authorizer decides one request. *rules.Engine satisfies it in process and
// *rules.Client over HTTP.
type Authorizer interface {
	Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error)
}

// Decide asks the rules engine whether p may do r, with p filled in as the
// subject. For an agent acting on behalf of a user, authority only narrows
// (docs/architecture/agents.md section 5): the request is evaluated once
// with the agent as principal, which applies its own grant and delegated
// scope, and once with the user as principal. Both must allow.
//
// The agent's evaluation sees context.onBehalfOf and context.hops, so rules
// can also limit agents by chain depth or by who they act for.
func Decide(ctx context.Context, az Authorizer, p Principal, r rules.Request) (rules.Decision, error) {
	return DecideEach(p, func(as As) (rules.Decision, error) { return az.Evaluate(ctx, as(p, r)) })
}

// As fills in p, or the user that p acts for, as the subject of r.
type As func(p Principal, r rules.Request) rules.Request

// DecideEach is Decide for a caller that asks each question itself: during a
// canary, an agent and its user can be decided by two rulesets that want the
// request in different shapes.
func DecideEach(p Principal, ask func(As) (rules.Decision, error)) (rules.Decision, error) {
	d, err := ask(asCaller)
	if err != nil || !d.Allow || !p.Delegated() {
		return d, err
	}
	ud, err := ask(asBehind)
	if err != nil {
		return ud, err
	}
	return both(d, ud), nil
}

// BatchAuthorizer is an Authorizer that decides several requests at once,
// in order. *rules.Engine and rules.Client are.
type BatchAuthorizer interface {
	Authorizer
	EvaluateAll(ctx context.Context, rs []rules.Request) ([]rules.Decision, error)
}

// DecideAll is Decide for several requests of one principal, answered in
// order. With a BatchAuthorizer it asks once rather than once per request.
func DecideAll(ctx context.Context, az Authorizer, p Principal, rs []rules.Request) ([]rules.Decision, error) {
	return DecideAllEach(ctx, az, p, len(rs), func(i int, as As) rules.Request { return as(p, rs[i]) })
}

// DecideAllEach is DecideAll for a caller that makes each of the n requests
// itself, with as.
func DecideAllEach(ctx context.Context, az Authorizer, p Principal, n int, request func(i int, as As) rules.Request) ([]rules.Decision, error) {
	ba, ok := az.(BatchAuthorizer)
	if !ok {
		out := make([]rules.Decision, n)
		for i := range out {
			var err error
			out[i], err = DecideEach(p, func(as As) (rules.Decision, error) { return az.Evaluate(ctx, request(i, as)) })
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	own := make([]rules.Request, n)
	for i := range own {
		own[i] = request(i, asCaller)
	}
	out, err := evaluateAll(ctx, ba, own)
	if err != nil || !p.Delegated() {
		return out, err
	}
	// Only what the agent may do itself is asked for its user.
	var allowed []int
	var users []rules.Request
	for i, d := range out {
		if d.Allow {
			allowed = append(allowed, i)
			users = append(users, request(i, asBehind))
		}
	}
	uds, err := evaluateAll(ctx, ba, users)
	if err != nil {
		return nil, err
	}
	for n, i := range allowed {
		out[i] = both(out[i], uds[n])
	}
	return out, nil
}

// evaluateAll never takes a short answer for a decision.
func evaluateAll(ctx context.Context, ba BatchAuthorizer, rs []rules.Request) ([]rules.Decision, error) {
	if len(rs) == 0 {
		return nil, nil
	}
	ds, err := ba.EvaluateAll(ctx, rs)
	if err != nil {
		return nil, err
	}
	if len(ds) != len(rs) {
		return nil, fmt.Errorf("rules engine: %d decisions for %d requests", len(ds), len(rs))
	}
	return ds, nil
}

// asCaller is r with p as its subject.
func asCaller(p Principal, r rules.Request) rules.Request {
	r.Subject = p.Ref()
	if p.AuthType == "agent" {
		c := maps.Clone(r.Context)
		if c == nil {
			c = map[string]any{}
		}
		c["hops"] = p.Hops
		if p.OnBehalfOf != "" {
			c["onBehalfOf"] = p.OnBehalfOf
		}
		r.Context = c
	}
	return r
}

// asBehind is r with the user behind the agent p as its subject.
func asBehind(p Principal, r rules.Request) rules.Request { return asUser(p, asCaller(p, r)) }

// asUser is asCaller's r with the user behind the agent p as its subject.
func asUser(p Principal, r rules.Request) rules.Request {
	r.Subject = p.User()
	r.Context = maps.Clone(r.Context)
	delete(r.Context, "hops")
	delete(r.Context, "onBehalfOf")
	return r
}

// both is one decision, explained by the agent's half d and the user's ud.
// The agent half's id is the one recorded on the event.
func both(d, ud rules.Decision) rules.Decision {
	d.Allow = ud.Allow
	d.Reasons = mergeSorted(d.Reasons, prefixed("user:", ud.Reasons))
	d.Errors = append(d.Errors, prefixed("user:", ud.Errors)...)
	return d
}

func prefixed(pfx string, ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = pfx + s
	}
	return out
}

func mergeSorted(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}
