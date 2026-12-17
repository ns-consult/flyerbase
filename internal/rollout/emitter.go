package rollout

import (
	"context"
	"encoding/json"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// StreamEmitter publishes rollout events to JetStream, on Subject(rollout id).
type StreamEmitter struct {
	JS      jetstream.JetStream
	Subject func(rolloutID string) string
}

// Emit implements Emitter.
func (s StreamEmitter) Emit(ctx context.Context, ev *event.Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = s.JS.Publish(ctx, s.Subject(ev.Subject), b, jetstream.WithMsgID(ev.ID))
	return err
}
