package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rollout"
)

// DryRunHeader marks a mirrored delivery. It is the CloudEvents extension
// attribute flyerbasedryrun in binary mode. A function that sees it must not
// cause side effects outside its own response: function SDKs stub outbound
// calls and log writes when it is set.
const DryRunHeader = "ce-flyerbasedryrun"

// Split routes a trigger's deliveries between two revisions of its function
// during a rollout. Each event goes to the revision its partition key picks
// (rollout.Traffic.Pick), so every event of one document reaches the same
// revision and per-document ordering holds. With Mirror, events picked for
// stable are also sent to the candidate as dry runs.
type Split struct {
	Rollout      string
	Traffic      rollout.Traffic
	StableURL    string
	CandidateURL string
}

// SetSplit installs or, with nil, removes the split for a trigger. It takes
// effect for the next event; running triggers are not restarted.
func (d *Dispatcher) SetSplit(trigger string, s *Split) {
	d.splitMu.Lock()
	defer d.splitMu.Unlock()
	if s == nil {
		delete(d.splits, trigger)
		return
	}
	if d.splits == nil {
		d.splits = map[string]*Split{}
	}
	d.splits[trigger] = s
}

func (d *Dispatcher) split(trigger string) *Split {
	d.splitMu.RLock()
	defer d.splitMu.RUnlock()
	return d.splits[trigger]
}

// Delivery targets, for the deliveries metric.
const (
	targetDefault   = "default"
	targetStable    = "stable"
	targetCandidate = "candidate"
	targetShadow    = "shadow"
)

// route chooses where an event goes. key is the partition key, else the
// event subject, else its id; cohorts can also select on ev's attributes.
func (w *worker) route(key string, ev *event.Event) (u, target string, s *Split) {
	s = w.d.split(w.t.base())
	if s == nil {
		return w.t.URL, targetDefault, nil
	}
	if s.Traffic.PickFor(s.Rollout, key, ev.Attribute) == s.Traffic.Candidate {
		return s.CandidateURL, targetCandidate, s
	}
	return s.StableURL, targetStable, s
}

// mirror sends a dry-run copy to the candidate, and another to stable for
// comparison (a dry run only reads, so this is safe). Neither outcome
// affects the real delivery. The candidate's is counted so a rollout check
// can compare error rates, and the two answers are compared so it can catch
// a candidate that would write something different.
func (w *worker) mirror(ctx context.Context, s *Split, raw []byte, md *jetstream.MsgMetadata) {
	type answer struct {
		res outcome
		out []byte
	}
	stableC := make(chan answer, 1)
	go func() {
		res, _, _, out := w.deliver(ctx, s.StableURL, raw, md, true)
		stableC <- answer{res, out}
	}()
	start := time.Now()
	res, _, _, out := w.deliver(ctx, s.CandidateURL, raw, md, true)
	mctx := context.WithoutCancel(ctx)
	w.d.metrics.record(mctx, w.t.base(), targetShadow, res, time.Since(start))
	st := <-stableC

	result, sw, cw := compareDryRuns(st.res, st.out, res, out)
	w.d.metrics.comparisons.Add(mctx, 1, metric.WithAttributes(
		attribute.String("trigger", w.t.base()), attribute.String("result", result)))
	if result == comparisonDiffer {
		w.log.InfoContext(mctx, "shadow writes differ", "rollout", s.Rollout, "stable", s.Traffic.Stable,
			"candidate", s.Traffic.Candidate, "stableWrites", sw, "candidateWrites", cw)
	}
}

// DryRunResultType is the type of the CloudEvent a function answers a dry
// run with; its data is {"writes": [...]}. See docs/functions.md#dry-run.
const DryRunResultType = "dev.flyerbase.function.v1.dryrun"

// maxDryRunAnswer bounds the dry-run answer the dispatcher reads.
const maxDryRunAnswer = 64 << 10

// Results of comparing stable's and the candidate's dry runs.
const (
	comparisonMatch       = "match"
	comparisonDiffer      = "differ"
	comparisonUnsupported = "unsupported" // an answer is not a dry-run result
	comparisonFailed      = "failed"      // a dry run was not delivered
)

// compareDryRuns compares two dry-run answers as multisets of writes, each
// in canonical JSON, so the order of independent writes doesn't matter. It
// also returns both canonical lists for logging.
func compareDryRuns(sRes outcome, sOut []byte, cRes outcome, cOut []byte) (result string, stable, candidate []string) {
	if sRes != delivered || cRes != delivered {
		return comparisonFailed, nil, nil
	}
	stable, okS := canonicalWrites(sOut)
	candidate, okC := canonicalWrites(cOut)
	if !okS || !okC {
		return comparisonUnsupported, nil, nil
	}
	if !slices.Equal(stable, candidate) {
		return comparisonDiffer, stable, candidate
	}
	return comparisonMatch, stable, candidate
}

// canonicalWrites parses {"writes": [...], "calls": [...]} into sorted canonical
// JSON, one string per write or call to another service. Re-encoding a decoded value sorts object keys.
func canonicalWrites(b []byte) ([]string, bool) {
	if len(b) == 0 || len(b) > maxDryRunAnswer {
		return nil, false
	}
	var body struct {
		Writes []any `json:"writes"`
		Calls  []any `json:"calls"`
	}
	if err := json.Unmarshal(b, &body); err != nil || body.Writes == nil {
		return nil, false
	}
	out := make([]string, 0, len(body.Writes)+len(body.Calls))
	for _, w := range append(body.Writes, body.Calls...) {
		c, err := json.Marshal(w)
		if err != nil {
			return nil, false
		}
		out = append(out, string(c))
	}
	slices.Sort(out)
	return out, true
}

// Router is the rollout router for event functions. Resolve names the
// triggers that deliver to the rollout's function and the URLs of its two
// revisions. Use it together with the Knative router (rollout.Chain), which
// moves HTTP traffic and creates the tagged URLs this one delivers to.
type Router struct {
	D       *Dispatcher
	Resolve func(spec rollout.Spec) (triggers []string, stableURL, candidateURL string, err error)
}

// Route implements rollout.Router.
func (r Router) Route(_ context.Context, spec rollout.Spec, t rollout.Traffic) error {
	triggers, su, cu, err := r.Resolve(spec)
	if err != nil {
		return err
	}
	for _, name := range triggers {
		if t.Weight >= 100 || t.Idle() {
			// Promoted or rolled back: the function's own URL serves the
			// right revision again.
			r.D.SetSplit(name, nil)
			continue
		}
		r.D.SetSplit(name, &Split{Rollout: spec.ID, Traffic: t, StableURL: su, CandidateURL: cu})
	}
	return nil
}

// KnativeResolver resolves a rollout target "namespace/service" to the
// running triggers whose URL host is that Knative Service
// ({service}.{namespace}.…), and to its tagged revision URLs
// ({tag}-{service}.{namespace}.…), as the Knative router tags them.
func KnativeResolver(d *Dispatcher, stableTag, candidateTag string) func(rollout.Spec) ([]string, string, string, error) {
	return func(spec rollout.Spec) ([]string, string, string, error) {
		ns, svc, ok := strings.Cut(spec.Target, "/")
		if !ok {
			return nil, "", "", fmt.Errorf("dispatch: target %q is not namespace/service", spec.Target)
		}
		prefix := svc + "." + ns + "."
		var names []string
		var base *url.URL
		d.mu.Lock()
		for name, r := range d.running {
			u, err := url.Parse(r.t.URL)
			if err != nil || !strings.HasPrefix(u.Hostname()+".", prefix) {
				continue
			}
			names = append(names, name)
			base = u
		}
		d.mu.Unlock()
		if base == nil {
			return nil, "", "", nil // no event triggers for this function
		}
		tagged := func(tag string) string {
			u := *base
			u.Host = tag + "-" + u.Host
			return u.String()
		}
		return names, tagged(stableTag), tagged(candidateTag), nil
	}
}
