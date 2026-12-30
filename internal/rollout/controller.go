package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Event types the engine emits. Subjects are the rollout id.
const (
	RevisionPromoted   = event.TypePrefix + "revision.v1.promoted"
	RevisionRolledBack = event.TypePrefix + "revision.v1.rolledBack"
	RolloutProgressed  = event.TypePrefix + "rollout.v1.progressed"
)

// Router applies a traffic split for one kind of artifact. It must be
// idempotent: the controller calls it again after restarts. Weight 100 with
// Mirror false means the candidate is now the stable revision.
type Router interface {
	Route(ctx context.Context, spec Spec, t Traffic) error
}

// RouterFunc adapts a function to Router.
type RouterFunc func(ctx context.Context, spec Spec, t Traffic) error

// Route implements Router.
func (f RouterFunc) Route(ctx context.Context, spec Spec, t Traffic) error { return f(ctx, spec, t) }

// Metrics answers a check's query. ok is false when there are no samples.
type Metrics interface {
	Value(ctx context.Context, query string) (v float64, ok bool, err error)
}

// Emitter records rollout events, normally on the deploy subject of the log.
type Emitter interface {
	Emit(ctx context.Context, ev *event.Event) error
}

// Controller runs the state machine. It holds no rollout state of its own,
// so one controller can drive many rollouts from any store.
type Controller struct {
	Routers map[Kind]Router
	Metrics Metrics
	Emitter Emitter
	Source  string // CloudEvents source, e.g. //flyerbase/rollouts
	Now     func() time.Time
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Controller) router(k Kind) (Router, error) {
	if k == KindRelease {
		return releaseRouter{c}, nil
	}
	r, ok := c.Routers[k]
	if !ok {
		return nil, fmt.Errorf("no router for kind %q", k)
	}
	return r, nil
}

// Reconcile advances r as far as it can now and returns when to call again
// (0 when the rollout is finished). It mutates r.Status; the caller stores it.
func (c *Controller) Reconcile(ctx context.Context, r *Rollout) (time.Duration, error) {
	if r.Status.Phase.Terminal() {
		return 0, nil
	}
	rt, err := c.router(r.Spec.Kind)
	if err != nil {
		return 0, err
	}
	now := c.now()
	every := r.Spec.interval()

	if r.Status.Phase == Pending {
		if err := r.Spec.Validate(); err != nil {
			return 0, err
		}
		// Phase stays Pending until the first step is routed, so a router
		// error is retried from the start.
		r.Status = Status{}
		if err := c.enter(ctx, rt, r, 0, 0, now); err != nil {
			return every, err
		}
		return c.wait(r, now), nil
	}

	// Checks run whenever a candidate sees traffic, paused or not: this
	// step's weight, mirror or cohorts, or an earlier wave already promoted.
	if r.Status.Weight > 0 || r.Status.Mirror || r.Status.Wave > 0 || len(r.Spec.cohortsAt(r.Status.Step)) > 0 {
		breached, why, err := c.check(ctx, r)
		if err != nil {
			slog.WarnContext(ctx, "rollout: metrics", "rollout", r.Spec.ID, "err", err)
		}
		if breached {
			r.By = nil // nobody's doing
			return 0, c.rollback(ctx, rt, r, why, now)
		}
	}

	step := r.Spec.Strategy.Steps[r.Status.Step]
	if now.Sub(r.Status.StepStarted) < step.Hold {
		return c.wait(r, now), nil
	}
	if step.Pause && !r.Status.Resumed {
		if r.Status.Phase != Paused {
			r.Status.Phase, r.Status.Updated = Paused, now
			r.Status.Message = fmt.Sprintf("paused at step %d, waiting for resume", r.Status.Step)
		}
		return every, nil
	}
	next, wave := r.Status.Step+1, r.Status.Wave
	if next == len(r.Spec.Strategy.Steps) {
		if wave+1 >= len(r.Spec.Waves()) {
			return 0, c.promote(ctx, rt, r, now)
		}
		// This wave is done: the next one starts from the first step,
		// with every earlier wave on its candidate.
		next, wave = 0, wave+1
	}
	if err := c.enter(ctx, rt, r, wave, next, now); err != nil {
		return every, err
	}
	return c.wait(r, now), nil
}

// wait is the time until the next thing can happen: the end of the hold, or
// the next check, whichever comes first.
func (c *Controller) wait(r *Rollout, now time.Time) time.Duration {
	every := r.Spec.interval()
	left := r.Spec.Strategy.Steps[r.Status.Step].Hold - now.Sub(r.Status.StepStarted)
	if left > 0 && left < every {
		return left
	}
	return every
}

func (c *Controller) enter(ctx context.Context, rt Router, r *Rollout, wave, i int, now time.Time) error {
	st := r.Spec.Strategy.Steps[i]
	cohorts := r.Spec.cohortsAt(i)
	t := Traffic{Stable: r.Spec.Stable, Candidate: r.Spec.Candidate, Weight: st.Weight, Mirror: st.Mirror,
		Cohorts: cohorts, Wave: wave}
	if err := rt.Route(ctx, r.Spec, t); err != nil {
		if len(r.Spec.Waves()) > 1 {
			return fmt.Errorf("route wave %d step %d: %w", wave, i, err)
		}
		return fmt.Errorf("route step %d: %w", i, err)
	}
	r.Status.Phase = Progressing
	r.Status.Wave, r.Status.Step, r.Status.Weight, r.Status.Mirror = wave, i, st.Weight, st.Mirror
	r.Status.StepStarted, r.Status.Updated, r.Status.Resumed = now, now, false
	r.Status.Failures = nil
	var b strings.Builder
	if n := len(r.Spec.Waves()); n > 1 {
		fmt.Fprintf(&b, "wave %d/%d ", wave+1, n)
	}
	fmt.Fprintf(&b, "step %d: %d%%", i, st.Weight)
	if st.Mirror {
		b.WriteString(" + mirror")
	}
	if len(cohorts) > 0 {
		names := make([]string, len(cohorts))
		for k, co := range cohorts {
			names[k] = co.Name
			if names[k] == "" {
				names[k] = co.Attribute + "=" + strings.Join(co.Values, ",")
			}
		}
		b.WriteString(" + cohorts " + strings.Join(names, ", "))
	}
	r.Status.Message = b.String()
	c.emit(ctx, r, RolloutProgressed)
	return nil
}

func (c *Controller) promote(ctx context.Context, rt Router, r *Rollout, now time.Time) error {
	last := len(r.Spec.Waves()) - 1
	if err := rt.Route(ctx, r.Spec, Traffic{Stable: r.Spec.Stable, Candidate: r.Spec.Candidate, Weight: 100, Wave: last}); err != nil {
		return fmt.Errorf("promote: %w", err)
	}
	r.Status.Wave = last
	r.Status.Phase, r.Status.Weight, r.Status.Mirror, r.Status.Updated = Promoted, 100, false, now
	r.Status.Message = r.Spec.Candidate + " promoted"
	c.emit(ctx, r, RevisionPromoted)
	return nil
}

func (c *Controller) rollback(ctx context.Context, rt Router, r *Rollout, why string, now time.Time) error {
	if err := rt.Route(ctx, r.Spec, Traffic{Stable: r.Spec.Stable, Candidate: r.Spec.Candidate}); err != nil {
		return fmt.Errorf("rollback: %w", err)
	}
	r.Status.Phase, r.Status.Weight, r.Status.Mirror, r.Status.Updated = RolledBack, 0, false, now
	r.Status.Message = why
	c.emit(ctx, r, RevisionRolledBack)
	return nil
}

// check evaluates every check once. It returns true when one has breached
// more times in a row than it tolerates.
func (c *Controller) check(ctx context.Context, r *Rollout) (bool, string, error) {
	if c.Metrics == nil || len(r.Spec.Strategy.Checks) == 0 {
		return false, "", nil
	}
	if r.Status.Failures == nil {
		r.Status.Failures = map[string]int{}
	}
	var errs []error
	for _, ck := range r.Spec.Strategy.Checks {
		v, ok, err := c.Metrics.Value(ctx, expand(ck.Query, r.Spec))
		if err != nil {
			// An unreachable metrics backend is not evidence against the
			// candidate. Hold the step instead of failing it.
			errs = append(errs, fmt.Errorf("%s: %w", ck.Name, err))
			continue
		}
		bad, why := breach(ck, v, ok)
		if !bad {
			r.Status.Failures[ck.Name] = 0
			continue
		}
		r.Status.Failures[ck.Name]++
		if r.Status.Failures[ck.Name] > ck.FailureLimit {
			return true, fmt.Sprintf("check %s failed: %s", ck.Name, why), errors.Join(errs...)
		}
	}
	return false, "", errors.Join(errs...)
}

func breach(ck Check, v float64, ok bool) (bool, string) {
	switch {
	case !ok && ck.RequireData:
		return true, "no data"
	case !ok:
		return false, ""
	case ck.Max != nil && v > *ck.Max:
		return true, fmt.Sprintf("%g > max %g", v, *ck.Max)
	case ck.Min != nil && v < *ck.Min:
		return true, fmt.Sprintf("%g < min %g", v, *ck.Min)
	}
	return false, ""
}

// expand fills a check's query. A release's members are named
// {{candidate.<target>}} and {{stable.<target>}}.
func expand(q string, s Spec) string {
	pairs := []string{"{{stable}}", s.Stable, "{{candidate}}", s.Candidate, "{{rollout}}", s.ID, "{{target}}", s.Target}
	for _, m := range s.Members {
		pairs = append(pairs, "{{stable."+m.Target+"}}", m.Stable, "{{candidate."+m.Target+"}}", m.Candidate)
	}
	return strings.NewReplacer(pairs...).Replace(q)
}

// releaseRouter applies a step to every member of a release with that
// member's own router: members of waves before t.Wave are on their
// candidate, members of t.Wave get the step's split, and later waves stay
// on stable. Every member is attempted even when one fails, so a rollback
// moves as much back as it can; the controller retries the rest.
type releaseRouter struct{ c *Controller }

func (r releaseRouter) Route(ctx context.Context, spec Spec, t Traffic) error {
	var errs []error
	for w, members := range spec.Waves() {
		for _, m := range members {
			mt := Traffic{Stable: m.Stable, Candidate: m.Candidate}
			switch {
			case w < t.Wave:
				mt.Weight = 100
			case w == t.Wave:
				mt.Weight, mt.Mirror, mt.Cohorts = t.Weight, t.Mirror, t.Cohorts
			}
			rt, err := r.c.router(m.Kind)
			if err == nil {
				ms := Spec{ID: spec.ID, Kind: m.Kind, Target: m.Target, Stable: m.Stable, Candidate: m.Candidate}
				err = rt.Route(ctx, ms, mt)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s: %w", m.Kind, m.Target, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Abort rolls back now, for a human or an outside signal.
func (c *Controller) Abort(ctx context.Context, r *Rollout, reason string) error {
	if r.Status.Phase.Terminal() {
		return nil
	}
	rt, err := c.router(r.Spec.Kind)
	if err != nil {
		return err
	}
	if reason == "" {
		reason = "aborted"
	}
	return c.rollback(ctx, rt, r, reason, c.now())
}

// Resume lets a paused step continue at the next Reconcile.
func (c *Controller) Resume(r *Rollout) {
	if r.Status.Phase.Terminal() {
		return
	}
	r.Status.Resumed = true
	if r.Status.Phase == Paused {
		r.Status.Phase = Progressing
	}
}

type eventData struct {
	Kind      Kind     `json:"kind"`
	Target    string   `json:"target"`
	Stable    string   `json:"stable"`
	Candidate string   `json:"candidate"`
	Phase     Phase    `json:"phase"`
	Step      int      `json:"step"`
	Weight    int      `json:"weight"`
	Mirror    bool     `json:"mirror,omitempty"`
	Message   string   `json:"message,omitempty"`
	Members   []Member `json:"members,omitempty"`
	Wave      int      `json:"wave,omitempty"`
	Cohorts   []Cohort `json:"cohorts,omitempty"`
}

func (c *Controller) emit(ctx context.Context, r *Rollout, typ string) {
	if c.Emitter == nil {
		return
	}
	var cohorts []Cohort
	if r.Status.Phase == Progressing || r.Status.Phase == Paused {
		cohorts = r.Spec.cohortsAt(r.Status.Step)
	}
	origin := event.Origin{Source: c.Source, AuthType: event.AuthSystem, Sensitivity: event.Internal}
	if r.By != nil {
		origin.AuthType, origin.AuthID, origin.Operator = event.AuthOperator, r.By.Name, r.By.Operator
	}
	ev, err := event.New(typ, r.Spec.ID, origin, eventData{
		Kind: r.Spec.Kind, Target: r.Spec.Target, Stable: r.Spec.Stable, Candidate: r.Spec.Candidate,
		Phase: r.Status.Phase, Step: r.Status.Step, Weight: r.Status.Weight, Mirror: r.Status.Mirror,
		Message: r.Status.Message, Members: r.Spec.Members, Wave: r.Status.Wave, Cohorts: cohorts,
	})
	if err == nil {
		err = c.Emitter.Emit(ctx, ev)
	}
	if err != nil {
		slog.WarnContext(ctx, "rollout: emit", "rollout", r.Spec.ID, "type", typ, "err", err)
	}
}

// Chain applies several routers in order, for an artifact that lives in more
// than one place: an event function is both a Knative Service (HTTP traffic,
// preview tags) and dispatcher triggers (keyed event split).
func Chain(rs ...Router) Router {
	return RouterFunc(func(ctx context.Context, spec Spec, t Traffic) error {
		for _, r := range rs {
			if err := r.Route(ctx, spec, t); err != nil {
				return err
			}
		}
		return nil
	})
}
