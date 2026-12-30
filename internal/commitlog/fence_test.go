package commitlog

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func created(t testing.TB, path string) *event.Event {
	t.Helper()
	ev, err := event.New(event.DocumentCreated, path, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"n": 1.0}})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestAppendBatchAt(t *testing.T) {
	_, js := testenv.NATS(t)
	l := &Log{JS: js, Scope: scope}
	ctx := t.Context()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	v1, err := l.Append(ctx, "holds/a", 0, created(t, "holds/a"))
	if err != nil {
		t.Fatal(err)
	}
	end, err := l.LastFromLeader(ctx)
	if err != nil || end != v1 {
		t.Fatalf("the log ends at %d, %v; want %d", end, err, v1)
	}
	at := func(path string, expect, last uint64, reads ...Read) error {
		_, err := l.AppendBatchAt(ctx, event.NewID(), []Write{{Path: path, Expect: expect, Event: created(t, path)}}, reads, last)
		return err
	}
	// Right after what was looked at, with and without a read check ahead.
	if err := at("orders/a", 0, end); err != nil {
		t.Fatal(err)
	}
	if err := at("orders/b", 0, end); !errors.Is(err, ErrMoved) {
		t.Fatalf("after another write: %v, want ErrMoved", err)
	}
	end, _ = l.LastFromLeader(ctx)
	if err := at("orders/b", 0, end, Read{Path: "holds/a", Version: v1}); err != nil {
		t.Fatal(err)
	}
	// A precondition of its own that fails is a conflict, not a reason to look again.
	end, _ = l.LastFromLeader(ctx)
	if err := at("orders/a", 0, end); !errors.Is(err, ErrConflict) || errors.Is(err, ErrMoved) {
		t.Fatalf("over an existing document: %v, want ErrConflict", err)
	}
	if err := at("orders/c", 0, end, Read{Path: "holds/a", Version: v1 + 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("with an old read: %v, want ErrConflict", err)
	}
	if now, _ := l.LastFromLeader(ctx); now != end {
		t.Fatalf("a refused batch wrote something: %d to %d", end, now)
	}
}

func TestNextChange(t *testing.T) {
	_, js := testenv.NATS(t)
	l := &Log{JS: js, Scope: scope}
	ctx := t.Context()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	paths := []string{"holds/a", "orders/a", "orders/a/holds/b", "holds/c d", "orders/a/lines/1/holds/x", "orders/ab/holds/y", "holds~/z"}
	for _, p := range paths {
		if _, err := l.Append(ctx, p, 0, created(t, p)); err != nil {
			t.Fatal(err)
		}
	}
	end, err := l.LastFromLeader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		docs        Documents
		after, upTo uint64
		want        []string
	}{
		{Documents{Collection: "holds"}, 0, end, []string{"holds/a", "holds/c d"}},
		{Documents{Collection: "holds"}, 1, end, []string{"holds/c d"}},
		{Documents{Collection: "holds"}, 0, 3, []string{"holds/a"}},
		{Documents{Collection: "holds"}, 4, end, nil},
		{Documents{Collection: "orders/a/holds"}, 0, end, []string{"orders/a/holds/b"}},
		{Documents{Under: "orders/a"}, 0, end, []string{"orders/a/holds/b", "orders/a/lines/1/holds/x"}},
		{Documents{}, 0, end, paths},
	} {
		var got []string
		for after := c.after; ; {
			ch, found, err := l.NextChange(ctx, c.docs, after, c.upTo)
			if err != nil {
				t.Fatal(err)
			}
			if !found {
				break
			}
			got, after = append(got, ch.Path), ch.Seq
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%+v from %d to %d: %v, want %v", c.docs, c.after, c.upTo, got, c.want)
		}
	}
}

// On a stream with replicas a write that its leader has accepted is not stored
// yet, and so unseen by whoever reads the log. Clients that each create a hold
// only if there is none must not create two, whatever else is written.
func TestAppendBatchAtOnAReplicatedStream(t *testing.T) {
	if testing.Short() {
		t.Skip("cluster test")
	}
	c := faults.NewCluster(t, 3)
	_, js := c.Connect(t)
	l := &Log{JS: js, Scope: scope}
	ctx := t.Context()
	if err := l.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(js, scope.Stream(), 30*time.Second)

	stop := make(chan struct{})
	var noise sync.WaitGroup
	noise.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				p := fmt.Sprintf("other/%d", i)
				if _, err := l.Append(ctx, p, 0, created(t, p)); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	var moved atomic.Int64
	for round := range 40 {
		coll := fmt.Sprintf("rounds/%d/holds", round)
		var won atomic.Int64
		var wg sync.WaitGroup
		for i := range 6 {
			wg.Go(func() {
				p := fmt.Sprintf("%s/%d", coll, i)
				if i >= 4 { // a plain write, on the same terms or on none
					if _, err := l.Append(ctx, p, 0, created(t, p)); err != nil {
						t.Error(err)
					}
					return
				}
				for {
					end, err := l.LastFromLeader(ctx)
					if err != nil {
						t.Error(err)
						return
					}
					if _, found, err := l.NextChange(ctx, Documents{Collection: coll}, 0, end); err != nil || found {
						if err != nil {
							t.Error(err)
						}
						return
					}
					_, err = l.AppendBatchAt(ctx, event.NewID(), []Write{{Path: p, Expect: 0, Event: created(t, p)}}, nil, end)
					if errors.Is(err, ErrMoved) {
						moved.Add(1)
						continue
					}
					if err != nil {
						t.Error(err)
						return
					}
					won.Add(1)
					// Nothing was there before it.
					first, _, err := l.NextChange(ctx, Documents{Collection: coll}, 0, ^uint64(0))
					if err != nil || first.Path != p {
						t.Errorf("round %d: %s was created as the first hold, but %s came before (%v)", round, p, first.Path, err)
					}
					return
				}
			})
		}
		wg.Wait()
		if n := won.Load(); n > 1 {
			t.Fatalf("round %d: %d clients each created the only hold", round, n)
		}
	}
	close(stop)
	noise.Wait()
	if moved.Load() == 0 {
		t.Error("no batch ever met another write: the test shows nothing")
	}
}
