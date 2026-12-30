package rules

import (
	"context"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
)

// DecisionDiverged is emitted when a shadow ruleset disagrees with the one
// that enforced the decision.
const DecisionDiverged = event.DecisionDiverged

// shadowEvaluations counts shadow evaluations by candidate revision and
// whether they diverged. A rollout check on the divergence rate:
//
//	sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}",diverged="true"}[5m]))
//	/ sum(rate(flyerbase_rules_shadow_evaluations_total{candidate="{{candidate}}"}[5m]))
var shadowEvaluations, _ = meter.Int64Counter(
	"flyerbase.rules.shadow_evaluations",
	metric.WithDescription("Shadow ruleset evaluations, by candidate revision and whether they diverged"))

type staged struct {
	rs      *RuleSet
	rollout string
	traffic rollout.Traffic
}

func candidateOf(c *staged) string {
	if c == nil {
		return ""
	}
	return c.rs.Revision
}

// Stage makes rs the candidate ruleset of a rollout, split as t says:
// subjects in the candidate cohort are enforced by rs, everyone else by the
// live ruleset, and the other ruleset is evaluated in shadow. Weight 100
// promotes rs to live; weight 0 without mirror clears the candidate.
func (e *Engine) Stage(rolloutID string, rs *RuleSet, t rollout.Traffic) {
	switch {
	case t.Weight >= 100:
		e.Use(rs)
		e.candidate.Store(nil)
	case t.Idle():
		e.candidate.Store(nil)
	default:
		t.Candidate = rs.Revision
		e.candidate.Store(&staged{rs: rs, rollout: rolloutID, traffic: t})
	}
}

// Candidate returns the staged ruleset and its split, or nil.
func (e *Engine) Candidate() (*RuleSet, rollout.Traffic) {
	c := e.candidate.Load()
	if c == nil {
		return nil, rollout.Traffic{}
	}
	return c.rs, c.traffic
}

// Router is the rollout router for kind "ruleset". Lookup finds a ruleset
// by revision, for example from the directories the service has loaded.
type Router struct {
	Engine *Engine
	Lookup func(ctx context.Context, revision string) (*RuleSet, error)
}

// Route implements rollout.Router.
func (r Router) Route(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
	if live := r.Engine.RuleSet(); t.Idle() {
		if !live.Is(spec.Stable) && !live.Is(spec.Candidate) {
			return fmt.Errorf("live ruleset is %s, not the rollout's stable %s", live.Revision, spec.Stable)
		}
		if live.Is(spec.Candidate) && !live.Is(spec.Stable) { // a rollback after promotion
			rs, err := r.Lookup(ctx, spec.Stable)
			if err != nil {
				return err
			}
			r.Engine.Use(rs)
		}
		r.Engine.Stage(spec.ID, nil, t)
		return nil
	}
	rs, err := r.Lookup(ctx, spec.Candidate)
	if err != nil {
		return err
	}
	if !rs.Is(spec.Candidate) {
		return fmt.Errorf("lookup returned %s for %s", rs.Revision, spec.Candidate)
	}
	r.Engine.Stage(spec.ID, rs, t)
	return nil
}

type divergenceData struct {
	Subject  Ref    `json:"subject"`
	Action   string `json:"action"`
	Resource Ref    `json:"resource"`
	Enforced side   `json:"enforced"`
	Shadow   side   `json:"shadow"`
}

type side struct {
	Revision string   `json:"rulesetRevision"`
	Allow    bool     `json:"decision"`
	Reasons  []string `json:"reasons,omitempty"`
	Errors   []string `json:"errors,omitempty"`
}

// Diverged implements DivergenceSink: a decision.v1.diverged event on the
// decision log subject, caused by the decision it shadows.
func (s LogSink) Diverged(ctx context.Context, req Request, enforced, shadow Decision) {
	strip := func(r Ref) Ref { return Ref{Type: r.Type, ID: r.ID} }
	ev, err := event.New(DecisionDiverged, enforced.ID, event.Origin{
		Source: s.Source, AuthType: event.AuthSystem, Sensitivity: event.Confidential,
	}, divergenceData{
		Subject: strip(req.Subject), Action: req.Action, Resource: strip(req.Resource),
		Enforced: side{enforced.Revision, enforced.Allow, enforced.Reasons, enforced.Errors},
		Shadow:   side{shadow.Revision, shadow.Allow, shadow.Reasons, shadow.Errors},
	})
	if err != nil {
		slog.WarnContext(ctx, "decision log: build divergence", "err", err)
		return
	}
	ev.CorrelationID = enforced.ID
	ev.CausationID = enforced.ID
	ev.RulesetRevision = enforced.Revision
	if err := s.Pub.Publish(ctx, s.Subject, ev); err != nil {
		slog.WarnContext(ctx, "decision log: publish divergence", "err", err, "decision", enforced.ID)
	}
}
