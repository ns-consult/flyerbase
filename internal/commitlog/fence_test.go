package commitlog

import (
	"context"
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

// A batch gets in between writers that never pause, on a cluster, where there
// is always a write on its way.
func TestHold(t *testing.T) {
	c := faults.NewCluster(t, 3)
	_, js := c.Connect(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	l := &Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(js, scope.Stream(), 30*time.Second)
	wctx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var written atomic.Int64
	for i := range 8 {
		wg.Go(func() {
			w := &Log{JS: js, Scope: scope}
			for n := 0; wctx.Err() == nil; n++ {
				path := fmt.Sprintf("others/w%d-%d", i, n)
				if _, err := w.Append(ctx, path, 0, created(t, path)); err != nil {
					t.Error(err)
					return
				}
				written.Add(1)
			}
		})
	}
	for written.Load() < 50 {
		time.Sleep(time.Millisecond)
	}
	try := func(hold bool) (tries int) {
		for tries = 1; tries < 100; tries++ {
			if hold && tries%10 == 1 {
				l.Hold(maxHold)
			}
			end, err := l.LastFromLeader(ctx)
			if err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("holds/%v-%d", hold, tries)
			_, err = l.AppendBatchAt(ctx, path, []Write{{Path: path, Event: created(t, path)}}, nil, end)
			if err == nil {
				l.Hold(0)
				return tries
			}
			if !errors.Is(err, ErrMoved) {
				t.Fatal(err)
			}
		}
		return tries
	}
	alone := try(false)
	before := written.Load()
	with := try(true)
	t.Logf("%d tries, and %d with a hold", alone, with)
	if with > 50 {
		t.Errorf("a batch with a hold took %d tries", with)
	}
	// The others go on.
	for deadline := time.Now().Add(5 * time.Second); written.Load() < before+50; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the other writers stopped")
		}
	}
	stop()
	wg.Wait()
}

func TestHoldsLeaveHalfOfTheTime(t *testing.T) {
	var h holds
	var held time.Duration
	start := time.Now()
	for time.Since(start) < time.Second {
		h.ask(time.Hour) // it is asked for all the time
		h.mu.Lock()
		if time.Now().Before(h.until) {
			held += time.Millisecond
		}
		h.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if held > 600*time.Millisecond {
		t.Errorf("held for %s of a second", held)
	}
	h = holds{}
	h.ask(maxHold)
	go func() { time.Sleep(10 * time.Millisecond); h.ask(0) }()
	start = time.Now()
	h.wait(context.Background())
	if d := time.Since(start); d < 5*time.Millisecond || d > 80*time.Millisecond {
		t.Errorf("waited %s for a hold that was over after 10ms", d)
	}
	start = time.Now()
	h.wait(context.Background())
	if d := time.Since(start); d > 5*time.Millisecond {
		t.Errorf("waited %s without a hold", d)
	}
}
