package caller

import (
	"context"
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
	d, err := az.Evaluate(ctx, r)
	if err != nil || !d.Allow || !p.Delegated() {
		return d, err
	}

	u := r
	u.Subject = p.User()
	u.Context = maps.Clone(r.Context)
	delete(u.Context, "hops")
	delete(u.Context, "onBehalfOf")
	ud, err := az.Evaluate(ctx, u)
	if err != nil {
		return ud, err
	}
	// One decision, explained by both halves. The agent half's id is the
	// one recorded on the event.
	d.Allow = ud.Allow
	d.Reasons = mergeSorted(d.Reasons, prefixed("user:", ud.Reasons))
	d.Errors = append(d.Errors, prefixed("user:", ud.Errors)...)
	return d, nil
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
