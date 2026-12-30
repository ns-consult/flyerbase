package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ErrNotFound is returned for an unknown rollout id.
var ErrNotFound = errors.New("rollout not found")

// ErrBusy is returned when a target already has a rollout in progress.
var ErrBusy = errors.New("target already has a rollout in progress")

// Manager keeps rollouts in memory and reconciles them on a timer. It is the
// smallest useful host for a Controller: one process, one target per
// rollout. A durable store (JetStream KV) can replace the map later without
// changing the Controller.
type Manager struct {
	C *Controller
	// Store, when set, persists every change so Restore can resume after a
	// restart. Persistence errors are logged; the in-memory state is
	// authoritative for this process.
	Store Store

	mu   sync.Mutex
	all  map[string]*Rollout
	due  map[string]time.Time
	wake chan struct{}
}

// NewManager returns a manager driving c.
func NewManager(c *Controller) *Manager {
	return &Manager{C: c, all: map[string]*Rollout{}, due: map[string]time.Time{}, wake: make(chan struct{}, 1)}
}

// Start validates spec, applies its first step and tracks it.
func (m *Manager) Start(ctx context.Context, spec Spec) (Rollout, error) {
	if err := spec.Validate(); err != nil {
		return Rollout{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.all[spec.ID]; ok {
		return Rollout{}, fmt.Errorf("%w: id %q exists", ErrInvalid, spec.ID)
	}
	want := map[string]bool{}
	for _, t := range spec.Targets() {
		want[string(t.Kind)+"/"+t.Target] = true
	}
	for _, r := range m.all {
		if r.Status.Phase.Terminal() {
			continue
		}
		for _, t := range r.Spec.Targets() {
			if want[string(t.Kind)+"/"+t.Target] {
				return Rollout{}, fmt.Errorf("%w: %s %s (%s)", ErrBusy, t.Kind, t.Target, r.Spec.ID)
			}
		}
	}
	r := &Rollout{Spec: spec, By: actorOf(ctx)}
	if err := m.reconcileLocked(ctx, r); err != nil {
		return Rollout{}, err
	}
	m.all[spec.ID] = r
	return *r, nil
}

// Get returns a copy of one rollout.
func (m *Manager) Get(id string) (Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.all[id]
	if !ok {
		return Rollout{}, ErrNotFound
	}
	return *r, nil
}

// List returns copies of every rollout, sorted by id.
func (m *Manager) List() []Rollout {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Rollout, 0, len(m.all))
	for _, r := range m.all {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.ID < out[j].Spec.ID })
	return out
}

// Abort rolls a rollout back now.
func (m *Manager) Abort(ctx context.Context, id, reason string) (Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.all[id]
	if !ok {
		return Rollout{}, ErrNotFound
	}
	was := r.By
	if !r.Status.Phase.Terminal() {
		r.By = actorOf(ctx)
	}
	err := m.C.Abort(ctx, r, reason)
	if err != nil {
		r.By = was
	}
	delete(m.due, id)
	m.save(ctx, r)
	return *r, err
}

// Resume continues a paused rollout and reconciles it at once.
func (m *Manager) Resume(ctx context.Context, id string) (Rollout, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.all[id]
	if !ok {
		return Rollout{}, ErrNotFound
	}
	if !r.Status.Phase.Terminal() {
		r.By = actorOf(ctx)
	}
	m.C.Resume(r)
	err := m.reconcileLocked(ctx, r)
	return *r, err
}

// Restore loads stored rollouts and schedules the unfinished ones at once.
func (m *Manager) Restore(ctx context.Context) error {
	if m.Store == nil {
		return nil
	}
	rs, err := m.Store.List(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.C.now()
	for i := range rs {
		r := rs[i]
		m.all[r.Spec.ID] = &r
		if !r.Status.Phase.Terminal() {
			m.due[r.Spec.ID] = now
		}
	}
	return nil
}

func (m *Manager) save(ctx context.Context, r *Rollout) {
	if m.Store == nil {
		return
	}
	if err := m.Store.Save(ctx, *r); err != nil {
		slog.WarnContext(ctx, "rollout: save", "rollout", r.Spec.ID, "err", err)
	}
}

func (m *Manager) reconcileLocked(ctx context.Context, r *Rollout) error {
	defer m.save(ctx, r)
	next, err := m.C.Reconcile(ctx, r)
	if next > 0 {
		m.due[r.Spec.ID] = m.C.now().Add(next)
	} else {
		delete(m.due, r.Spec.ID)
	}
	if err == nil {
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
	return err
}

// Tick reconciles every rollout that is due and returns when the next one is.
func (m *Manager) Tick(ctx context.Context) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.C.now()
	for id, at := range m.due {
		if at.After(now) {
			continue
		}
		if err := m.reconcileLocked(ctx, m.all[id]); err != nil {
			slog.WarnContext(ctx, "rollout: reconcile", "rollout", id, "err", err)
			if _, still := m.due[id]; !still {
				m.due[id] = now.Add(m.all[id].Spec.interval())
			}
		}
	}
	var next time.Time
	for _, at := range m.due {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next
}

// Run ticks until ctx is done.
func (m *Manager) Run(ctx context.Context) {
	for {
		next := m.Tick(ctx)
		wait := time.Minute
		if !next.IsZero() {
			wait = max(time.Until(next), 10*time.Millisecond)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-m.wake:
		case <-t.C:
		}
		t.Stop()
	}
}
