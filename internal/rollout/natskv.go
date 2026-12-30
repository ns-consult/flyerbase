package rollout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// NewPointer is the pointer that applies t to spec's target.
func NewPointer(spec Spec, t Traffic) Pointer {
	return Pointer{Rollout: spec.ID, Kind: spec.Kind, Target: spec.Target, Stable: spec.Stable,
		Candidate: spec.Candidate, Weight: t.Weight, Mirror: t.Mirror, Cohorts: t.Cohorts}
}

// Pointer is the release pointer of one target: which revisions are in play
// and how traffic splits between them. The rollouts service writes it; the
// processes that serve the target (rules engines, dispatchers, agent
// runtimes) watch it and apply it locally. Every replica sees the same
// pointer within milliseconds, so a release or a rollback is one write.
type Pointer struct {
	Rollout   string    `json:"rollout"`
	Kind      Kind      `json:"kind"`
	Target    string    `json:"target"`
	Stable    string    `json:"stable"`
	Candidate string    `json:"candidate"`
	Weight    int       `json:"weight"`
	Mirror    bool      `json:"mirror,omitempty"`
	Cohorts   []Cohort  `json:"cohorts,omitempty"`
	Updated   time.Time `json:"updated"`
}

// Spec returns enough of a spec for a local Router to apply the pointer.
func (p Pointer) Spec() Spec {
	return Spec{ID: p.Rollout, Kind: p.Kind, Target: p.Target, Stable: p.Stable, Candidate: p.Candidate}
}

// Traffic returns the pointer's split.
func (p Pointer) Traffic() Traffic {
	return Traffic{Stable: p.Stable, Candidate: p.Candidate, Weight: p.Weight, Mirror: p.Mirror, Cohorts: p.Cohorts}
}

// KV keys. Rollout ids and targets are escaped into one key token each.
const (
	pointerPrefix = "ptr."
	rolloutPrefix = "ro."
)

func keyToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "=%02X", r)
		}
	}
	return b.String()
}

// PointerKey is the KV key of a target's pointer.
func PointerKey(kind Kind, target string) string {
	return pointerPrefix + keyToken(string(kind)) + "." + keyToken(target)
}

// BucketConfig is the KV bucket for pointers and rollout state.
func BucketConfig(name string, replicas int) jetstream.KeyValueConfig {
	return jetstream.KeyValueConfig{Bucket: name, History: 16, Replicas: replicas,
		Description: "Flyerbase release pointers and rollout state"}
}

// PointerRouter is the Router the rollouts service uses for in-process
// targets: it writes the pointer, and WatchPointers applies it wherever the
// target is served.
type PointerRouter struct{ KV jetstream.KeyValue }

// Route implements Router.
func (r PointerRouter) Route(ctx context.Context, spec Spec, t Traffic) error {
	p := NewPointer(spec, t)
	p.Updated = time.Now().UTC()
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = r.KV.Put(ctx, PointerKey(spec.Kind, spec.Target), b)
	return err
}

// WatchPointers applies every pointer of one kind to a local router, first
// the current ones and then each change, until ctx ends. A router error is
// logged and retried on the next change of that pointer; the watch goes on.
func WatchPointers(ctx context.Context, kv jetstream.KeyValue, kind Kind, local Router) error {
	w, err := kv.Watch(ctx, pointerPrefix+keyToken(string(kind))+".>")
	if err != nil {
		return err
	}
	defer func() { _ = w.Stop() }()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-w.Updates():
			if !ok {
				return errors.New("rollout: pointer watch closed")
			}
			if e == nil || e.Operation() != jetstream.KeyValuePut {
				continue // nil marks the end of the initial values
			}
			var p Pointer
			if err := json.Unmarshal(e.Value(), &p); err != nil {
				slog.WarnContext(ctx, "rollout: bad pointer", "key", e.Key(), "err", err)
				continue
			}
			if err := local.Route(ctx, p.Spec(), p.Traffic()); err != nil {
				slog.WarnContext(ctx, "rollout: apply pointer", "key", e.Key(), "err", err)
			}
		}
	}
}

// ReadPointer returns a target's pointer, or nil when it has none.
func ReadPointer(ctx context.Context, kv jetstream.KeyValue, kind Kind, target string) (*Pointer, error) {
	e, err := kv.Get(ctx, PointerKey(kind, target))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Pointer
	return &p, json.Unmarshal(e.Value(), &p)
}

// Store persists rollouts so a restarted manager resumes them.
type Store interface {
	Save(ctx context.Context, r Rollout) error
	List(ctx context.Context) ([]Rollout, error)
}

// KVStore keeps rollouts in the same bucket as the pointers.
type KVStore struct{ KV jetstream.KeyValue }

// Save implements Store.
func (s KVStore) Save(ctx context.Context, r Rollout) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.KV.Put(ctx, rolloutPrefix+keyToken(r.Spec.ID), b)
	return err
}

// List implements Store.
func (s KVStore) List(ctx context.Context) ([]Rollout, error) {
	lister, err := s.KV.ListKeysFiltered(ctx, rolloutPrefix+">")
	if err != nil {
		return nil, err
	}
	var out []Rollout
	for k := range lister.Keys() {
		e, err := s.KV.Get(ctx, k)
		if err != nil {
			if errors.Is(err, jetstream.ErrKeyNotFound) {
				continue
			}
			return nil, err
		}
		var r Rollout
		if err := json.Unmarshal(e.Value(), &r); err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out = append(out, r)
	}
	return out, nil
}
