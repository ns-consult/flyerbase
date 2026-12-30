package dataapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// ManifestSource has the manifests of the rulesets that decide now, by id, and
// the live one's under "". *rules.Engine and *rules.Client are.
type ManifestSource interface {
	Manifest(ctx context.Context, id string) ([]byte, string, error)
}

// Manifests are the manifests of an environment's imported rulesets. The rules
// can change at any time, and a canary decides with two rulesets at once, so
// each question to the rules is shaped with the manifest that they ask for.
type Manifests struct {
	source ManifestSource

	mu   sync.Mutex
	live *manifest // never nil
	byID map[string]*manifest
}

type manifest struct {
	*firestore.Manifest
	id string
}

// NewManifests starts with the manifest of the ruleset in dir, which stands in
// for the live ruleset's until src has told that one's.
func NewManifests(src ManifestSource, dir string) (*Manifests, error) {
	data, err := os.ReadFile(filepath.Join(dir, firestore.ManifestFile))
	if err != nil {
		return nil, err
	}
	ms := &Manifests{source: src}
	if ms.live, err = ms.keep(data, rules.ManifestID(data)); err != nil {
		return nil, fmt.Errorf("%s: %w", firestore.ManifestFile, err)
	}
	return ms, nil
}

// Live is the live ruleset's manifest, as far as it is known.
func (ms *Manifests) Live() *firestore.Manifest {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.live.Manifest
}

// maxManifests bounds the manifests that are kept: more than are in use at once.
const maxManifests = 8

// Refresh takes the live ruleset's manifest now, without waiting for Follow.
func (ms *Manifests) Refresh(ctx context.Context) error {
	return ms.refresh(ctx)
}

// Follow keeps up with the live ruleset until ctx ends. A question that is
// shaped with an old manifest is asked again anyway. This is for what never
// gets to a question: a path that the old rules didn't cover.
func (ms *Manifests) Follow(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := ms.refresh(ctx); err != nil && !errors.Is(err, rules.ErrNoManifest) && ctx.Err() == nil {
			slog.WarnContext(ctx, "can't ask for the live ruleset's manifest", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (ms *Manifests) refresh(ctx context.Context) error {
	data, id, err := ms.source.Manifest(ctx, "")
	if err != nil {
		return err
	}
	ms.mu.Lock()
	known := ms.live.id == id
	ms.mu.Unlock()
	if known {
		return nil
	}
	m, err := ms.keep(data, id)
	if err != nil {
		return err
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.live = m
	slog.InfoContext(ctx, "the live ruleset has another manifest", "manifest", id)
	return nil
}

// get is the manifest with this id.
func (ms *Manifests) get(ctx context.Context, id string) (*manifest, error) {
	ms.mu.Lock()
	m := ms.byID[id]
	ms.mu.Unlock()
	if m != nil {
		return m, nil
	}
	data, id, err := ms.source.Manifest(ctx, id)
	if err != nil {
		return nil, err
	}
	return ms.keep(data, id)
}

func (ms *Manifests) keep(data []byte, id string) (*manifest, error) {
	m := &manifest{Manifest: &firestore.Manifest{}, id: id}
	if err := event.Unmarshal(data, m.Manifest); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", id, err)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.byID == nil || len(ms.byID) >= maxManifests {
		ms.byID = map[string]*manifest{}
	}
	ms.byID[id] = m
	return m, nil
}

// current is a with the live ruleset's manifest, as far as it is known.
func (a *API) current() *API {
	if a.Manifests == nil || a.Firestore == nil || a.manifestID != "" {
		return a
	}
	a.Manifests.mu.Lock()
	defer a.Manifests.mu.Unlock()
	return a.with(a.Manifests.live)
}

// with is a for one question that is shaped with m.
func (a *API) with(m *manifest) *API {
	c := *a
	c.Firestore, c.manifestID = m.Manifest, m.id
	return &c
}

// reshapes bounds how often one question is asked again: more often than
// replicas of the rules service can disagree while a change reaches them.
const reshapes = 8

var errKeepsChanging = fmt.Errorf("%w: the rules keep changing", rules.ErrUnavailable)

// shaped does ask, which puts one question to the rules, with an API that has
// the manifest of the ruleset that decides it. If that is another one than ask
// was given, the rules have evaluated nothing, and ask is done again with theirs.
func (a *API) shaped(ctx context.Context, ask func(a *API) error) error {
	a = a.current()
	for try := 0; ; try++ {
		err := ask(a)
		var other *rules.ManifestError
		if !errors.As(err, &other) || a.Manifests == nil {
			return err
		}
		if try == reshapes {
			return errKeepsChanging
		}
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(try) * 20 * time.Millisecond):
			}
		}
		next, err := a.Manifests.get(ctx, other.Want)
		if errors.Is(err, rules.ErrNoManifest) {
			continue // changed again, or asked of another replica
		}
		if err != nil {
			return fmt.Errorf("%w: %w", rules.ErrUnavailable, err)
		}
		a = a.with(next)
	}
}

// decideShaped is caller.Decide for a request that shape makes from the
// manifest of the API it is given. uncovered is the denial by a manifest that
// covers no such path: the rules are asked only whether it is the right one.
func (a *API) decideShaped(ctx context.Context, p Principal, action string, shape shapeRequest) (d rules.Decision, uncovered, err error) {
	var last *firestore.Manifest
	var r rules.Request
	d, err = caller.DecideEach(p, func(as caller.As) (d rules.Decision, err error) {
		err = a.shaped(ctx, func(a *API) error {
			if last != a.Firestore {
				uncovered = nil
				r, err = shape(ctx, a)
				if errors.As(err, new(errUncovered)) && a.manifestID != "" {
					r, uncovered, err = rules.Request{Action: action}, err, nil
				}
				if err != nil {
					return err
				}
				last = a.Firestore
			}
			r.Manifest = a.manifestID
			q := as(a.withShapedToken(p), r)
			q.Reshape = a.reshape(p, as, shape)
			d, err = a.Rules.Evaluate(ctx, q)
			return err
		})
		return d, err
	})
	return d, uncovered, err
}

// reshape makes the same question for the shadow ruleset of a rollout, if that
// one has another manifest than the ruleset that decides.
func (a *API) reshape(p Principal, as caller.As, shape shapeRequest) rules.Reshape {
	if a.Manifests == nil {
		return nil
	}
	return func(ctx context.Context, manifest string) (rules.Request, *bool, error) {
		m, err := a.Manifests.get(ctx, manifest)
		if err != nil {
			return rules.Request{}, nil, err
		}
		a := a.with(m)
		r, err := shape(ctx, a)
		switch {
		case errors.Is(err, errNoRuleNeeded):
			return r, new(true), nil
		case errors.Is(err, ErrDenied):
			return r, new(false), nil
		case err != nil:
			return r, nil, err
		}
		return as(a.withShapedToken(p), r), nil, nil
	}
}

// planShaped does plan, which makes the filter of one query, with the live
// ruleset's manifest.
func (a *API) planShaped(ctx context.Context, pl Planner, plan func(a *API, pl Planner) (rulesFilter, error)) (rf rulesFilter, err error) {
	if a.Firestore == nil {
		return plan(a, pl)
	}
	err = a.shaped(ctx, func(a *API) error {
		rf, err = plan(a, shapedPlanner{pl, a.manifestID})
		return err
	})
	return rf, err
}

// shapedPlanner says of each request which manifest it was shaped with.
type shapedPlanner struct {
	Planner
	manifest string
}

func (p shapedPlanner) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	r.Manifest = p.manifest
	return p.Planner.Plan(ctx, r)
}

// errNeedsBatch is the error of a write in a batch whose rules look at the whole
// batch (getAfter()), when it was begun under rules that don't.
var errNeedsBatch = errors.New("the rules look at the finished batch")

type wholeBatchKey struct{}

// withWholeBatch says whether ctx's batch has been worked out for getAfter().
func withWholeBatch(ctx context.Context, done bool) context.Context {
	return context.WithValue(ctx, wholeBatchKey{}, done)
}
