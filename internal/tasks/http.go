package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// EnqueueAction is the Cedar action an enqueue asks for, on resource
// TaskQueue::"{queue}". A ruleset that does not declare it denies every
// enqueue, so queues are closed until a rule opens them.
const EnqueueAction = "enqueue"

// API is the enqueue endpoint:
//
//	POST /v1/queues/{queue}/tasks
//	{"data": ..., "id": "optional", "scheduleTime": "RFC 3339", "scheduleDelaySeconds": 30}
//
// It answers 201 with Enqueued; duplicate is true when the id is taken by a
// task of the queue (see Task.ID), which is then not enqueued again, and pending
// when that one hasn't finished.
type API struct {
	Env   Env
	Rules caller.Authorizer
	// Source is the CloudEvents source of the events this API writes.
	Source string
	// Verifier and TrustPayloadHeader configure caller.Authenticator.
	Verifier           caller.TokenVerifier
	TrustPayloadHeader bool
	// Live gives users' current roles; see dataapi.API.Live.
	Live caller.LiveDirectory
}

// Request is the body of an enqueue.
type Request struct {
	Data                 json.RawMessage `json:"data"`
	ID                   string          `json:"id,omitempty"`
	ScheduleTime         time.Time       `json:"scheduleTime,omitzero"`
	ScheduleDelaySeconds float64         `json:"scheduleDelaySeconds,omitempty"`
}

// MaxDelay is how far ahead a task may be scheduled, as in Cloud Tasks.
const MaxDelay = 30 * 24 * time.Hour

// Register adds the endpoint to mux.
func (a *API) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/queues/{queue}/tasks", a.serve)
}

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	queue := r.PathValue("queue")
	p, err := caller.Authenticator{Verifier: a.Verifier, TrustPayloadHeader: a.TrustPayloadHeader, Live: a.Live}.Principal(r)
	if err != nil {
		if errors.Is(err, caller.ErrUnauthenticated) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var req Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "body: " + err.Error()})
		return
	}
	t, err := req.task(time.Now())
	if err == nil {
		err = ValidQueue(queue)
	}
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := a.authorize(r.Context(), p, queue); errors.Is(err, errDenied) {
		reply(w, http.StatusForbidden, map[string]string{"error": "permission denied"})
		return
	} else if errors.Is(err, rules.ErrUnavailable) {
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "the rules can't decide right now; try again"})
		return
	} else if err != nil {
		slog.ErrorContext(r.Context(), "enqueue rules", "queue", queue, "err", err)
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	out, err := a.Env.Enqueue(r.Context(), queue, t, event.Origin{
		Source: a.Source, AuthType: p.AuthType, AuthID: p.ID, TraceParent: r.Header.Get("Traceparent"),
		OnBehalfOf: p.OnBehalfOf, AgentRevision: p.AgentRev, FunctionRevision: p.FunctionRev, Sensitivity: event.Internal,
	})
	if err != nil {
		slog.ErrorContext(r.Context(), "enqueue", "queue", queue, "err", err)
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	reply(w, http.StatusCreated, out)
}

func (req Request) task(now time.Time) (Task, error) {
	if len(req.Data) == 0 {
		return Task{}, errors.New("data is required")
	}
	if len(req.ID) > 500 || !utf8.ValidString(req.ID) {
		return Task{}, errors.New("id: at most 500 bytes of UTF-8")
	}
	if !req.ScheduleTime.IsZero() && req.ScheduleDelaySeconds != 0 {
		return Task{}, errors.New("set scheduleTime or scheduleDelaySeconds, not both")
	}
	if req.ScheduleDelaySeconds < 0 {
		return Task{}, errors.New("scheduleDelaySeconds is negative")
	}
	t := Task{Data: req.Data, ID: req.ID, At: req.ScheduleTime,
		Delay: time.Duration(req.ScheduleDelaySeconds * float64(time.Second))}
	if t.Delay > MaxDelay || (!t.At.IsZero() && t.At.Sub(now) > MaxDelay) {
		return Task{}, errors.New("a task can be scheduled at most 30 days ahead")
	}
	return t, nil
}

func (a *API) authorize(ctx context.Context, p caller.Principal, queue string) error {
	d, err := caller.Decide(ctx, a.Rules, p, rules.Request{
		Action:   EnqueueAction,
		Resource: rules.Ref{Type: "TaskQueue", ID: queue, Properties: map[string]any{}},
	})
	if rules.IsBadInput(err) {
		// A ruleset without TaskQueue or enqueue is a closed queue.
		return errDenied
	}
	if err != nil {
		return err
	}
	if !d.Allow {
		return errDenied
	}
	return nil
}

var errDenied = errors.New("permission denied")

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
