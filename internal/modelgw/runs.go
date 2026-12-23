package modelgw

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Run is a swarm run as the gateway sees it (ADR-0015): the causal chain
// that starts at a SwarmRun's goal event.
type Run struct {
	// Correlation is the goal event's id, the key.
	Correlation string `json:"correlation"`
	// Name is the SwarmRun, namespace/name.
	Name string `json:"run"`
	// Tokens caps the run; zero counts without a cap.
	Tokens int `json:"tokens,omitempty"`
	// Stopped refuses every further model call in the run.
	Stopped bool `json:"stopped,omitempty"`
}

// RunStore finds the run a correlation belongs to.
type RunStore interface {
	Run(ctx context.Context, correlation string) (Run, bool, error)
}

// RunKey is the budget line counting a run's tokens.
func RunKey(correlation string) string { return "run/" + correlation }

// RunsBucket is the key-value bucket of a project env's swarm runs. The
// console's run controller writes it; the gateway reads it.
func RunsBucket(project, env string, replicas int) jetstream.KeyValueConfig {
	return jetstream.KeyValueConfig{
		Bucket: fmt.Sprintf("FB_%s_%s_SWARMRUNS", project, env), Replicas: replicas,
		// A run's entry outlives its SwarmRun by a while, so a deleted run
		// stays stopped for agents still reacting to it.
		TTL: 30 * 24 * time.Hour,
	}
}

// KVRuns keeps runs in the RunsBucket.
type KVRuns struct {
	KV jetstream.KeyValue
}

func runKey(correlation string) string {
	h := sha256.Sum256([]byte(correlation))
	return "r." + hex.EncodeToString(h[:16])
}

// Run implements RunStore.
func (k KVRuns) Run(ctx context.Context, correlation string) (Run, bool, error) {
	e, err := k.KV.Get(ctx, runKey(correlation))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, err
	}
	var r Run
	if err := json.Unmarshal(e.Value(), &r); err != nil {
		return Run{}, false, err
	}
	return r, true, nil
}

// Put records a run.
func (k KVRuns) Put(ctx context.Context, r Run) error {
	raw, _ := json.Marshal(r)
	_, err := k.KV.Put(ctx, runKey(r.Correlation), raw)
	return err
}

// All lists every recorded run.
func (k KVRuns) All(ctx context.Context) ([]Run, error) {
	keys, err := k.KV.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	var out []Run
	for key := range keys.Keys() {
		e, err := k.KV.Get(ctx, key)
		if err != nil {
			continue
		}
		var r Run
		if json.Unmarshal(e.Value(), &r) == nil {
			out = append(out, r)
		}
	}
	return out, nil
}
