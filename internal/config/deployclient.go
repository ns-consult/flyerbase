package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Remote does over a DeployAPI what Env does by itself.
type Remote struct {
	deploytoken.Client
}

// refused are the refusals of the API that are errors of this package.
var refused = map[string]error{"invalid": ErrInvalid, "not_found": ErrNotFound, "conflict": ErrConflict}

// call sends one request for a set. Only one that changes nothing may go out again.
func (r Remote) call(ctx context.Context, again bool, method, set, what string, body []byte, out any) error {
	if err := ValidSet(set); err != nil {
		return err
	}
	return r.Call(ctx, again, method, "/v1/flags/"+set+what, body, out, refused)
}

// Current is Env.Current over the API.
func (r Remote) Current(ctx context.Context, set string) (*Revision, error) {
	var out published
	if err := r.call(ctx, true, http.MethodGet, set, "", nil, &out); err != nil {
		return nil, err
	}
	return out.revision(), nil
}

// History is Env.History over the API.
func (r Remote) History(ctx context.Context, set string) ([]Revision, error) {
	var all []*published
	if err := r.call(ctx, true, http.MethodGet, set, "/history", nil, &all); err != nil {
		return nil, err
	}
	out := make([]Revision, len(all))
	for i, p := range all {
		out[i] = *p.revision()
	}
	return out, nil
}

// Diff is Env.Diff over the API.
func (r Remote) Diff(ctx context.Context, set string, revisions ...string) (*RevisionDiff, error) {
	var out RevisionDiff
	if err := r.call(ctx, true, http.MethodGet, set, "/diff?"+url.Values{"revision": revisions}.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DryRun is Env.DryRun over the API.
func (r Remote) DryRun(ctx context.Context, set string, raw []byte) (string, error) {
	if _, err := Parse(raw); err != nil { // before anything is sent
		return "", err
	}
	var out said
	err := r.call(ctx, true, http.MethodPost, set, "/compare", raw, &out)
	return out.Text, err
}

// Publish is Env.Publish over the API, which knows by itself who publishes.
func (r Remote) Publish(ctx context.Context, set string, raw []byte, _ event.Origin) (*Revision, error) {
	if _, err := Parse(raw); err != nil {
		return nil, err
	}
	var out changed
	if err := r.call(ctx, false, http.MethodPost, set, "/publish", raw, &out); err != nil {
		return nil, err
	}
	return out.Revision.revision(), nil
}

// Rollback is Env.Rollback over the API.
func (r Remote) Rollback(ctx context.Context, set, revision string, _ event.Origin) (*Revision, error) {
	raw, err := json.Marshal(map[string]string{"revision": revision})
	if err != nil {
		return nil, err
	}
	var out changed
	if err := r.call(ctx, false, http.MethodPost, set, "/rollback", raw, &out); err != nil {
		return nil, err
	}
	return out.Revision.revision(), nil
}
