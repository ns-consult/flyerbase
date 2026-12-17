package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
)

var meter = otel.Meter("github.com/ns-consult/flyerbase/agent")

// sessions and sessionTokens are what agent rollout checks read, for
// example the candidate's failure rate:
//
//	sum(rate(flyerbase_agent_sessions_total{revision="{{candidate}}",outcome!~"done|ignored"}[10m]))
//	/ sum(rate(flyerbase_agent_sessions_total{revision="{{candidate}}"}[10m]))
var (
	sessions, _ = meter.Int64Counter("flyerbase.agent.sessions",
		metric.WithDescription("Agent sessions ended, by agent, revision, outcome and whether they ran in shadow"))
	sessionTokens, _ = meter.Int64Counter("flyerbase.agent.session_tokens",
		metric.WithDescription("Model tokens used by ended agent sessions, by agent, revision and shadow"))
)

// Router serves every loaded revision of one agent and splits sessions
// between them as the agent's release pointer says. It is the rollout
// Router for kind "agent": the rollouts service writes the pointer, and
// each agent replica applies it here (rollout.WatchPointers).
//
// A session is the unit of traffic. A new session goes to the revision
// rollout.Traffic.Pick chooses for its trigger, which is sticky as the
// weight grows; a session that has already started stays on its revision
// for as long as that revision is served. With Mirror, a session served by
// the stable revision is also run by the candidate in shadow: it calls the
// same read tools, writes nothing, and records agent.v1.shadowStep events.
type Router struct {
	// Revisions are the runtimes this replica can serve, by revision.
	Revisions map[string]*Runtime
	mu        sync.RWMutex
	// Live is the revision served when no rollout is in progress.
	Live    string
	rollout string
	traffic *rollout.Traffic
}

// NewRouter serves runtimes, the first one live until a pointer says
// otherwise.
func NewRouter(runtimes ...*Runtime) (*Router, error) {
	if len(runtimes) == 0 {
		return nil, errors.New("agent router: no revisions")
	}
	r := &Router{Revisions: map[string]*Runtime{}, Live: runtimes[0].revision()}
	name := runtimes[0].name()
	for _, rt := range runtimes {
		if rt.name() != name {
			return nil, fmt.Errorf("agent router: %s and %s are different agents", name, rt.name())
		}
		if rt.Shadow {
			return nil, fmt.Errorf("agent router: %s is a shadow runtime; the router makes its own", rt.revision())
		}
		r.Revisions[rt.revision()] = rt
	}
	return r, nil
}

// Name is the agent's name, the rollout target.
func (r *Router) Name() string {
	for _, rt := range r.Revisions {
		return rt.name()
	}
	return ""
}

// Route implements rollout.Router. Both revisions must be loaded here:
// an agent replica cannot serve a prompt it does not have.
func (r *Router) Route(_ context.Context, spec rollout.Spec, t rollout.Traffic) error {
	if spec.Target != r.Name() {
		return nil // another agent's pointer
	}
	for _, rev := range []string{t.Stable, t.Candidate} {
		if _, ok := r.Revisions[rev]; !ok {
			return fmt.Errorf("agent %s: revision %s is not loaded on this replica", r.Name(), rev)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case t.Weight >= 100:
		r.Live, r.rollout, r.traffic = t.Candidate, "", nil
	case t.Weight <= 0 && !t.Mirror:
		r.Live, r.rollout, r.traffic = t.Stable, "", nil
	default:
		r.Live, r.rollout, r.traffic = t.Stable, spec.ID, &t
	}
	slog.Info("agent traffic", "agent", r.Name(), "rollout", spec.ID, "live", r.Live,
		"candidate", t.Candidate, "weight", t.Weight, "mirror", t.Mirror)
	return nil
}

// current returns the live revision and the split in force, if any.
func (r *Router) current() (string, *rollout.Traffic) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Live, r.traffic
}

// pick returns the runtime that serves a new session and, with Mirror,
// the one that shadows it.
func (r *Router) pick(sessionID string) (live, shadow *Runtime) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.traffic == nil {
		return r.Revisions[r.Live], nil
	}
	t := *r.traffic
	rev := t.Pick(r.rollout, sessionID)
	live = r.Revisions[rev]
	if t.Mirror && rev == t.Stable {
		sh := *r.Revisions[t.Candidate]
		sh.Shadow = true
		shadow = &sh
	}
	return live, shadow
}

// Handle runs a trigger's session on the revision that owns it.
func (r *Router) Handle(ctx context.Context, trigger *event.Event) (*Ended, error) {
	live, shadow := r.pick(trigger.ID)
	if pinned, err := r.started(ctx, trigger, live); err != nil {
		return nil, err
	} else if pinned != nil {
		live, shadow = pinned, nil
	}
	ended, err := live.Handle(ctx, trigger)
	if err != nil || shadow == nil {
		return ended, err
	}
	// The shadow never decides the outcome: its failures are logged, and a
	// retry of the live session reruns it from its own committed steps.
	if _, err := shadow.Handle(ctx, trigger); err != nil {
		slog.Warn("shadow session failed", "agent", shadow.name(), "revision", shadow.revision(), "trigger", trigger.ID, "err", err)
	}
	return ended, nil
}

// started finds another served revision that already began this trigger's
// session, for example before the weight changed or before a rollback, so
// the session finishes where it started instead of running twice.
func (r *Router) started(ctx context.Context, trigger *event.Event, picked *Runtime) (*Runtime, error) {
	r.mu.RLock()
	others := make([]*Runtime, 0, 1)
	if r.traffic != nil {
		for _, rev := range []string{r.traffic.Stable, r.traffic.Candidate} {
			if rt := r.Revisions[rev]; rt != picked {
				others = append(others, rt)
			}
		}
	}
	r.mu.RUnlock()
	for _, rt := range others {
		s, err := rt.load(ctx, trigger)
		if err != nil {
			return nil, fmt.Errorf("%w: load session: %w", ErrRetry, err)
		}
		if len(s.Steps) > 0 && s.Ended == nil {
			return rt, nil
		}
	}
	return nil, nil
}

// Handler serves binary-mode CloudEvents from the trigger dispatcher, like
// Runtime.Handler, routing each to its revision.
func (r *Router) Handler() http.Handler {
	return handler(r.Name(), r.Handle)
}
