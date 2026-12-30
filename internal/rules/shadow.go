package rules

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Reshape makes a request once more, with the manifest that has the given id.
// If that manifest settles the answer without asking the rules, as when no
// match statement covers the path, settled is the answer.
type Reshape func(ctx context.Context, manifest string) (r Request, settled *bool, err error)

// ShadowOffer is part of a decision about a request that the shadow ruleset
// couldn't be asked, because it has another manifest. The caller shapes the
// request again with that one, and sends a ShadowQuestion.
type ShadowOffer struct {
	Manifest  string    `json:"manifest"`
	Revision  string    `json:"rulesetRevision"` // of the shadow ruleset: the live one for the candidate's cohort
	Candidate string    `json:"candidate"`
	Now       time.Time `json:"now"` // context.now of the decision
}

// ShadowQuestion asks what the shadow ruleset says to a request that another
// one has decided. The answer goes to the divergence log, not to the caller.
type ShadowQuestion struct {
	Request  Request
	Revision string // of the ruleset to ask
	Settled  *bool  // its answer, if its manifest says so already
	Enforced Decision
}

// shadowTimeout bounds how long a page or a request waits for its shadow
// questions, which come after its own answer.
const shadowTimeout = 2 * time.Second

func skipShadow(ctx context.Context, candidate string) {
	shadowSkipped.Add(ctx, 1, metric.WithAttributes(attribute.String("candidate", candidate)))
}

// questionFor is the question that offer asks for about r and its decision d.
func questionFor(ctx context.Context, r Request, d Decision, offer *ShadowOffer) (ShadowQuestion, bool) {
	again, settled, err := r.Reshape(ctx, offer.Manifest)
	if err != nil {
		slog.DebugContext(ctx, "a shadow evaluation is left out: the request can't be shaped for that ruleset", "revision", offer.Revision, "err", err)
		skipShadow(ctx, offer.Candidate)
		return ShadowQuestion{}, false
	}
	if settled != nil { // the event only names who asked for what
		name := func(ref Ref) Ref { return Ref{Type: ref.Type, ID: ref.ID} }
		again = Request{Subject: name(r.Subject), Action: r.Action, Resource: name(r.Resource)}
	}
	again.At, again.Manifest, again.Reshape = &offer.Now, offer.Manifest, nil
	return ShadowQuestion{Request: again, Revision: offer.Revision, Settled: settled, Enforced: d}, true
}

// Shadow evaluates each question with the shadow ruleset it names and reports
// divergences. One about a ruleset that isn't in use any more is left out.
func (e *Engine) Shadow(ctx context.Context, qs []ShadowQuestion) {
	for _, q := range qs {
		c := e.candidate.Load()
		var rs *RuleSet
		if c != nil {
			for _, s := range []*RuleSet{e.current.Load(), c.rs} {
				if s.Revision == q.Revision && s.fits(q.Request.Manifest) {
					rs = s
				}
			}
		}
		if rs == nil {
			skipShadow(ctx, candidateOf(c))
			continue
		}
		if q.Settled != nil {
			e.compare(ctx, c, q.Request, q.Enforced, Decision{Revision: rs.Revision, Allow: *q.Settled})
			continue
		}
		now := e.Now()
		if q.Request.At != nil {
			now = *q.Request.At
		}
		e.shadow(ctx, rs, c, q.Request, q.Enforced, now)
	}
}

// shadowElsewhere is for a request that rs, the shadow ruleset, has another
// manifest for. It answers itself, if r can be shaped again here, or offers it
// to the caller.
func (e *Engine) shadowElsewhere(ctx context.Context, rs *RuleSet, c *staged, r Request, d *Decision, now time.Time) {
	offer := &ShadowOffer{Manifest: rs.ManifestID, Revision: rs.Revision, Candidate: candidateOf(c), Now: now}
	switch {
	case r.Reshape != nil:
		ctx, cancel := context.WithTimeout(ctx, shadowTimeout)
		defer cancel()
		if q, ok := questionFor(ctx, r, *d, offer); ok {
			e.Shadow(ctx, []ShadowQuestion{q})
		}
	case r.Shadows:
		d.Shadow = offer
	default:
		skipShadow(ctx, offer.Candidate)
	}
}

// shadowAll asks the questions that the decisions ds about rs offer. Nothing
// that goes wrong here changes an answer.
func (c *Client) shadowAll(ctx context.Context, rs []Request, ds []Decision) {
	ctx, cancel := context.WithTimeout(ctx, shadowTimeout)
	defer cancel()
	var part []json.RawMessage
	size, candidate := 0, ""
	send := func() {
		if len(part) == 0 {
			return
		}
		if err := c.post(ctx, "/access/v1/shadow", map[string]any{"evaluations": part}, &struct{}{}); err != nil {
			slog.WarnContext(ctx, "shadow evaluations are left out", "requests", len(part), "err", err)
			for range part {
				skipShadow(ctx, candidate)
			}
		}
		part, size = nil, 0
	}
	for i := range ds {
		offer := ds[i].Shadow
		if offer == nil {
			continue
		}
		ds[i].Shadow = nil
		if rs[i].Reshape == nil {
			skipShadow(ctx, offer.Candidate)
			continue
		}
		q, ok := questionFor(ctx, rs[i], ds[i], offer)
		if !ok {
			continue
		}
		body, err := json.Marshal(toWireShadow(q))
		if err != nil {
			skipShadow(ctx, offer.Candidate)
			continue
		}
		if len(part) == maxBatch || size+len(body) > maxBatchBytes {
			send()
		}
		part, size, candidate = append(part, body), size+len(body), offer.Candidate
	}
	send()
}

type shadowWire struct {
	authzenRequest
	Revision string          `json:"rulesetRevision"`
	Settled  *bool           `json:"settled,omitempty"`
	Enforced authzenResponse `json:"enforced"`
}

func toWireShadow(q ShadowQuestion) shadowWire {
	return shadowWire{authzenRequest: toWire(q.Request), Revision: q.Revision, Settled: q.Settled, Enforced: toResponse(q.Enforced)}
}

func (w shadowWire) toQuestion() ShadowQuestion {
	return ShadowQuestion{Request: w.toRequest(), Revision: w.Revision, Settled: w.Settled, Enforced: w.Enforced.toDecision()}
}
