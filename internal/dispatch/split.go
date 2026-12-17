package dispatch

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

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
// event subject, else its id.
func (w *worker) route(key string) (u, target string, s *Split) {
	s = w.d.split(w.t.Name)
	if s == nil {
		return w.t.URL, targetDefault, nil
	}
	if s.Traffic.Pick(s.Rollout, key) == s.Traffic.Candidate {
		return s.CandidateURL, targetCandidate, s
	}
	return s.StableURL, targetStable, s
}

// mirror sends a dry-run copy to the candidate. Its outcome never affects the
// real delivery; it is counted so a rollout check can compare error rates.
func (w *worker) mirror(ctx context.Context, s *Split, raw []byte, md *jetstream.MsgMetadata) {
	start := time.Now()
	res, _, _ := w.deliver(ctx, s.CandidateURL, raw, md, true)
	w.d.metrics.record(context.WithoutCancel(ctx), w.t.Name, targetShadow, res, time.Since(start))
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
		if t.Weight >= 100 || (t.Weight <= 0 && !t.Mirror) {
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
