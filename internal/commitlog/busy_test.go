package commitlog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/faults"
)

// While a write to a document can't be replicated, the stream refuses every
// other write to it. That is not a conflict: the document is still at the
// version those writes expect.
func TestBusyIsNotAConflict(t *testing.T) {
	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	ctx := context.Background()
	al := &Log{JS: admin, Scope: scope}
	if err := al.Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	v, err := al.Append(ctx, "posts/a", 0, ev(t, event.DocumentCreated))
	if err != nil {
		t.Fatal(err)
	}

	// The leader alone still takes requests, but can't commit.
	lead := c.StreamLeader(ctx, admin, scope.Stream())
	if lead < 0 {
		t.Fatal("the stream has no leader")
	}
	_, js := faults.ConnectVia(t, []*faults.Proxy{faults.NewProxy(t, c.Addr(lead))})
	// One attempt, which is 30 tries on a busy document. Ten seconds after the
	// cluster started, a server that has lost the others answers reads with
	// "temporarily unavailable" instead, so the writes below must be done by then.
	l := &Log{JS: js, Scope: scope, Timeout: 300 * time.Millisecond, Retries: 1}
	for i := range c.Size() {
		if i != lead {
			c.Kill(i)
		}
	}
	if _, err := l.Append(ctx, "posts/a", v, ev(t, event.DocumentUpdated)); !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("the write that can't be replicated: %v; want ErrUnknownOutcome", err)
	}

	batch := func(ctx context.Context) error {
		e := ev(t, event.DocumentUpdated)
		e.TransactionID, e.TransactionSize = "tx", 1
		_, err := l.AppendBatch(ctx, e.ID, []Write{{Path: "posts/a", Expect: v, Event: e}}, nil)
		return err
	}
	single := func(ctx context.Context) error {
		_, err := l.Append(ctx, "posts/a", v, ev(t, event.DocumentUpdated))
		return err
	}
	for name, write := range map[string]func(context.Context) error{"append": single, "batch": batch} {
		if err := write(ctx); !errors.Is(err, ErrBusy) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
			t.Errorf("%s: %v; want ErrBusy", name, err)
		}
	}
}

// Running out of time on a busy document is still a refusal, not a timeout
// that leaves the caller guessing.
func TestStoppedWhileBusy(t *testing.T) {
	if err := stopped(ErrBusy, context.DeadlineExceeded); !errors.Is(err, ErrBusy) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("busy, then out of time: %v", err)
	}
	if err := stopped(errors.New("other"), context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("out of time: %v", err)
	}
}
