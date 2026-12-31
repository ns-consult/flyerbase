package natsconn

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestAskAgain(t *testing.T) {
	refused := errors.New("refused")
	lost := fmt.Errorf("create: %w", context.DeadlineExceeded)
	for name, c := range map[string]struct {
		answers []error // the last one repeats
		want    error
		asked   int
	}{
		"answered":             {[]error{nil}, nil, 1},
		"two answers lost":     {[]error{lost, nats.ErrTimeout, nil}, nil, 3},
		"no":                   {[]error{refused}, refused, 1},
		"no after a lost one":  {[]error{lost, refused}, refused, 2},
		"never an answer":      {[]error{lost}, context.DeadlineExceeded, askTimes},
		"nobody there to hear": {[]error{nats.ErrNoResponders}, nats.ErrNoResponders, 1},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			err := AskAgain(t.Context(), "it", func(context.Context) error {
				asked++
				return c.answers[min(asked, len(c.answers))-1]
			})
			if !errors.Is(err, c.want) || asked != c.asked {
				t.Errorf("%v after %d, want %v after %d", err, asked, c.want, c.asked)
			}
		})
	}
	// Somebody who stops the service isn't kept waiting.
	ctx, cancel := context.WithCancel(t.Context())
	asked := 0
	if err := AskAgain(ctx, "it", func(context.Context) error { asked++; cancel(); return lost }); err == nil || asked != 1 {
		t.Errorf("%v after %d", err, asked)
	}
}

// lossy does what it is asked the first time and doesn't say so.
type lossy struct {
	jetstream.JetStream
	asked int
}

func (l *lossy) lose(err error) error {
	if l.asked++; l.asked == 1 && err == nil {
		return context.DeadlineExceeded
	}
	return err
}

func (l *lossy) CreateOrUpdateStream(ctx context.Context, c jetstream.StreamConfig) (jetstream.Stream, error) {
	s, err := l.JetStream.CreateOrUpdateStream(ctx, c)
	return s, l.lose(err)
}

func (l *lossy) CreateOrUpdateKeyValue(ctx context.Context, c jetstream.KeyValueConfig) (jetstream.KeyValue, error) {
	kv, err := l.JetStream.CreateOrUpdateKeyValue(ctx, c)
	return kv, l.lose(err)
}

func (l *lossy) CreateOrUpdateObjectStore(ctx context.Context, c jetstream.ObjectStoreConfig) (jetstream.ObjectStore, error) {
	o, err := l.JetStream.CreateOrUpdateObjectStore(ctx, c)
	return o, l.lose(err)
}

func TestWhatAServiceSetsUpOutlivesALostAnswer(t *testing.T) {
	_, js := testenv.NATS(t)
	for name, set := range map[string]func(jetstream.JetStream) error{
		"stream": func(js jetstream.JetStream) error {
			s, err := js.CreateOrUpdateStream(t.Context(), jetstream.StreamConfig{Name: "S", Subjects: []string{"s"}})
			if err == nil && s.CachedInfo().Config.Name != "S" {
				t.Error("another stream")
			}
			return err
		},
		"bucket": func(js jetstream.JetStream) error {
			kv, err := js.CreateOrUpdateKeyValue(t.Context(), jetstream.KeyValueConfig{Bucket: "B"})
			if err == nil && kv.Bucket() != "B" {
				t.Error("another bucket")
			}
			return err
		},
		"object store": func(js jetstream.JetStream) error {
			o, err := js.CreateOrUpdateObjectStore(t.Context(), jetstream.ObjectStoreConfig{Bucket: "O"})
			if err == nil {
				_, err = o.PutString(t.Context(), "a", "b")
			}
			return err
		},
	} {
		l := &lossy{JetStream: js}
		if err := set(asker{l}); err != nil || l.asked != 2 {
			t.Errorf("%s: %v after %d", name, err, l.asked)
		}
	}
}

// unheard is a consumer that the first servers asked haven't heard of.
type unheard struct {
	jetstream.Consumer
	times, asked int
}

// farAway makes such consumers.
type farAway struct {
	jetstream.JetStream
	times int
}

func (f farAway) OrderedConsumer(ctx context.Context, stream string, cfg jetstream.OrderedConsumerConfig) (jetstream.Consumer, error) {
	c, err := f.JetStream.OrderedConsumer(ctx, stream, cfg)
	return &unheard{Consumer: c, times: f.times}, err
}

func (u *unheard) Next(opts ...jetstream.FetchOpt) (jetstream.Msg, error) {
	if u.asked++; u.asked <= u.times {
		return nil, nats.ErrNoResponders
	}
	return u.Consumer.Next(opts...)
}

func TestAConsumerIsReadAsSoonAsItIsThere(t *testing.T) {
	_, js := testenv.NATS(t)
	if _, err := js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "S", Subjects: []string{"s"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := js.Publish(t.Context(), "s", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	for times, want := range map[int]error{0: nil, 2: nil, 100: nats.ErrNoResponders} {
		c, err := asker{farAway{js, times}}.OrderedConsumer(t.Context(), "S", jetstream.OrderedConsumerConfig{})
		if err != nil {
			t.Fatal(err)
		}
		m, err := c.Next()
		if !errors.Is(err, want) || err == nil && string(m.Data()) != "hello" {
			t.Errorf("not heard of %d times: %v", times, err)
		}
	}
	// Somebody who stops isn't kept waiting.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	u := &unheard{times: 100}
	if _, err := Next(ctx, u); !errors.Is(err, nats.ErrNoResponders) || u.asked != 1 {
		t.Errorf("%v after %d", err, u.asked)
	}
}
