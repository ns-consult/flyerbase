package erasure

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Once completeBy passes, Sweep removes the requested and planned events,
// which name documents, and keeps the completed record. Requests not yet
// due, and requests still running, keep everything.
func TestSweep(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	if _, err := f.api.Create(ctx, alice, "posts/a", post("a"), ""); err != nil {
		t.Fatal(err)
	}
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	w := &Worker{Ledger: l, Eraser: f.er, Now: func() time.Time { return now }}
	done, err := l.RequestPaths(ctx, "ops", []string{"posts/a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Process(ctx, done); err != nil {
		t.Fatal(err)
	}
	open, err := l.RequestPaths(ctx, "ops", []string{"posts/b"})
	if err != nil {
		t.Fatal(err)
	}

	if n, err := l.Sweep(ctx, now.Add(Window-time.Second)); err != nil || n != 0 {
		t.Fatalf("early sweep removed %d: %v", n, err)
	}
	if n, err := l.Sweep(ctx, now.Add(Window)); err != nil || n != 2 {
		t.Fatalf("sweep removed %d, want 2: %v", n, err)
	}
	evs := ledgerEvents(t, f.js, l, done)
	if len(evs) != 1 || evs[0].Type != event.ErasureCompleted {
		t.Fatalf("done request left %v", types(evs))
	}
	if got := ledgerEvents(t, f.js, l, open); len(got) != 1 || got[0].Type != event.ErasureRequested {
		t.Fatalf("open request left %v", types(got))
	}
	st, err := l.State(ctx, done)
	if err != nil || st.Type != event.ErasureCompleted {
		t.Fatalf("state after sweep %+v: %v", st, err)
	}
	if n, err := l.Sweep(ctx, now.Add(2*Window)); err != nil || n != 0 {
		t.Fatalf("second sweep removed %d: %v", n, err)
	}
}

// Reapply asks again, with the same paths, for each request made at or
// after since, and leaves older ones alone.
func TestReapply(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := l.RequestPaths(ctx, "ops", []string{"posts/old"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	since := time.Now()
	recent, err := l.RequestPaths(ctx, "ops", []string{"posts/b", "posts/a"})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := l.Reapply(ctx, "restore", since)
	if err != nil || len(ids) != 1 || ids[0] == recent || ids[0] == old {
		t.Fatalf("reapply %v: %v", ids, err)
	}
	evs := ledgerEvents(t, f.js, l, ids[0])
	var r Requested
	if len(evs) != 1 || json.Unmarshal(evs[0].Data, &r) != nil {
		t.Fatalf("new request %v", types(evs))
	}
	if !slices.Equal(r.Scope.Paths, []string{"posts/b", "posts/a"}) || r.RequestedBy != "restore (reapply "+recent+")" {
		t.Errorf("new request %+v", r)
	}
	if ids, err := l.Reapply(ctx, "restore", time.Now().Add(time.Hour)); err != nil || len(ids) != 0 {
		t.Errorf("future since: %v %v", ids, err)
	}
}
