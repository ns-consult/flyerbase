// Package httproute is the rollout router for an HTTP function that is served
// from two places, such as Cloud Functions and Flyerbase: it writes the weights
// of a Gateway API HTTPRoute's two backends (docs/rollouts.md).
package httproute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/rollout/knative"
)

const prefix = "httproute/"

// Is reports whether a rollout's target is a route: httproute/namespace/name.
func Is(target string) bool {
	return strings.HasPrefix(target, prefix) && strings.Count(target, "/") == 2
}

// Router is the rollout router for these targets. The rollout's revisions are
// the names of two of the route's backends. Every rule that has both gets
// their weights, and the other rules stay as they are. A step that mirrors
// leaves everything with the stable side.
type Router struct{ API *knative.REST }

// route is what the router reads of an HTTPRoute.
type route struct {
	Spec struct {
		Rules []struct {
			BackendRefs []struct {
				Name   string `json:"name"`
				Weight *int   `json:"weight"`
			} `json:"backendRefs"`
		} `json:"rules"`
	} `json:"spec"`
}

// op is one operation of a JSON patch.
type op struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// Route implements rollout.Router.
func (r Router) Route(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
	ns, name, ok := strings.Cut(strings.TrimPrefix(spec.Target, prefix), "/")
	if !Is(spec.Target) || !ok || ns == "" || name == "" {
		return fmt.Errorf("httproute: target %q is not httproute/namespace/name", spec.Target)
	}
	path := fmt.Sprintf("/apis/gateway.networking.k8s.io/v1/namespaces/%s/httproutes/%s", url.PathEscape(ns), url.PathEscape(name))
	var cur route
	if err := r.API.Do(ctx, http.MethodGet, path, "", nil, &cur); err != nil {
		return fmt.Errorf("httproute: read %s/%s: %w", ns, name, err)
	}
	patch, err := plan(cur, t)
	if err != nil {
		return fmt.Errorf("httproute: %s/%s: %w", ns, name, err)
	}
	if len(patch) == 0 {
		return nil
	}
	if err := r.API.Do(ctx, http.MethodPatch, path, "application/json-patch+json", patch, nil); err != nil {
		return fmt.Errorf("httproute: patch %s/%s: %w", ns, name, err)
	}
	return nil
}

// plan is the patch that gives both sides their weights. It fails at the API
// if the backends were changed since they were read.
func plan(cur route, t rollout.Traffic) ([]op, error) {
	if t.Stable == t.Candidate {
		return nil, errors.New("both sides have the same name")
	}
	weights := map[string]int{t.Stable: 100 - t.Weight, t.Candidate: t.Weight}
	var patch []op
	found := false
	for i, rule := range cur.Spec.Rules {
		at := map[string]int{}
		for j, b := range rule.BackendRefs {
			if _, ours := weights[b.Name]; !ours {
				continue
			}
			if _, twice := at[b.Name]; twice {
				return nil, fmt.Errorf("rule %d has two backends %s", i, b.Name)
			}
			at[b.Name] = j
		}
		if len(at) != 2 {
			continue
		}
		found = true
		for _, side := range []string{t.Stable, t.Candidate} {
			j := at[side]
			if w := rule.BackendRefs[j].Weight; w != nil && *w == weights[side] {
				continue
			}
			ref := fmt.Sprintf("/spec/rules/%d/backendRefs/%d", i, j)
			patch = append(patch, op{"test", ref + "/name", side}, op{"add", ref + "/weight", weights[side]})
		}
	}
	if !found {
		return nil, fmt.Errorf("no rule has both backends, %s and %s", t.Stable, t.Candidate)
	}
	return patch, nil
}
