package natsconn

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// askTimes is how often AskAgain asks in all.
const askTimes = 5

// nextPause is how long Next waits before it asks a second time, and how much
// longer each time after that.
const nextPause = 200 * time.Millisecond

// AskAgain calls ask, and calls it again if no answer came. A cluster that has
// only just elected its leader can do what it was asked and lose the answer. So
// ask must be safe to repeat, such as creating a stream that may be there. What
// says no is not asked again.
func AskAgain(ctx context.Context, what string, ask func(context.Context) error) error {
	for n := 1; ; n++ {
		err := ask(ctx)
		unanswered := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout)
		if !unanswered || ctx.Err() != nil || n == askTimes {
			return err
		}
		slog.WarnContext(ctx, "NATS didn't answer, asking again", "what", what, "attempt", n)
	}
}

// JetStream is jetstream.New for a service: what it sets up when it starts, its
// streams and buckets, is asked for again if no answer came, and its ordered
// consumers can be read as soon as they are there.
func JetStream(nc *nats.Conn, opts ...jetstream.JetStreamOpt) (jetstream.JetStream, error) {
	js, err := jetstream.New(nc, opts...)
	if err != nil {
		return nil, err
	}
	return asker{js}, nil
}

type asker struct{ jetstream.JetStream }

func (a asker) CreateOrUpdateStream(ctx context.Context, cfg jetstream.StreamConfig) (s jetstream.Stream, err error) {
	err = AskAgain(ctx, "create the stream "+cfg.Name, func(ctx context.Context) error {
		s, err = a.JetStream.CreateOrUpdateStream(ctx, cfg)
		return err
	})
	return s, err
}

func (a asker) CreateOrUpdateKeyValue(ctx context.Context, cfg jetstream.KeyValueConfig) (kv jetstream.KeyValue, err error) {
	err = AskAgain(ctx, "create the bucket "+cfg.Bucket, func(ctx context.Context) error {
		kv, err = a.JetStream.CreateOrUpdateKeyValue(ctx, cfg)
		return err
	})
	return kv, err
}

func (a asker) CreateOrUpdateObjectStore(ctx context.Context, cfg jetstream.ObjectStoreConfig) (o jetstream.ObjectStore, err error) {
	err = AskAgain(ctx, "create the object store "+cfg.Bucket, func(ctx context.Context) error {
		o, err = a.JetStream.CreateOrUpdateObjectStore(ctx, cfg)
		return err
	})
	return o, err
}

func (a asker) OrderedConsumer(ctx context.Context, stream string, cfg jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	c, err := a.JetStream.OrderedConsumer(ctx, stream, cfg)
	if err != nil {
		return nil, err
	}
	return patient{c}, nil
}

type patient struct{ jetstream.Consumer }

func (p patient) Next(opts ...jetstream.FetchOpt) (jetstream.Msg, error) {
	return Next(context.Background(), p.Consumer, opts...)
}

// Next is c.Next for a consumer that was just made. In a cluster, the first
// pull can reach a server that hasn't heard of the new consumer yet, which then
// says that there are no responders. It hears within moments.
func Next(ctx context.Context, c jetstream.Consumer, opts ...jetstream.FetchOpt) (jetstream.Msg, error) {
	for n := 1; ; n++ {
		m, err := c.Next(opts...)
		if !errors.Is(err, nats.ErrNoResponders) || n > askTimes {
			return m, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(time.Duration(n) * nextPause):
		}
	}
}
