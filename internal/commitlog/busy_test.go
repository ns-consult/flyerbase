package commitlog

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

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

// Some seconds after a server has lost the others, it answers message gets
// with "temporarily unavailable", while the stream leader still refuses
// writes to a busy document. Those writes certainly did not commit: they say
// so, and stay out of the log when the servers are back.
func TestRefusedWithoutQuorum(t *testing.T) {
	c := faults.NewCluster(t, 3)
	_, admin := c.Connect(t)
	ctx := context.Background()
	if err := (&Log{JS: admin, Scope: scope}).Ensure(ctx, 3); err != nil {
		t.Fatal(err)
	}
	c.WaitHealthy(admin, scope.Stream(), 30*time.Second)
	v, err := (&Log{JS: admin, Scope: scope}).Append(ctx, "posts/a", 0, ev(t, event.DocumentCreated))
	if err != nil {
		t.Fatal(err)
	}
	lead := c.StreamLeader(ctx, admin, scope.Stream())
	if lead < 0 {
		t.Fatal("the stream has no leader")
	}
	_, js := faults.ConnectVia(t, []*faults.Proxy{faults.NewProxy(t, c.Addr(lead))})
	l := &Log{JS: js, Scope: scope, Timeout: 300 * time.Millisecond, Retries: 2}
	for i := range c.Size() {
		if i != lead {
			c.Kill(i)
		}
	}
	batch := func(e *event.Event) error {
		e.TransactionID, e.TransactionSize = "tx", 1
		_, err := l.AppendBatch(ctx, e.ID, []Write{{Path: "posts/a", Expect: v, Event: e}}, nil)
		return err
	}

	// The first attempt goes unanswered, and the second is refused because
	// the first is still being replicated: that settles nothing.
	pending := ev(t, event.DocumentUpdated)
	if err := batch(pending); !errors.Is(err, ErrUnknownOutcome) {
		t.Fatalf("the batch that can't be replicated: %v; want ErrUnknownOutcome", err)
	}

	unavailable := func() bool {
		_, _, _, err := l.Latest(ctx, "posts/a")
		var apiErr *jetstream.APIError
		return errors.As(err, &apiErr) && apiErr.Code == http.StatusServiceUnavailable
	}
	for deadline := time.Now().Add(30 * time.Second); !unavailable(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server that lost the others still answers message gets")
		}
	}
	refused := map[string]string{} // event id: how it was written
	for name, write := range map[string]func(*event.Event) error{
		"batch": batch,
		"append": func(e *event.Event) error {
			_, err := l.Append(ctx, "posts/a", v, e)
			return err
		},
	} {
		e := ev(t, event.DocumentUpdated)
		switch err := write(e); {
		case errors.Is(err, ErrUnknownOutcome):
			// The leader has given up its lead by now, so nobody answers.
			t.Logf("%s: %v", name, err)
		case errors.Is(err, ErrBusy) && !errors.Is(err, ErrConflict):
			refused[e.ID] = name
		default:
			t.Errorf("%s: %v; want ErrBusy", name, err)
		}
	}

	c.RestartAll()
	c.WaitHealthy(admin, scope.Stream(), 60*time.Second)
	al := &Log{JS: admin, Scope: scope}
	head, err := al.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for seq := v; seq <= head; seq++ {
		e, err := al.Event(ctx, seq)
		for deadline := time.Now().Add(30 * time.Second); err != nil && time.Now().Before(deadline); e, err = al.Event(ctx, seq) {
			time.Sleep(100 * time.Millisecond) // still settling after the restart
		}
		if err != nil {
			t.Fatal(err)
		}
		if name := refused[e.ID]; name != "" {
			t.Errorf("the refused %s is in the log at %d", name, seq)
		}
	}
}

// A write that no server takes did not commit either.
func TestNoLeaderIsARefusal(t *testing.T) {
	c := faults.NewCluster(t, 1)
	_, js := c.Connect(t)
	l := &Log{JS: js, Scope: scope, Timeout: time.Second, Retries: 1} // and no stream
	e := ev(t, event.DocumentCreated)
	if _, err := l.Append(context.Background(), "posts/a", 0, e); !errors.Is(err, ErrBusy) {
		t.Errorf("append: %v; want ErrBusy", err)
	}
	e.TransactionID, e.TransactionSize = "tx", 1
	if _, err := l.AppendBatch(context.Background(), "b1", []Write{{Path: "posts/a", Event: e}}, nil); !errors.Is(err, ErrBusy) {
		t.Errorf("batch: %v; want ErrBusy", err)
	}
}

func TestRefusal(t *testing.T) {
	for _, tc := range []struct {
		err  error
		busy bool
	}{
		{&jetstream.APIError{Code: 503, ErrorCode: 10008}, true},
		{&jetstream.APIError{Code: 409, ErrorCode: errCodeDuplicateInProcess}, true},
		{&jetstream.APIError{Code: 503, ErrorCode: errCodeInsufficientResources}, false}, // ErrFull's
		{&jetstream.APIError{Code: 400, ErrorCode: 10054}, false},
		{context.DeadlineExceeded, false},
	} {
		if got := errors.Is(refusal(tc.err), ErrBusy); got != tc.busy {
			t.Errorf("%v: busy %v, want %v", tc.err, got, tc.busy)
		}
	}
}
