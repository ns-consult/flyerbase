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
