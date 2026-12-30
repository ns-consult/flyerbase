package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// A replica that waits for its turn to materialize must not keep a snapshot open: an
// index could never be built beside it, and Postgres couldn't clean up old rows.
func TestStandbyLetsIndexesBuild(t *testing.T) {
	e := setup(t) // it materializes already
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- (&Materializer{JS: e.log.JS, Scope: scope, Store: e.store, Gen: 1}).Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	seq := write(t, e.log, event.DocumentCreated, "p/1", commitlog.Any, map[string]any{"s": 1, "n": 1})
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * lockPoll) // the second one stands by now
	bctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	ix := query.Index{Group: "p", Fields: []query.Order{{Field: "s", Direction: "asc"}, {Field: "n", Direction: "asc"}}}
	if err := e.store.EnsureIndexes(bctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatalf("an index beside a materializer that waits: %v", err)
	}
}
