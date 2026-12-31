package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/rules"
)

const (
	// ackTimeout is how long a decision may wait for the answer of JetStream.
	// Without it, one whose answer is lost takes up a place for good.
	ackTimeout = 10 * time.Second
	// lostEvery is how often the service says how many decisions it didn't log.
	lostEvery = 10 * time.Second
)

// asyncPublisher does not wait for the JetStream ack, so the decision log
// never adds latency to a decision. The client holds a limited number of
// messages that wait for one. While NATS doesn't answer they fill up, and
// further decisions are left out of the log rather than held up.
type asyncPublisher struct {
	js jetstream.JetStream

	mu   sync.Mutex
	lost int       // decisions left out since said
	said time.Time // when the last warning was written
}

func newAsyncPublisher(nc *nats.Conn, ackTimeout time.Duration) (*asyncPublisher, error) {
	js, err := natsconn.JetStream(nc, jetstream.WithPublishAsyncTimeout(ackTimeout))
	if err != nil {
		return nil, err
	}
	return &asyncPublisher{js: js}, nil
}

func (p *asyncPublisher) Publish(_ context.Context, subject string, ev *event.Event) error {
	b, err := rules.MarshalEvent(ev)
	if err != nil {
		return err
	}
	// The stall wait is what the client waits for a place: by itself 200 ms, and it can't be 0.
	_, err = p.js.PublishAsync(subject, b, jetstream.WithMsgID(ev.ID), jetstream.WithStallWait(time.Nanosecond))
	left := errors.Is(err, jetstream.ErrTooManyStalledMsgs) || errors.Is(err, nats.ErrReconnectBufExceeded)
	p.count(left)
	if left {
		return nil
	}
	return err
}

// count counts the decisions that aren't in the log. An outage leaves out
// thousands of them, so it warns about many at a time, and about the last
// ones with a decision after the outage.
func (p *asyncPublisher) count(left bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if left {
		p.lost++
	}
	if p.lost == 0 || time.Since(p.said) < lostEvery {
		return
	}
	slog.Warn("decision log: NATS did not answer, so decisions were not logged", "decisions", p.lost)
	p.lost, p.said = 0, time.Now()
}
