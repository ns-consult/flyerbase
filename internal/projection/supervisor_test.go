package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func waitApplied(t *testing.T, st *Store, gen int, seq uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		a, err := st.Applied(context.Background(), gen)
		if err == nil && a >= seq {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("generation %d stuck at %d, want %d (%v)", gen, a, seq, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The blue-green flow for data: rebuild into a new generation, compare,
// switch, keep the old one for rollback, then drop it.
func TestRebuildCompareSwitchDrop(t *testing.T) {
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
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- (&Supervisor{JS: js, Scope: scope, Store: st, Poll: 50 * time.Millisecond}).Run(sctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	v1 := write(t, l, event.DocumentCreated, "posts/p1", 0, map[string]any{"title": "a"})
	write(t, l, event.DocumentCreated, "posts/p2", 0, map[string]any{"title": "b"})
	write(t, l, event.DocumentUpdated, "posts/p1", v1, map[string]any{"title": "a2"})
	v := write(t, l, event.DocumentCreated, "users/u1", 0, map[string]any{"name": "u"})
	waitApplied(t, st, 1, v)

	g, err := st.NewGeneration(ctx, StateActive, 0, nil)
	if err != nil || g != 2 {
		t.Fatalf("%d %v", g, err)
	}
	waitApplied(t, st, 2, v)
	cmp, err := st.CompareWhenAligned(ctx, 1, 2, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !cmp.Equal() || cmp.At != v || cmp.Collections["posts"][0].Count != 2 {
		t.Fatalf("%+v", cmp)
	}
	if err := st.Switch(ctx, 2); err != nil {
		t.Fatal(err)
	}
	// Both keep materializing after the switch.
	v = write(t, l, event.DocumentCreated, "posts/p3", 0, map[string]any{"title": "c"})
	waitApplied(t, st, 1, v)
	waitApplied(t, st, 2, v)
	if d, ok, _ := st.Get(ctx, "posts/p3"); !ok || d.Data["title"] != "c" {
		t.Fatal("live generation 2 does not serve new writes")
	}

	// A difference is caught.
	if _, err := pool.Exec(ctx, `UPDATE docs_g1 SET data = '{"title":"tampered"}' WHERE path = 'posts/p2'`); err != nil {
		t.Fatal(err)
	}
	cmp, err = st.CompareWhenAligned(ctx, 1, 2, 5*time.Second)
	if err != nil || cmp.Equal() || len(cmp.Mismatched) != 1 || cmp.Mismatched[0] != "posts" {
		t.Fatalf("%+v %v", cmp, err)
	}

	// The live generation cannot be dropped; the old one can.
	if err := st.MarkDropping(ctx, 2); err == nil {
		t.Fatal("dropped the live generation")
	}
	if err := st.MarkDropping(ctx, 1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		gens, _ := st.Generations(ctx)
		if len(gens) == 1 && gens[0].Gen == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("generation 1 not dropped: %+v", gens)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'docs_g1' AND table_schema = current_schema()`).Scan(&n)
	if n != 0 {
		t.Fatal("docs_g1 still exists")
	}
	if _, err := js.Consumer(ctx, scope.Stream(), Durable(1)); err == nil {
		t.Fatal("consumer for generation 1 still exists")
	}

	// A scratch replay from a sequence holds only what changed since.
	sg, err := st.NewGeneration(ctx, StateScratch, v, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitApplied(t, st, sg, v)
	var rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM `+Table(sg)).Scan(&rows)
	if rows != 1 {
		t.Fatalf("scratch generation has %d rows, want 1", rows)
	}
}

// A new generation's row is never seen without its state and start: the
// Supervisor starts a materializer for any row it sees, and one seen
// between an insert and a later update replayed a scratch generation from
// the beginning of the log (CI: "scratch generation has 4 rows, want 1").
func TestNewGenerationSeenWhole(t *testing.T) {
	pool := testenv.Postgres(t)
	ctx := context.Background()
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	seen := make(chan Generation, 1)
	go func() {
		defer close(seen)
		for {
			select {
			case <-stop:
				return
			default:
			}
			gens, _ := st.Generations(ctx)
			for _, g := range gens {
				if g.Gen > 1 && (g.State != StateScratch || g.StartSeq != 7) {
					seen <- g
					return
				}
			}
		}
	}()
	for range 30 {
		if _, err := st.NewGeneration(ctx, StateScratch, 7, nil); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if g, ok := <-seen; ok {
		t.Fatalf("saw generation %d as %q from %d; want scratch from 7", g.Gen, g.State, g.StartSeq)
	}
}
