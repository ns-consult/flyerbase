package rules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// Service is what Handler serves: an *Engine, or *Both for a service with
// rules for documents and for files.
type Service interface {
	Evaluate(ctx context.Context, r Request) (Decision, error)
	EvaluateAll(ctx context.Context, rs []Request) ([]Decision, error)
	Shadow(ctx context.Context, qs []ShadowQuestion)
	Plan(ctx context.Context, r PlanRequest) (Plan, error)
	Manifest(ctx context.Context, id string) ([]byte, string, error)
	// Revision is the one that /healthz shows.
	Revision() string
	Candidate() (*RuleSet, rollout.Traffic)
}

// Handler serves the decision API.
//
//	POST /access/v1/evaluation    one AuthZEN evaluation
//	POST /access/v1/evaluations   a batch, answered in order
//	POST /access/v1/plan          Flyerbase extension: partial evaluation for queries
//	GET  /access/v1/manifest      Flyerbase extension: how to shape a request to an imported ruleset (?id=, else the live one's)
//	GET  /healthz                 liveness, with the live and any candidate ruleset revision
//
// Request and response bodies follow the OpenID AuthZEN Authorization API
// 1.0, with Flyerbase details (decision id, revision, reasons) in the
// response context.
func Handler(e Service) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /access/v1/evaluation", func(w http.ResponseWriter, r *http.Request) {
		var req authzenRequest
		if !decode(w, r, &req) {
			return
		}
		d, err := e.Evaluate(r.Context(), req.toRequest())
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, toResponse(d))
	})
	mux.HandleFunc("POST /access/v1/evaluations", func(w http.ResponseWriter, r *http.Request) {
		var batch struct {
			Evaluations []authzenRequest `json:"evaluations"`
		}
		if !decode(w, r, &batch) {
			return
		}
		reqs := make([]Request, len(batch.Evaluations))
		for i, req := range batch.Evaluations {
			reqs[i] = req.toRequest()
		}
		ds, err := e.EvaluateAll(r.Context(), reqs)
		if err != nil {
			fail(w, err)
			return
		}
		out := make([]authzenResponse, len(ds))
		for i, d := range ds {
			out[i] = toResponse(d)
		}
		reply(w, map[string]any{"evaluations": out})
	})
	mux.HandleFunc("POST /access/v1/shadow", func(w http.ResponseWriter, r *http.Request) {
		var batch struct {
			Evaluations []shadowWire `json:"evaluations"`
		}
		if !decode(w, r, &batch) {
			return
		}
		qs := make([]ShadowQuestion, len(batch.Evaluations))
		for i, q := range batch.Evaluations {
			qs[i] = q.toQuestion()
		}
		e.Shadow(r.Context(), qs)
		reply(w, struct{}{})
	})
	mux.HandleFunc("POST /access/v1/plan", func(w http.ResponseWriter, r *http.Request) {
		var req PlanRequest
		if !decode(w, r, &req) {
			return
		}
		req.Subject.restoreDoubles()
		restoreDoubles(req.Context)
		p, err := e.Plan(r.Context(), req)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, p)
	})
	mux.HandleFunc("GET /access/v1/manifest", func(w http.ResponseWriter, r *http.Request) {
		b, id, err := e.Manifest(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(manifestHeader, id)
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		out := map[string]any{"status": "ok", "rulesetRevision": e.Revision()}
		if rs, t := e.Candidate(); rs != nil {
			out["candidate"] = map[string]any{"rulesetRevision": rs.Revision, "weight": t.Weight, "mirror": t.Mirror}
		}
		reply(w, out)
	})
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return otelhttp.NewHandler(mux, "rules")
}

// authzenRequest is the AuthZEN evaluation request. Action is an object with
// a name; Flyerbase adds optional extra entities.
type authzenRequest struct {
	Subject  Ref                   `json:"subject"`
	Action   struct{ Name string } `json:"action"`
	Resource Ref                   `json:"resource"`
	Context  map[string]any        `json:"context,omitempty"`
	Entities []Ref                 `json:"entities,omitempty"`
	At       *time.Time            `json:"at,omitempty"`
	Manifest string                `json:"manifest,omitempty"`
	Shadows  bool                  `json:"shadows,omitempty"`
	Lookup   json.RawMessage       `json:"lookup,omitempty"`
}

// manifestHeader has the id of the manifest in the answer or, with status 409,
// of the one that the request should have been shaped with.
const manifestHeader = "Flyerbase-Rules-Manifest"

func (a authzenRequest) toRequest() Request {
	return Request{Subject: a.Subject, Action: a.Action.Name, Resource: a.Resource, Context: a.Context, Entities: a.Entities, At: a.At, Manifest: a.Manifest, Shadows: a.Shadows, Lookup: a.Lookup}.restoreDoubles()
}

type authzenResponse struct {
	Decision bool `json:"decision"`
	Context  struct {
		ID       string       `json:"id"`
		Revision string       `json:"rulesetRevision"`
		Reasons  []string     `json:"reasons,omitempty"`
		Errors   []string     `json:"errors,omitempty"`
		TookUS   int64        `json:"tookMicros"`
		Shadow   *ShadowOffer `json:"shadow,omitempty"`
	} `json:"context"`
}

func toResponse(d Decision) authzenResponse {
	var r authzenResponse
	r.Decision = d.Allow
	r.Context.ID = d.ID
	r.Context.Revision = d.Revision
	r.Context.Reasons = d.Reasons
	r.Context.Errors = d.Errors
	r.Context.TookUS = d.Took.Microseconds()
	r.Context.Shadow = d.Shadow
	return r
}

// maxBody holds a request about an update of a document of the largest size,
// 1 MiB, with the document as it was and as it would be, both as JSON.
const maxBody = 16 << 20

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := event.Decode(dec, v); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrBadInput) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if me := (*ManifestError)(nil); errors.As(err, &me) {
		w.Header().Set(manifestHeader, me.Want)
		http.Error(w, me.Error(), http.StatusConflict)
		return
	}
	if errors.Is(err, ErrUnavailable) {
		http.Error(w, ErrUnavailable.Error(), http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "evaluation failed", http.StatusInternalServerError)
}
