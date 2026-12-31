package commitlog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// asked counts what a Log asks for its stream, and can hold the answers back.
type asked struct {
	jetstream.JetStream
	n    atomic.Int64
	gate chan struct{} // nil: none is held back
}

func (a *asked) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	a.n.Add(1)
	s, err := a.JetStream.Stream(ctx, name) // what the leader has now
	if a.gate != nil {
		select {
		case <-a.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s, err
}

// Whatever was acknowledged before Head was called is at or below its answer,
// also while others write and ask.
func TestHeadHasEveryWriteBeforeIt(t *testing.T) {
	l := newLog(t)
	var wg sync.WaitGroup
	for w := range 32 {
		wg.Go(func() {
			for i := range 30 {
				seq, err := l.Append(t.Context(), fmt.Sprintf("posts/%d-%d", w, i), 0, ev(t, event.DocumentCreated))
				if err != nil {
					t.Error(err)
					return
				}
				if head, err := l.Head(t.Context()); err != nil || head < seq {
					t.Errorf("Head = %d, %v after a write at %d", head, err, seq)
				}
			}
		})
	}
	wg.Wait()
}

// Callers don't get the answer to a request that was sent before they came, and
// those that wait together share the next one.
func TestHeadSharesOnlyLaterRequests(t *testing.T) {
	l := newLog(t)
	js := &asked{JetStream: l.JS, gate: make(chan struct{})}
	l.JS = js
	type answer struct {
		seq uint64
		err error
	}
	ask := func(ctx context.Context) chan answer {
		c := make(chan answer, 1)
		go func() {
			seq, err := l.Head(ctx)
			c <- answer{seq, err}
		}()
		return c
	}
	sent := func(n int64) {
		t.Helper()
		for i := 0; js.n.Load() < n; i++ {
			if i > 500 {
				t.Fatalf("%d requests, want %d", js.n.Load(), n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// As many as may be under way, all from before the write.
	var early []chan answer
	for i := range maxHeads {
		early = append(early, ask(t.Context()))
		sent(int64(i + 1))
	}
	time.Sleep(50 * time.Millisecond) // the leader has answered; the answers are held back
	seq, err := (&Log{JS: js.JetStream, Scope: scope}).Append(t.Context(), "posts/p1", 0, ev(t, event.DocumentCreated))
	if err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(t.Context())
	first := ask(gone)
	var late []chan answer
	for range 20 {
		late = append(late, ask(t.Context()))
	}
	time.Sleep(50 * time.Millisecond)
	// One that gives up leaves at once, and takes nothing from the others.
	cancel()
	if a := <-first; !errors.Is(a.err, context.Canceled) {
		t.Fatalf("a canceled caller got %v", a)
	}
	close(js.gate)
	for _, c := range early {
		if a := <-c; a.err != nil || a.seq != 0 {
			t.Fatalf("before the write: %v", a)
		}
	}
	for _, c := range late {
		if a := <-c; a.err != nil || a.seq != seq {
			t.Fatalf("after the write at %d: %v", seq, a)
		}
	}
	if n := js.n.Load(); n != maxHeads+1 {
		t.Fatalf("%d requests, want %d: the 20 share one", n, maxHeads+1)
	}
	// It goes on working after that.
	if got, err := l.Head(t.Context()); err != nil || got != seq {
		t.Fatal(got, err)
	}
}
