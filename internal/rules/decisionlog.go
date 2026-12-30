package rules

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/ns-consult/flyerbase/internal/event"
)

// DecisionMade is the event type of decision log entries.
const DecisionMade = event.TypePrefix + "decision.v1.made"

// Publisher appends an event to a subject. The NATS JetStream publisher in
// cmd/flyerbase-rules implements it; tests use a slice.
type Publisher interface {
	Publish(ctx context.Context, subject string, ev *event.Event) error
}

// LogSink writes every decision to the decision log stream as a CloudEvent.
// Logging never blocks or fails a decision: errors are reported and dropped.
type LogSink struct {
	Pub     Publisher
	Subject string // e.g. fb.acme.dev.decisions
	Source  string // e.g. //flyerbase/projects/acme/envs/dev/rules
}

type decisionData struct {
	Subject  Ref            `json:"subject"`
	Action   string         `json:"action"`
	Resource Ref            `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`
	Allow    bool           `json:"decision"`
	Reasons  []string       `json:"reasons,omitempty"`
	Errors   []string       `json:"errors,omitempty"`
	TookUS   int64          `json:"tookMicros"`
}

// Record implements Sink.
func (s LogSink) Record(ctx context.Context, req Request, d Decision) {
	// Log references, not attribute values: decision logs must not become a
	// second copy of user data.
	strip := func(r Ref) Ref { return Ref{Type: r.Type, ID: r.ID} }
	ev, err := event.New(DecisionMade, d.ID, event.Origin{
		Source: s.Source, AuthType: event.AuthSystem, Sensitivity: event.Confidential,
	}, decisionData{
		Subject: strip(req.Subject), Action: req.Action, Resource: strip(req.Resource),
		Context: req.Context, Allow: d.Allow, Reasons: d.Reasons, Errors: d.Errors,
		TookUS: d.Took.Microseconds(),
	})
	if err != nil {
		slog.WarnContext(ctx, "decision log: build event", "err", err)
		return
	}
	ev.ID = d.ID
	ev.CorrelationID = d.ID
	ev.RulesetRevision = d.Revision
	if err := s.Pub.Publish(ctx, s.Subject, ev); err != nil {
		slog.WarnContext(ctx, "decision log: publish", "err", err, "decision", d.ID)
	}
}

// MarshalEvent is the wire form shared by publishers.
func MarshalEvent(ev *event.Event) ([]byte, error) { return json.Marshal(ev) }
