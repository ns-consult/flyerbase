package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// The Cedar actions of the API, on resource BatchJob::"{job}". A ruleset that
// doesn't declare one denies it, so jobs are closed until a rule opens them.
const (
	StartAction  = "startRun"
	ReadAction   = "readRun"
	CancelAction = "cancelRun"
)

// API is how server code runs jobs:
//
//	POST /v1/jobs/{job}/runs                 {"id": "...", "data": ...}
//	GET  /v1/jobs/{job}/runs/{run}
//	POST /v1/jobs/{job}/runs/{run}/cancel
//
// Each answers with the run. Starting answers 201 for a new run, and 200 for one
// that has the id already.
type API struct {
	Env   Env
	Rules caller.Authorizer
	// Source is the CloudEvents source of the events of the runs it starts.
	Source string
	// Verifier and TrustPayloadHeader configure caller.Authenticator.
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
	// Live gives users' current roles; see dataapi.API.Live.
	Live caller.LiveDirectory
}

// Register adds the endpoints to mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/jobs/{job}/runs", a.as(StartAction, a.start))
	mux.HandleFunc("GET /v1/jobs/{job}/runs/{run}", a.as(ReadAction, func(r *http.Request, _ caller.Principal) (int, Run, error) {
		run, err := a.Env.Get(r.Context(), r.PathValue("job"), r.PathValue("run"))
		return http.StatusOK, run, err
	}))
	mux.HandleFunc("POST /v1/jobs/{job}/runs/{run}/cancel", a.as(CancelAction, func(r *http.Request, _ caller.Principal) (int, Run, error) {
		run, err := a.Env.Cancel(r.Context(), r.PathValue("job"), r.PathValue("run"))
		return http.StatusOK, run, err
	}))
}

func (a *API) start(r *http.Request, p caller.Principal) (int, Run, error) {
	var body struct {
		ID   string          `json:"id"`
		Data json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) { // nothing is a run without data
		return 0, Run{}, fmt.Errorf("%w: body: %w", ErrInvalid, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, Run{}, fmt.Errorf("%w: body: something follows the object", ErrInvalid)
	}
	run, isNew, err := a.Env.Start(r.Context(), r.PathValue("job"), body.ID, body.Data, event.Origin{
		Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: r.Header.Get("Traceparent"),
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal,
	})
	if isNew {
		return http.StatusCreated, run, err
	}
	return http.StatusOK, run, err
}

// as does what the rules let the caller do.
func (a *API) as(action string, do func(*http.Request, caller.Principal) (int, Run, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := caller.Authenticator{Verifier: a.Verifier, TrustPayloadHeader: a.TrustPayloadHeader, Live: a.Live}.Principal(r)
		if errors.Is(err, caller.ErrUnauthenticated) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			fail(w, http.StatusUnauthorized, "invalid token")
			return
		} else if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4*MaxData)
		status, run := 0, Run{}
		if err = ValidName(r.PathValue("job")); err == nil {
			err = a.authorize(r.Context(), p, action, r.PathValue("job"))
		}
		if err == nil {
			status, run, err = do(r, p)
		}
		var tooBig *http.MaxBytesError
		switch {
		case err == nil:
			reply(w, status, run)
		case errors.Is(err, errDenied):
			fail(w, http.StatusForbidden, "permission denied")
		case errors.As(err, &tooBig):
			fail(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a run's data has at most %d bytes", MaxData))
		case errors.Is(err, ErrInvalid):
			fail(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrNotFound):
			fail(w, http.StatusNotFound, "not found")
		case errors.Is(err, rules.ErrUnavailable):
			fail(w, http.StatusServiceUnavailable, "the rules can't decide right now; try again")
		default:
			slog.ErrorContext(r.Context(), "job run", "action", action, "job", r.PathValue("job"), "err", err)
			fail(w, http.StatusInternalServerError, "internal error")
		}
	}
}

var errDenied = errors.New("permission denied")

func (a *API) authorize(ctx context.Context, p caller.Principal, action, job string) error {
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{
		Action:   action,
		Resource: rules.Ref{Type: "BatchJob", ID: job, Properties: map[string]any{}},
	})
	if rules.IsBadInput(err) {
		return errDenied // the ruleset doesn't declare it
	}
	if err != nil {
		return err
	}
	if !d.Allow {
		return errDenied
	}
	return nil
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"error": msg})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
