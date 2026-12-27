package projection

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A batch is never split across projection transactions, even when it is
// larger than the materializer's batch size.
func TestBatchAppliedWhole(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Write before the materializer starts, so it sees everything at once
	// and has to cut somewhere.
	write(t, l, event.DocumentCreated, "posts/before", 0, map[string]any{"n": 0})
	var ws []commitlog.Write
	for i := range 7 {
		e, _ := event.New(event.DocumentCreated, fmt.Sprintf("documents/posts/t%d", i),
			event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"n": i}})
		e.TransactionID, e.TransactionSize = "tx1", 7
		ws = append(ws, commitlog.Write{Path: fmt.Sprintf("posts/t%d", i), Expect: 0, Event: e})
	}
	seqs, err := l.AppendBatch(ctx, "tx1", ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	after := write(t, l, event.DocumentCreated, "posts/after", 0, map[string]any{"n": 9})

	var mu sync.Mutex
	var applied []uint64
	reported := make(chan struct{})
	run(t, &Materializer{JS: js, Scope: scope, Store: st, Gen: 1, MaxBatch: 3, OnApplied: func(seq uint64, _ int) {
		mu.Lock()
		applied = append(applied, seq)
		mu.Unlock()
		if seq == after {
			close(reported)
		}
	}})
	if err := st.WaitFor(ctx, after, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// A pass is reported after its commit, so WaitFor can return first.
	select {
	case <-reported:
	case <-time.After(5 * time.Second):
		t.Fatal("the last pass was never reported")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, a := range applied {
		if a >= seqs[0] && a < seqs[len(seqs)-1] {
			t.Fatalf("a projection transaction ended inside the batch at %d (batch %d..%d, passes %v)", a, seqs[0], seqs[len(seqs)-1], applied)
		}
	}
	if len(applied) < 2 {
		t.Fatalf("expected several passes, got %v", applied)
	}
}
