package dataapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A function that reacts to approval.v1.granted writes within milliseconds
// of it. The rules read the approval from the projection, so the write must
// wait for the approval to be projected instead of being denied.
func TestWriteWaitsForApprovalToBeProjected(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	api := &API{Log: l, Store: st, Domain: map[string]DomainEvents{"approvals": ApprovalEvents}, ReadWait: 300 * time.Millisecond}

	if err := api.awaitApproval(ctx, "nope"); err != nil {
		t.Fatalf("an approval that doesn't exist needs no wait: %v", err)
	}
	ev, err := event.New(event.ApprovalGranted, "documents/approvals/a1", event.Origin{Source: "//t", AuthType: event.AuthUser, AuthID: "carol"},
		event.DocumentData{New: map[string]any{"decision": "granted", "event": "e1"}})
	if err != nil {
		t.Fatal(err)
	}
	ev.ApprovalID = "a1"
	if _, err := l.Append(ctx, "approvals/a1", 0, ev); err != nil {
		t.Fatal(err)
	}
	// Nothing projects yet: the wait times out as not caught up, which
	// callers retry, rather than letting the rules deny.
	if err := api.awaitApproval(ctx, "a1"); !errors.Is(err, ErrNotLatest) {
		t.Fatalf("want ErrNotLatest while the projection lags, got %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	defer func() { cancel(); <-done }()
	api.ReadWait = 10 * time.Second
	if err := api.awaitApproval(ctx, "a1"); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.Get(ctx, "approvals/a1"); !found {
		t.Fatal("approval not projected after the wait")
	}
}
