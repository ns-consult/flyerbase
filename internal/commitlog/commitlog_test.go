package commitlog

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

func newLog(t *testing.T) *Log {
	_, js := testenv.NATS(t)
	l := &Log{JS: js, Scope: scope}
	if err := l.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	return l
}

func ev(t *testing.T, typ string) *event.Event {
	e, err := event.New(typ, "documents/posts/p1",
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"title": "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestAppendCreateThenUpdate(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	v1, err := l.Append(ctx, "posts/p1", 0, ev(t, event.DocumentCreated))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, "posts/p1", 0, ev(t, event.DocumentCreated)); !errors.Is(err, ErrConflict) {
		t.Fatalf("second create must conflict, got %v", err)
	}
	v2, err := l.Append(ctx, "posts/p1", v1, ev(t, event.DocumentUpdated))
	if err != nil || v2 <= v1 {
		t.Fatal(v2, err)
	}
	if _, err := l.Append(ctx, "posts/p1", v1, ev(t, event.DocumentUpdated)); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update must conflict, got %v", err)
	}
	if v, _ := l.Version(ctx, "posts/p1"); v != v2 {
		t.Fatalf("version %d, want %d", v, v2)
	}
	if v, _ := l.Version(ctx, "posts/none"); v != 0 {
		t.Fatal("unwritten doc must be version 0")
	}
}

func TestRetryIsDeduplicated(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	e := ev(t, event.DocumentCreated)
	v1, err := l.Append(ctx, "posts/p1", 0, e)
	if err != nil {
		t.Fatal(err)
	}
	// Same event id again, as a retry after a lost ack would send.
	v2, err := l.Append(ctx, "posts/p1", Any, e)
	if err != nil || v2 != v1 {
		t.Fatalf("duplicate should return the original sequence: %d %d %v", v1, v2, err)
	}
}

func TestExactlyOneRacerWins(t *testing.T) {
	l := newLog(t)
	ctx := context.Background()
	v, _ := l.Append(ctx, "posts/p1", 0, ev(t, event.DocumentCreated))
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := l.Append(ctx, "posts/p1", v, ev(t, event.DocumentUpdated)); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d writers won", wins.Load())
	}
}

func TestInvalidEventRejected(t *testing.T) {
	l := newLog(t)
	e := ev(t, event.DocumentCreated)
	e.AuthType = ""
	if _, err := l.Append(context.Background(), "posts/p1", 0, e); !errors.Is(err, event.ErrInvalid) {
		t.Fatal(err)
	}
}
