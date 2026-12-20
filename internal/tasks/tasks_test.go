package tasks

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var origin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "enqueuer"}

func setup(t *testing.T) (Env, jetstream.Consumer) {
	t.Helper()
	_, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev"}
	if err := e.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, e.Stream(), nil) })
	c, err := js.CreateOrUpdateConsumer(context.Background(), e.Stream(), jetstream.ConsumerConfig{
		Durable: "q", FilterSubject: e.QueueSubject("emails"), AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	return e, c
}

func next(t *testing.T, c jetstream.Consumer, wait time.Duration) (*event.Event, bool) {
	t.Helper()
	b, err := c.Fetch(1, jetstream.FetchMaxWait(wait))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := <-b.Messages()
	if !ok {
		return nil, false
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data(), &ev); err != nil {
		t.Fatal(err)
	}
	_ = m.Ack()
	return &ev, true
}

func TestEnqueueDedupesAndDelays(t *testing.T) {
	e, c := setup(t)
	ctx := context.Background()
	got, err := e.Enqueue(ctx, "emails", Task{ID: "welcome-alice", Data: map[string]any{"to": "alice"}}, origin)
	if err != nil || got.ID != "welcome-alice" || got.Duplicate {
		t.Fatalf("enqueue %+v, %v", got, err)
	}
	if again, err := e.Enqueue(ctx, "emails", Task{ID: "welcome-alice", Data: map[string]any{"to": "alice"}}, origin); err != nil || !again.Duplicate {
		t.Fatalf("second enqueue %+v, %v", again, err)
	}
	ev, ok := next(t, c, 2*time.Second)
	if !ok || ev.ID != "welcome-alice" || ev.Type != event.TaskDispatched || ev.Subject != "tasks/emails" {
		t.Fatalf("task %+v", ev)
	}
	if _, ok := next(t, c, 300*time.Millisecond); ok {
		t.Fatal("a duplicate was delivered")
	}

	// A delayed task, also deduplicated, arrives once at its time.
	start := time.Now()
	later, err := e.Enqueue(ctx, "emails", Task{ID: "reminder", Delay: 1500 * time.Millisecond}, origin)
	if err != nil || later.At.IsZero() {
		t.Fatalf("delayed %+v, %v", later, err)
	}
	if dup, _ := e.Enqueue(ctx, "emails", Task{ID: "reminder", Delay: time.Second}, origin); !dup.Duplicate {
		t.Error("a delayed duplicate was accepted")
	}
	if _, ok := next(t, c, 500*time.Millisecond); ok {
		t.Fatal("the delayed task came early")
	}
	ev, ok = next(t, c, 5*time.Second)
	if !ok || ev.ID != "reminder" || time.Since(start) < time.Second {
		t.Fatalf("delayed task %+v after %s", ev, time.Since(start))
	}
	if _, ok := next(t, c, 1500*time.Millisecond); ok {
		t.Fatal("the delayed task arrived twice")
	}

	// Acked tasks leave the work queue.
	s, _ := e.JS.Stream(ctx, e.Stream())
	info, _ := s.Info(ctx)
	if info.State.Msgs != 0 {
		t.Errorf("%d messages left in the queue stream", info.State.Msgs)
	}
	if _, err := e.Enqueue(ctx, "Bad Queue", Task{}, origin); err == nil {
		t.Error("a bad queue name was accepted")
	}
}
