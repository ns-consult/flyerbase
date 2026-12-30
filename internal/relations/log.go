package relations

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Log writes and applies relationship events for one project environment.
type Log struct {
	JS      jetstream.JetStream
	Project string
	Env     string
	Source  string
}

// Stream is the stream that holds relationship events.
func (l *Log) Stream() string { return subject.EnvStream(l.Project, l.Env, "REL") }

// Ensure creates the relationship stream.
func (l *Log) Ensure(ctx context.Context, replicas int) error {
	_, err := l.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       l.Stream(),
		Subjects:   []string{subject.RelationshipFilter(l.Project, l.Env)},
		Storage:    jetstream.FileStorage,
		Replicas:   replicas,
		Duplicates: 2 * time.Minute,
	})
	return err
}

// Write appends a relationship change. by is who made it, for audit.
func (l *Log) Write(ctx context.Context, by event.Origin, add, remove []Tuple) (uint64, error) {
	if len(add)+len(remove) == 0 {
		return 0, nil
	}
	// One event per object keeps ordering per object; a mixed batch is
	// rare and the caller can split it.
	obj := firstObject(add, remove)
	for _, t := range append(append([]Tuple{}, add...), remove...) {
		if t.Object != obj {
			return 0, fmt.Errorf("relations: one write may only touch one object, got %s and %s", obj, t.Object)
		}
	}
	typ, id, ok := strings.Cut(obj, ":")
	if !ok {
		return 0, fmt.Errorf("relations: object %q is not type:id", obj)
	}
	by.Source = l.Source
	evType := event.RelationshipWritten
	if len(add) == 0 {
		evType = event.RelationshipDeleted
	}
	ev, err := event.New(evType, "relationships/"+obj, by, change{Add: add, Remove: remove})
	if err != nil {
		return 0, err
	}
	b, _ := json.Marshal(ev)
	ack, err := l.JS.Publish(ctx, subject.Relationship(l.Project, l.Env, typ, id), b, jetstream.WithMsgID(ev.ID))
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

type change struct {
	Add    []Tuple `json:"add,omitempty"`
	Remove []Tuple `json:"remove,omitempty"`
}

func firstObject(a, b []Tuple) string {
	if len(a) > 0 {
		return a[0].Object
	}
	return b[0].Object
}

// Applier copies relationship events into OpenFGA, in log order. Writes are
// idempotent, so redelivery and full replays are safe.
type Applier struct {
	Log     *Log
	Client  *Client
	Durable string
	// OnApplied is called with each applied stream sequence.
	OnApplied func(seq uint64)
}

// Run applies events until ctx is done.
func (a *Applier) Run(ctx context.Context) error {
	durable := a.Durable
	if durable == "" {
		durable = "openfga-applier"
	}
	cons, err := a.Log.JS.CreateOrUpdateConsumer(ctx, a.Log.Stream(), jetstream.ConsumerConfig{
		Durable: durable, AckPolicy: jetstream.AckExplicitPolicy, MaxAckPending: 1,
		DeliverPolicy: jetstream.DeliverAllPolicy, AckWait: 30 * time.Second,
	})
	if err != nil {
		return err
	}
	// MaxAckPending 1 keeps strict order: a grant and a later revoke of the
	// same tuple must apply in that order.
	for ctx.Err() == nil {
		batch, err := cons.Fetch(1, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			continue
		}
		for msg := range batch.Messages() {
			var ev event.Event
			var c change
			if err := json.Unmarshal(msg.Data(), &ev); err != nil || json.Unmarshal(ev.Data, &c) != nil {
				slog.ErrorContext(ctx, "relations: skipping malformed event", "subject", msg.Subject())
				_ = msg.Term()
				continue
			}
			if err := a.Client.Write(ctx, c.Add, c.Remove); err != nil {
				slog.WarnContext(ctx, "relations: apply failed, will retry", "err", err)
				_ = msg.NakWithDelay(time.Second)
				continue
			}
			_ = msg.Ack()
			if a.OnApplied != nil {
				if md, err := msg.Metadata(); err == nil {
					a.OnApplied(md.Sequence.Stream)
				}
			}
		}
	}
	return nil
}
