package commitlog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
)

// An append whose replies are all lost may have committed, and says so.
func TestAppendOutcome(t *testing.T) {
	c := faults.NewCluster(t, 1)
	_, admin := c.Connect(t)
	ctx := context.Background()
	ps := faults.Proxies(t, c)
	_, js := faults.ConnectVia(t, ps)
	l := &Log{JS: js, Scope: scope, Timeout: 200 * time.Millisecond, Retries: 2}

	if err := (&Log{JS: admin, Scope: scope}).Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	ps[0].DropReplies(true)
	e := ev(t, event.DocumentCreated)
	_, err := l.Append(ctx, "posts/a", Any, e)
	ps[0].DropReplies(false)
	if !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("append with every reply lost: %v; want ErrUnknownOutcome", err)
	}
	// It did commit: the retry is recognized by its event id.
	seq, err := l.Append(ctx, "posts/a", Any, e)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := (&Log{JS: admin, Scope: scope}).Version(ctx, "posts/a"); err != nil || v != seq {
		t.Fatalf("version %d, %v; want %d", v, err, seq)
	}
}

// A write repeated with the same message ids commits once and returns the
// first commit's sequences, even after its documents moved on and with
// other events (a client that rebuilt the write before repeating it).
func TestKeyedRepeat(t *testing.T) {
	c := faults.NewCluster(t, 3)
	_, js := c.Connect(t)
	ctx := context.Background()
	l := &Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	batch := func(expect uint64) []Write {
		var ws []Write
		for i, p := range []string{"posts/a", "posts/b"} {
			e := ev(t, event.DocumentCreated)
			e.TransactionID, e.TransactionSize = "tx", 2
			ws = append(ws, Write{Path: p, Expect: expect, Event: e, MsgID: "key1:" + string(rune('0'+i))})
		}
		return ws
	}
	first, err := l.AppendBatch(ctx, "b1", batch(0), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, "posts/a", Any, ev(t, event.DocumentUpdated)); err != nil {
		t.Fatal(err)
	}
	for _, expect := range []uint64{0, Any} {
		again, err := l.AppendBatch(ctx, "b2", batch(expect), nil)
		if err != nil || again[0] != first[0] || again[1] != first[1] {
			t.Fatalf("repeat (expect %d): %v %v; want %v", expect, again, err, first)
		}
	}

	one, err := l.AppendKeyed(ctx, "posts/c", 0, ev(t, event.DocumentCreated), "key2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(ctx, "posts/c", one, ev(t, event.DocumentUpdated)); err != nil {
		t.Fatal(err)
	}
	again, err := l.AppendKeyed(ctx, "posts/c", 0, ev(t, event.DocumentCreated), "key2")
	if err != nil || again != one {
		t.Fatalf("repeat: %d %v; want %d", again, err, one)
	}
	e, err := l.Event(ctx, one)
	if err != nil || e.Type != event.DocumentCreated {
		t.Fatalf("event at %d: %+v %v", one, e, err)
	}
}
