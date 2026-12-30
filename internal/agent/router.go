package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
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
	// shadowComparisons counts mirrored sessions by whether the candidate's
	// shadow asked for the same writes as the stable revision, for a
	// divergence gate:
	//
	//	sum(rate(flyerbase_agent_shadow_comparisons_total{candidate="{{candidate}}",diverged!="false"}[10m]))
	//	/ sum(rate(flyerbase_agent_shadow_comparisons_total{candidate="{{candidate}}"}[10m]))
	shadowComparisons, _ = meter.Int64Counter("flyerbase.agent.shadow_comparisons",
		metric.WithDescription("Mirrored agent sessions compared with the candidate's shadow, by agent, stable, candidate and diverged (true, false or error)"))
)

// Comparison is one mirrored session: what the stable revision did against
// what the candidate's shadow asked for, compared like Replay does.
type Comparison struct {
	Agent     string   `json:"agent"`
	Trigger   string   `json:"trigger"`
	Stable    string   `json:"stable"`
	Candidate string   `json:"candidate"`
	Diverged  bool     `json:"diverged"`
	Diff      []string `json:"diff,omitempty"`
	// Error is set when the shadow failed or a session could not be read;
	// it counts as diverged="error".
	Error string `json:"error,omitempty"`
}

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
	// OnCompare, when set, hears each mirrored session's comparison.
	OnCompare func(Comparison)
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
func (r *Router) Route(ctx context.Context, spec rollout.Spec, t rollout.Traffic) error {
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
	case t.Idle():
		r.Live, r.rollout, r.traffic = t.Stable, "", nil
	default:
		r.Live, r.rollout, r.traffic = t.Stable, spec.ID, &t
	}
	slog.InfoContext(ctx, "agent traffic", "agent", r.Name(), "rollout", spec.ID, "live", r.Live,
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
func (r *Router) pick(sessionID string, attrs rollout.Attrs) (live, shadow *Runtime) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.traffic == nil {
		return r.Revisions[r.Live], nil
	}
	t := *r.traffic
	rev := t.PickFor(r.rollout, sessionID, attrs)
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
	live, shadow := r.pick(trigger.ID, trigger.Attribute)
	if pinned, err := r.started(ctx, trigger, live); err != nil {
		return nil, err
	} else if pinned != nil {
		live, shadow = pinned, nil
	}
	ended, err := live.Handle(ctx, trigger)
	if err != nil || shadow == nil {
		return ended, err
	}
	// The shadow never decides the outcome: its failures are logged and
	// counted, and a retry of the live session reruns it from its own
	// committed steps.
	_, serr := shadow.Handle(ctx, trigger)
	if serr != nil {
		slog.WarnContext(ctx, "shadow session failed", "agent", shadow.name(), "revision", shadow.revision(), "trigger", trigger.ID, "err", serr)
	}
	r.record(ctx, compareMirrored(ctx, trigger, live, ended, shadow, serr))
	return ended, nil
}

// compareMirrored compares a live session with its shadow: the outcome,
// then the writes each asked for.
func compareMirrored(ctx context.Context, trigger *event.Event, live *Runtime, ended *Ended, shadow *Runtime, serr error) Comparison {
	c := Comparison{Agent: live.name(), Trigger: trigger.ID, Stable: live.revision(), Candidate: shadow.revision()}
	fail := func(err error) Comparison { c.Diverged, c.Error = true, err.Error(); return c }
	if serr != nil {
		return fail(serr)
	}
	ls, err := live.load(ctx, trigger)
	if err != nil {
		return fail(err)
	}
	ss, err := shadow.load(ctx, trigger)
	if err != nil {
		return fail(err)
	}
	if ss.Ended == nil {
		return fail(errors.New("shadow session did not end"))
	}
	c.Diff = DiffWrites(writesOf(ls.Steps, live.Tools), writesOf(ss.Steps, shadow.Tools))
	if ended.Outcome != ss.Ended.Outcome {
		c.Diff = append([]string{fmt.Sprintf("outcome: %s -> %s", ended.Outcome, ss.Ended.Outcome)}, c.Diff...)
	}
	c.Diverged = len(c.Diff) > 0
	return c
}

func (r *Router) record(ctx context.Context, c Comparison) {
	label := "false"
	switch {
	case c.Error != "":
		label = "error"
	case c.Diverged:
		label = "true"
		slog.InfoContext(ctx, "shadow diverged", "agent", c.Agent, "trigger", c.Trigger, "stable", c.Stable, "candidate", c.Candidate, "diff", c.Diff)
	}
	shadowComparisons.Add(ctx, 1, metric.WithAttributes(attribute.String("agent", c.Agent),
		attribute.String("stable", c.Stable), attribute.String("candidate", c.Candidate), attribute.String("diverged", label)))
	if r.OnCompare != nil {
		r.OnCompare(c)
	}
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
