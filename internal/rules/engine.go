package rules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var tracer = telemetry.Tracer("rules")

// Ref names an entity, optionally with its attributes. When Properties is
// nil the engine loads the entity; when set, they are used as given (for
// example the proposed document on a create).
type Ref struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Properties map[string]any `json:"properties,omitempty"`
	Parents    []Ref          `json:"parents,omitempty"`
}

func (r Ref) uid() types.EntityUID {
	return types.NewEntityUID(types.EntityType(r.Type), types.String(r.ID))
}

// Request asks whether Subject may perform Action on Resource. The shape
// follows the OpenID AuthZEN Authorization API 1.0 evaluation request.
type Request struct {
	Subject  Ref            `json:"subject"`
	Action   string         `json:"action"`
	Resource Ref            `json:"resource"`
	Context  map[string]any `json:"context,omitempty"`
	// Entities are extra entities the enforcement point already has, such as
	// a parent document it just read. They take precedence over loaded ones.
	Entities []Ref `json:"entities,omitempty"`
	// At is context.now for this request in place of the engine's clock: the
	// time of a write under rules imported from Firestore. The enforcement
	// point sets it, and never takes it from a client.
	At *time.Time `json:"at,omitempty"`
	// Manifest is the id of the manifest of an imported ruleset that the
	// request was shaped with. A ruleset with another one doesn't decide it:
	// the error is a *ManifestError. With no Resource, the request only asks
	// whether the manifest is the right one, and is denied if it is.
	Manifest string `json:"manifest,omitempty"`
	// Reshape is there if the enforcement point can shape the request for
	// another manifest, so that a shadow ruleset that has one is asked too.
	Reshape Reshape `json:"-"`
	// Shadows says so of an enforcement point elsewhere: it answers Decision.Shadow.
	Shadows bool `json:"shadows,omitempty"`
	// Lookup is what the conditions of an imported ruleset for files that look up
	// documents ask about. The Loader works them out if it is a Resolver.
	Lookup json.RawMessage `json:"lookup,omitempty"`
}

// Decision is the answer, with enough detail to explain it later.
type Decision struct {
	Allow    bool          `json:"decision"`
	ID       string        `json:"decisionId"`
	Revision string        `json:"rulesetRevision"`
	Reasons  []string      `json:"reasons,omitempty"`
	Errors   []string      `json:"errors,omitempty"`
	Took     time.Duration `json:"-"`
	// Shadow asks a caller that set Request.Shadows for a ShadowQuestion.
	Shadow *ShadowOffer `json:"-"`
}

// Loaded is what a loader returns for one entity: raw attributes, shaped by
// the schema later, and parents.
type Loaded struct {
	Attrs   map[string]any
	Parents []types.EntityUID
	// Types is the document's type map (ADR-0016), nil if it has none.
	// Imported Firestore rules use it to tell a timestamp, bytes or a
	// reference from the text that JSON holds.
	Types map[string]string
}

// Loader fetches an entity, for example a document from the projection at a
// known sequence. It returns nil, nil when the entity does not exist.
type Loader interface {
	Load(ctx context.Context, uid types.EntityUID) (*Loaded, error)
}

// ParentSource adds parents from elsewhere, such as team membership from
// OpenFGA. Its parents are merged with the loader's.
type ParentSource interface {
	Parents(ctx context.Context, uid types.EntityUID) ([]types.EntityUID, error)
}

// Sink receives every decision, for the decision log stream.
type Sink interface {
	Record(ctx context.Context, req Request, d Decision)
}

// DivergenceSink is a Sink that also wants to hear when a shadow ruleset
// disagrees with the enforced one.
type DivergenceSink interface {
	Diverged(ctx context.Context, req Request, enforced, shadow Decision)
}

// Engine evaluates requests against the current ruleset. Swapping the
// ruleset is atomic, so a release is a pointer move.
type Engine struct {
	current   atomic.Pointer[RuleSet]
	candidate atomic.Pointer[staged]
	Loader    Loader
	Parents   ParentSource
	Sink      Sink
	// MaxDepth bounds how far entity references are followed, e.g.
	// Task -> Project -> owner is depth 2.
	MaxDepth int
	// Now is the clock; rules see it as context.now. Callers cannot set it.
	Now func() time.Time
}

// New returns an engine serving rs.
func New(rs *RuleSet) *Engine {
	e := &Engine{MaxDepth: 3, Now: time.Now}
	e.current.Store(rs)
	return e
}

// Use makes rs the live ruleset and returns the previous one.
func (e *Engine) Use(rs *RuleSet) *RuleSet { return e.current.Swap(rs) }

// RuleSet returns the live ruleset.
func (e *Engine) RuleSet() *RuleSet { return e.current.Load() }

// Revision is the revision of the live ruleset.
func (e *Engine) Revision() string { return e.RuleSet().Revision }

// Evaluate decides one request. Errors are returned only for malformed
// input; a rule that fails to evaluate (say, a missing entity) simply does
// not apply, so the default is deny.
//
// When a candidate ruleset is staged (see Stage), the subject's cohort
// decides which ruleset enforces, and the other one is evaluated in shadow
// when the rollout mirrors or canaries. Disagreements go to the Sink as
// divergences; they never change the enforced decision.
func (e *Engine) Evaluate(ctx context.Context, r Request) (_ Decision, err error) {
	ctx, span := tracer.Start(ctx, "rules.evaluate", trace.WithAttributes(
		attribute.String("flyerbase.action", r.Action),
		attribute.String("flyerbase.resource", r.Resource.Type+"::"+r.Resource.ID)))
	defer func() {
		if err != nil {
			span.RecordError(err)
		}
		span.End()
	}()
	live := e.current.Load()
	enforce, shadow := live, (*RuleSet)(nil)
	c := e.candidate.Load()
	if c != nil {
		if c.traffic.PickFor(c.rollout, r.Subject.Type+"::"+r.Subject.ID, r.cohortAttr) == c.rs.Revision {
			enforce, shadow = c.rs, live
		} else if !c.traffic.Idle() {
			shadow = c.rs
		}
	}
	if !enforce.fits(r.Manifest) {
		return Decision{}, enforce.refuse(ctx)
	}
	now := e.Now()
	if r.At != nil {
		now = *r.At
	}
	if r.Manifest != "" && r.Resource.Type == "" {
		d := Decision{ID: event.NewID(), Revision: enforce.Revision}
		if shadow != nil && !shadow.fits(r.Manifest) {
			e.shadowElsewhere(ctx, shadow, c, r, &d, now)
		}
		return d, nil
	}
	if err := enforce.knows(ctx, r.Manifest, r.Resource.Type); err != nil {
		return Decision{}, err
	}
	d, err := e.evaluate(ctx, enforce, r, now)
	if err != nil {
		return d, err
	}
	span.SetAttributes(attribute.Bool("flyerbase.allow", d.Allow), attribute.String("flyerbase.ruleset", d.Revision),
		attribute.StringSlice("flyerbase.reasons", d.Reasons))
	if e.Sink != nil {
		e.Sink.Record(ctx, r, d)
	}
	switch {
	case shadow == nil:
	case shadow.fits(r.Manifest):
		e.shadow(ctx, shadow, c, r, d, now)
	default:
		e.shadowElsewhere(ctx, shadow, c, r, &d, now)
	}
	return d, nil
}

// shadow evaluates r against rs and reports a divergence from d. It runs
// inline: a shadow ruleset costs one more evaluation, and keeping it
// synchronous makes divergence counts exact.
func (e *Engine) shadow(ctx context.Context, rs *RuleSet, c *staged, r Request, d Decision, now time.Time) {
	sd, err := e.evaluate(ctx, rs, r, now)
	if err != nil {
		// The candidate cannot even evaluate this request, for example its
		// schema dropped an action. That is a divergence too.
		sd = Decision{Revision: rs.Revision, Errors: []string{err.Error()}}
	}
	e.compare(ctx, c, r, d, sd)
}

// compare counts the shadow decision sd and reports it if d says otherwise.
func (e *Engine) compare(ctx context.Context, c *staged, r Request, d, sd Decision) {
	sd.ID = d.ID
	div := sd.Allow != d.Allow
	shadowEvaluations.Add(ctx, 1, metric.WithAttributes(attribute.String("candidate", candidateOf(c)),
		attribute.Bool("diverged", div)))
	if !div {
		return
	}
	if ds, ok := e.Sink.(DivergenceSink); ok {
		ds.Diverged(ctx, r, d, sd)
	}
}

func (e *Engine) evaluate(ctx context.Context, rs *RuleSet, r Request, now time.Time) (Decision, error) {
	start := time.Now()
	d := Decision{ID: event.NewID(), Revision: rs.Revision}

	action := types.NewEntityUID("Action", types.String(r.Action))
	act, ok := rs.Schema.Actions[action]
	if !ok || act.AppliesTo == nil {
		return d, fmt.Errorf("%w: unknown action %q", ErrBadInput, r.Action)
	}

	ctxMap := map[string]any{}
	for k, v := range r.Context {
		ctxMap[k] = v
	}
	ctxMap["now"] = now.UTC().Format(time.RFC3339Nano)
	if err := e.resolve(ctx, rs, r, ctxMap); err != nil {
		return d, err
	}
	var refs []types.EntityUID
	cctx, err := toRecord(act.AppliesTo.Context, ctxMap, &refs)
	if err != nil {
		return d, fmt.Errorf("%w: context: %w", ErrBadInput, err)
	}
	// Entities named in context, such as an approval a write claims to act
	// under, are loaded like any other: a made-up id loads nothing.
	given := append([]Ref{r.Subject, r.Resource}, r.Entities...)
	for _, uid := range refs {
		given = append(given, Ref{Type: string(uid.Type), ID: string(uid.ID)})
	}
	ents, err := e.entities(ctx, rs, given)
	if err != nil {
		return d, err
	}

	req := cedar.Request{Principal: r.Subject.uid(), Action: action, Resource: r.Resource.uid(), Context: cctx}
	if err := rs.checker.Request(req); err != nil {
		return d, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	dec, diag := cedar.Authorize(rs.Policies, ents, req)
	d.Allow = dec == cedar.Allow
	for _, rr := range diag.Reasons {
		d.Reasons = append(d.Reasons, string(rr.PolicyID))
	}
	for _, de := range diag.Errors {
		d.Errors = append(d.Errors, fmt.Sprintf("%s: %s", de.PolicyID, de.Message))
		// Cedar skips a policy that fails to evaluate. For a permit that
		// fails closed; for a forbid it would fail open, so a forbid that
		// errors denies, and is named as the reason.
		if p := rs.Policies.Get(de.PolicyID); p != nil && p.Effect() == cedar.Forbid {
			d.Allow = false
			d.Reasons = append(d.Reasons, string(de.PolicyID))
		}
	}
	slices.Sort(d.Reasons)
	d.Took = time.Since(start)
	return d, nil
}

// entities builds the entity map: the schema's actions with the groups they
// are in, then the given refs, then everything those reference, loaded breadth
// first up to MaxDepth.
func (e *Engine) entities(ctx context.Context, rs *RuleSet, given []Ref) (types.EntityMap, error) {
	out := types.EntityMap{}
	// Cedar knows the group of an action only from its entity. Without it,
	// `action in Action::"write"` is false and not an error, so a forbid on a
	// group would be passed over in silence.
	for uid, act := range rs.Schema.Actions {
		out[uid] = act.Entity
	}
	var frontier []types.EntityUID
	add := func(uid types.EntityUID, attrs map[string]any, parents []types.EntityUID) error {
		if e.Parents != nil {
			more, err := e.moreParents(ctx, uid)
			if err != nil {
				return err
			}
			parents = append(parents, more...)
		}
		ent, err := entityFromAttrs(rs.Schema, uid, attrs, parents, &frontier)
		if err != nil {
			return err
		}
		out[uid] = ent
		return nil
	}

	for _, r := range given {
		if r.Type == "" {
			continue
		}
		// A ref with neither properties nor parents is only a reference, to
		// be loaded. (Over HTTP an empty properties map arrives as nil.)
		if r.Properties == nil && len(r.Parents) == 0 {
			frontier = append(frontier, r.uid())
			continue
		}
		parents := make([]types.EntityUID, 0, len(r.Parents))
		for _, p := range r.Parents {
			parents = append(parents, p.uid())
		}
		if err := add(r.uid(), r.Properties, parents); err != nil {
			return nil, err
		}
	}

	missing := map[types.EntityUID]bool{}
	for depth := 0; depth <= e.MaxDepth && len(frontier) > 0; depth++ {
		next := frontier
		frontier = nil
		for _, uid := range next {
			if _, done := out[uid]; done || uid.Type == "Action" || missing[uid] {
				continue
			}
			if _, isEnum := rs.Schema.Enums[uid.Type]; isEnum {
				out[uid] = types.Entity{UID: uid}
				continue
			}
			if strings.Contains(string(uid.ID), "\x00") {
				missing[uid] = true
				continue // a path that names no document is not read
			}
			if e.Loader == nil {
				continue
			}
			l, err := e.load(ctx, uid)
			if err != nil {
				return nil, fmt.Errorf("load %s: %w", uid, err)
			}
			if l == nil {
				missing[uid] = true
				continue // missing: rules touching it fail closed
			}
			if err := add(uid, fittedTyped(rs.Schema.Entities[uid.Type].Shape, l.Attrs, l.Types), l.Parents); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// MapLoader serves entities from memory. Useful in tests and for small,
// static entity sets such as roles.
type MapLoader map[types.EntityUID]Loaded

// Load implements Loader.
func (m MapLoader) Load(_ context.Context, uid types.EntityUID) (*Loaded, error) {
	if l, ok := m[uid]; ok {
		return &l, nil
	}
	return nil, nil
}

// IsBadInput reports whether err is the caller's fault.
func IsBadInput(err error) bool { return errors.Is(err, ErrBadInput) }

// cohortAttr looks up a request attribute for rollout cohorts:
// subject.type, subject.id, subject.<property>, resource.<property> and
// context.<key>, when the value is a string, number or boolean.
func (r Request) cohortAttr(name string) (string, bool) {
	scope, key, ok := strings.Cut(name, ".")
	if !ok {
		return "", false
	}
	var v any
	switch scope {
	case "subject", "resource":
		ref := r.Subject
		if scope == "resource" {
			ref = r.Resource
		}
		switch key {
		case "type":
			v = ref.Type
		case "id":
			v = ref.ID
		default:
			v = ref.Properties[key]
		}
	case "context":
		v = r.Context[key]
	}
	switch v := v.(type) {
	case string:
		return v, v != ""
	case bool:
		return fmt.Sprint(v), true
	case int, int64, float64, json.Number:
		return fmt.Sprint(v), true
	}
	return "", false
}
