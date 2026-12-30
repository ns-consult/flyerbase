package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
)

// maxSet is the largest flag set that the deploy API takes. The log takes messages of
// up to 1 MiB.
const maxSet = 1 << 20

// DeployAPI lets the holder of a deploy token (internal/deploytoken) do over HTTP what
// `flyerbase config` does with NATS, for the flag sets that the token names.
// docs/config.md lists the requests.
type DeployAPI struct {
	Env Env
	// Verifier checks tokens for the audience of deploy tokens, and no other.
	Verifier *authn.Verifier
}

// published is a Revision as the API gives it, with when it was made and by which
// credential.
type published struct {
	Updated
	Sequence uint64    `json:"sequence"`
	Time     time.Time `json:"time"`
	By       string    `json:"by,omitempty"`
}

func publishedOf(r *Revision) *published {
	if r == nil {
		return nil
	}
	return &published{Updated: r.Updated, Sequence: r.Sequence, Time: r.Event.Time, By: r.Event.AuthID}
}

func (p *published) revision() *Revision {
	if p == nil {
		return nil
	}
	return &Revision{Updated: p.Updated, Sequence: p.Sequence, Event: &event.Event{Time: p.Time, AuthID: p.By}}
}

// said is the answer to a dry run.
type said struct {
	Text string `json:"text"`
}

// changed is the answer to a publish or a rollback: null if that was the current
// revision already.
type changed struct {
	Revision *published `json:"revision"`
}

// deployCall is one request whose caller may do this with the set.
type deployCall struct {
	http.ResponseWriter
	*http.Request
	claims *deploytoken.Claims
	set    string
}

// Handler serves the API under /v1/flags/.
func (a *DeployAPI) Handler() http.Handler {
	mux := http.NewServeMux()
	for pattern, h := range map[string]func(deployCall) (any, error){
		"GET /v1/flags/{set}":           a.current,
		"GET /v1/flags/{set}/history":   a.history,
		"GET /v1/flags/{set}/diff":      a.diff,
		"POST /v1/flags/{set}/compare":  a.compare,
		"POST /v1/flags/{set}/publish":  a.publish,
		"POST /v1/flags/{set}/rollback": a.rollback,
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { a.serve(w, r, h) })
	}
	return mux
}

func (a *DeployAPI) serve(w http.ResponseWriter, r *http.Request, h func(deployCall) (any, error)) {
	w.Header().Set("Cache-Control", "no-store")
	claims, ok := deploytoken.Caller(w, r, a.Verifier)
	if !ok {
		return
	}
	c := deployCall{w, r, claims, r.PathValue("set")}
	// Before anything else, so that a refusal says nothing about what there is.
	if ValidSet(c.set) != nil || !claims.Flags(c.set) {
		deploytoken.Answer(w, http.StatusForbidden, "forbidden", "this credential doesn't allow that")
		return
	}
	out, err := h(c)
	var tooLong *http.MaxBytesError
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	case errors.As(err, &tooLong):
		deploytoken.Answer(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("a flag set has at most %d bytes", maxSet))
	case errors.Is(err, ErrInvalid):
		deploytoken.Answer(w, http.StatusBadRequest, "invalid", err.Error())
	case errors.Is(err, ErrNotFound):
		deploytoken.Answer(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrConflict):
		deploytoken.Answer(w, http.StatusConflict, "conflict", err.Error())
	case r.Context().Err() != nil:
	default:
		slog.ErrorContext(r.Context(), "config: deploy API", "set", c.set, "err", err)
		deploytoken.Answer(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

// origin is who a revision is by: the credential, and who used it.
func (a *DeployAPI) origin(c deployCall) event.Origin {
	return event.Origin{Source: fmt.Sprintf("//flyerbase/projects/%s/envs/%s/config", a.Env.Project, a.Env.Env),
		AuthType: event.AuthOperator, AuthID: c.claims.Name, Operator: c.claims.By, Sensitivity: event.Internal}
}

func (c deployCall) body() ([]byte, error) {
	return io.ReadAll(http.MaxBytesReader(c.ResponseWriter, c.Body, maxSet))
}

func (a *DeployAPI) current(c deployCall) (any, error) {
	r, err := a.Env.Current(c.Context(), c.set)
	return publishedOf(r), err
}

func (a *DeployAPI) history(c deployCall) (any, error) {
	all, err := a.Env.History(c.Context(), c.set)
	if err != nil {
		return nil, err
	}
	out := make([]*published, len(all))
	for i := range all {
		out[i] = publishedOf(&all[i])
	}
	return out, nil
}

// diff compares the revisions of the query's "revision", of which there are one or two.
func (a *DeployAPI) diff(c deployCall) (any, error) {
	revisions := c.URL.Query()["revision"]
	if len(revisions) != 1 && len(revisions) != 2 {
		return nil, fmt.Errorf("%w: name one or two revisions", ErrInvalid)
	}
	return a.Env.Diff(c.Context(), c.set, revisions...)
}

func (a *DeployAPI) compare(c deployCall) (any, error) {
	raw, err := c.body()
	if err != nil {
		return nil, err
	}
	text, err := a.Env.DryRun(c.Context(), c.set, raw)
	return said{text}, err
}

func (a *DeployAPI) publish(c deployCall) (any, error) {
	raw, err := c.body()
	if err != nil {
		return nil, err
	}
	r, err := a.Env.Publish(c.Context(), c.set, raw, a.origin(c))
	return a.log(c, r, err)
}

func (a *DeployAPI) rollback(c deployCall) (any, error) {
	raw, err := c.body()
	if err != nil {
		return nil, err
	}
	var in struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	r, err := a.Env.Rollback(c.Context(), c.set, in.Revision, a.origin(c))
	return a.log(c, r, err)
}

func (a *DeployAPI) log(c deployCall, r *Revision, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if r != nil {
		slog.Info("config: published", "set", c.set, "revision", r.Revision, "credential", c.claims.Name, "by", c.claims.By)
	}
	return changed{publishedOf(r)}, nil
}
