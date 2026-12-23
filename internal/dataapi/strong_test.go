package dataapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// WaitStrong waits for the shard a document is in, or for every shard,
// and only until the projection reaches the log head (#318).
func TestWaitStrongShards(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sh, err := commitlog.NewSharded(js, scope, testShards, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	api := &API{Shards: sh, Store: st, ReadWait: 300 * time.Millisecond}
	if err := api.WaitStrong(ctx, ""); err != nil {
		t.Fatalf("empty log: %v", err)
	}

	// Two documents in different shards; write only the first, with no
	// materializer running yet.
	a := "posts/a"
	ka, _ := subject.ShardOf(a, testShards)
	b := ""
	for _, id := range []string{"b", "c", "d", "e", "f", "g", "h", "i"} {
		if k, _ := subject.ShardOf("posts/"+id, testShards); k != ka {
			b = "posts/" + id
			break
		}
	}
	ev, err := event.New(event.DocumentCreated, "documents/"+a,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": 1.0}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sh.Append(ctx, a, 0, ev); err != nil {
		t.Fatal(err)
	}
	if err := api.WaitStrong(ctx, b); err != nil {
		t.Fatalf("other shard: %v", err)
	}
	for _, p := range []string{a, ""} {
		if err := api.WaitStrong(ctx, p); !errors.Is(err, ErrNotLatest) {
			t.Fatalf("WaitStrong(%q) before the projection caught up: %v", p, err)
		}
	}

	shards, _ := scope.Shards(testShards)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1, Shard: shards[ka]}).Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	api.ReadWait = 10 * time.Second
	for _, p := range []string{a, ""} {
		if err := api.WaitStrong(ctx, p); err != nil {
			t.Fatalf("WaitStrong(%q): %v", p, err)
		}
	}
	if _, found, err := st.Get(ctx, a); err != nil || !found {
		t.Fatalf("after a strong wait: found %v, %v", found, err)
	}
	if err := checkConsistency("sometimes"); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad consistency: %v", err)
	}
}
