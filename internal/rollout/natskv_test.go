package rollout

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestPointersAndStore(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kv, err := js.CreateKeyValue(ctx, BucketConfig("FB_DEMO_DEV_ROLLOUTS", 1))
	if err != nil {
		t.Fatal(err)
	}

	// A serving process applies pointers through its local router.
	var mu sync.Mutex
	var applied []Traffic
	local := RouterFunc(func(_ context.Context, s Spec, tr Traffic) error {
		mu.Lock()
		defer mu.Unlock()
		if s.Target != "ns/fn x" || s.Stable != "a" {
			t.Errorf("spec %+v", s)
		}
		applied = append(applied, tr)
		return nil
	})
	go func() { _ = WatchPointers(ctx, kv, KindFunction, local) }()

	ck := &clock{t: time.Now()}
	c := &Controller{Routers: map[Kind]Router{KindFunction: PointerRouter{KV: kv}}, Now: ck.now}
	m := NewManager(c)
	m.Store = KVStore{KV: kv}
	spec := Spec{ID: "ro/1", Kind: KindFunction, Target: "ns/fn x", Stable: "a", Candidate: "b",
		Strategy: Strategy{Steps: []Step{{Weight: 10, Hold: time.Minute}, {Weight: 50, Hold: time.Minute}}}}
	if _, err := m.Start(ctx, spec); err != nil {
		t.Fatal(err)
	}
	p, err := ReadPointer(ctx, kv, KindFunction, "ns/fn x")
	if err != nil || p == nil || p.Weight != 10 || p.Rollout != "ro/1" {
		t.Fatalf("pointer %+v %v", p, err)
	}

	// A new manager restores the rollout from the store and carries on.
	m2 := NewManager(c)
	m2.Store = KVStore{KV: kv}
	if err := m2.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	ck.add(2 * time.Minute)
	m2.Tick(ctx)
	ck.add(2 * time.Minute)
	m2.Tick(ctx)
	got, err := m2.Get("ro/1")
	if err != nil || got.Status.Phase != Promoted {
		t.Fatalf("%+v %v", got.Status, err)
	}
	stored, _ := KVStore{KV: kv}.List(ctx)
	if len(stored) != 1 || stored[0].Status.Phase != Promoted {
		t.Fatalf("stored %+v", stored)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(applied)
		last := Traffic{}
		if n > 0 {
			last = applied[n-1]
		}
		mu.Unlock()
		if last.Weight == 100 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watcher saw %d pointers, last %+v", n, last)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
