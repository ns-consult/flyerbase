package dataapi

import (
	"context"
	"errors"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// A repeat with the key of a write that committed returns its result and
// writes nothing, even after the document moved on and the repeat's own
// precondition no longer holds.
func TestIdempotencyKey(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	alice := Principal{AuthType: event.AuthUser, ID: "alice"}
	bob := Principal{AuthType: event.AuthUser, ID: "bob"}
	created, err := f.api.Create(ctx, alice, "posts/k", post("alice", "private", false), "")
	if err != nil {
		t.Fatal(err)
	}

	kctx := WithIdempotencyKey(ctx, "w-1")
	first, err := f.api.Update(kctx, alice, "posts/k", map[string]any{"title": "one"}, nil, created.Version, "")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := f.api.Update(ctx, alice, "posts/k", map[string]any{"title": "two"}, nil, first.Version, "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.api.Update(kctx, alice, "posts/k", map[string]any{"title": "one"}, nil, created.Version, "")
	if err != nil || again.Version != first.Version || again.EventID != first.EventID {
		t.Fatalf("repeat: %+v %v; want the first result %+v", again, err, first)
	}
	if v, _ := f.log.Version(ctx, "posts/k"); v != moved.Version {
		t.Fatalf("the repeat wrote: version %d, want %d", v, moved.Version)
	}
	// The same key from someone else is a different key.
	if _, err := f.api.Update(WithIdempotencyKey(ctx, "w-1"), bob, "posts/k", map[string]any{"title": "x"}, nil, created.Version, ""); err == nil {
		t.Fatal("bob's write with alice's key succeeded")
	}

	req := CommitRequest{
		IdempotencyKey: "c-1",
		Reads:          []ReadVersion{{Path: "posts/k", Version: moved.Version}},
		Writes: []BatchWrite{
			{Op: "update", Path: "posts/k", Data: map[string]any{"title": "three"}, UpdateMask: []string{"title"}},
			{Op: "create", Path: "posts/k2", Data: post("alice", "private", false)},
		},
	}
	c1, err := f.api.Commit(ctx, alice, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.api.Update(ctx, alice, "posts/k", map[string]any{"title": "four"}, nil, c1.Writes[0].Version, ""); err != nil {
		t.Fatal(err)
	}
	c2, err := f.api.Commit(ctx, alice, req)
	if err != nil || c2.TransactionID != c1.TransactionID || c2.Writes[1].Version != c1.Writes[1].Version {
		t.Fatalf("repeated commit: %+v %v; want %+v", c2, err, c1)
	}
	if err := checkKey(alice, "bad key!"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad key: %v", err)
	}
	// Callers without a token share one scope: short keys are refused.
	nobody := Principal{AuthType: event.AuthUnauthenticated}
	if err := checkKey(nobody, "order-1"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("short anonymous key: %v", err)
	}
	if err := checkKey(nobody, "fs-0123456789abcdef0123456789abcdef"); err != nil {
		t.Fatalf("random anonymous key: %v", err)
	}
	if err := checkKey(alice, "order-1"); err != nil {
		t.Fatalf("short key of a signed-in caller: %v", err)
	}
}

// A keyed write that failed when no time was left to check whether an
// earlier attempt committed has an unknown outcome, not the failure: a
// runner told "conflict" would run the transaction again, and apply it
// twice if the earlier attempt had committed.
func TestSettledOutOfTime(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok, err := f.api.settled(ctx, f.log, "posts/k", "kx:0", nil, ErrConflict)
	if ok || !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("settled out of time: %v, %v; want ErrUnknownOutcome", ok, err)
	}
}
