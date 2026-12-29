// Package tasks is task queues for one project env (issue #140), the
// counterpart of Cloud Tasks and Firebase's onTaskDispatched. All queues
// share one work-queue stream, one subject per queue; a dispatcher trigger
// on a queue's subject delivers its tasks to a function with the trigger's
// retries, backoff, concurrency, rate limit and dead letters, and an acked
// task leaves the stream. A delayed task waits as a one-shot JetStream
// message schedule that publishes it to the queue when it is due.
package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// DedupeWindow is how long a task's ID stays taken after the task finished.
const DedupeWindow = 10 * time.Minute

var queuePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)

// ValidQueue checks a queue name.
func ValidQueue(q string) error {
	if !queuePattern.MatchString(q) || len(q) > 100 {
		return fmt.Errorf("queue name %q: use lower case letters, digits, - and _", q)
	}
	return nil
}

// Env is one project env's queues.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int

	dedupe time.Duration // for tests, in place of DedupeWindow
}

func (e Env) prefix() string { return fmt.Sprintf("%s.%s.%s.task", subject.Root, e.Project, e.Env) }

// Stream is the stream name.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "TASKS") }

// QueueSubject is where a queue's tasks wait; a trigger filters on it.
func (e Env) QueueSubject(queue string) string { return e.prefix() + ".q." + queue }

// StreamConfig is a work-queue stream: a task leaves it once acked.
func (e Env) StreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:              e.Stream(),
		Subjects:          []string{e.prefix() + ".>"},
		Retention:         jetstream.WorkQueuePolicy,
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		AllowMsgSchedules: true,
		Duplicates:        e.window(),
	}
}

// Ensure creates or updates the streams.
func (e Env) Ensure(ctx context.Context) error {
	if _, err := e.JS.CreateOrUpdateStream(ctx, e.IDStreamConfig()); err != nil {
		return err
	}
	_, err := e.JS.CreateOrUpdateStream(ctx, e.StreamConfig())
	return err
}

// Task is one task to enqueue.
type Task struct {
	// Data is the task's payload, the event's data.
	Data any
	// ID, if set, is taken in its queue for as long as the task is waiting,
	// planned or in progress, and for DedupeWindow after it finished, was
	// dead-lettered or was deleted: a second task with it is dropped. It is
	// also the event id.
	ID string
	// At or Delay postpones delivery. Times are rounded up to the second.
	At    time.Time
	Delay time.Duration
}

// Enqueued is what Enqueue did.
type Enqueued struct {
	ID string `json:"id"`
	// Duplicate is whether the ID was taken, so that nothing was added.
	Duplicate bool `json:"duplicate,omitempty"`
	// Pending is, for a duplicate, whether the task that has the ID is still
	// waiting, planned or in progress. If not, it finished.
	Pending bool `json:"pending,omitempty"`
	// At is when the task was planned for, and for a duplicate when the
	// pending one was.
	At time.Time `json:"at,omitzero"`
}

var errNoQueue = errors.New("tasks: queue is required")

// Enqueue adds a task to queue as a task.v1.dispatched event from o.
func (e Env) Enqueue(ctx context.Context, queue string, t Task, o event.Origin) (Enqueued, error) {
	if queue == "" {
		return Enqueued{}, errNoQueue
	}
	if err := ValidQueue(queue); err != nil {
		return Enqueued{}, err
	}
	ev, err := event.New(event.TaskDispatched, "tasks/"+queue, o, t.Data)
	if err != nil {
		return Enqueued{}, err
	}
	if t.ID != "" {
		ev.ID, ev.CorrelationID = t.ID, t.ID
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return Enqueued{}, err
	}
	at := t.At
	if at.IsZero() && t.Delay > 0 {
		at = time.Now().Add(t.Delay)
	}
	m := nats.NewMsg(e.QueueSubject(queue))
	m.Data = body
	m.Header.Set(nats.MsgIdHdr, queue+"/"+ev.ID) // ids are per queue
	out := Enqueued{ID: ev.ID}
	if !at.IsZero() && at.After(time.Now()) {
		at = at.UTC().Truncate(time.Second).Add(time.Second) // schedules have second precision
		m.Subject = e.prefix() + ".delay." + queue + "." + subject.Escape(ev.ID)
		m.Header.Set("Nats-Schedule", "@at "+at.Format(time.RFC3339))
		m.Header.Set("Nats-Schedule-Target", e.QueueSubject(queue))
		out.At = at
	}
	if t.ID != "" {
		return e.enqueueOnce(ctx, queue, ev.ID, m, out.At)
	}
	if _, err := e.JS.PublishMsg(ctx, m); err != nil {
		return Enqueued{}, err
	}
	return out, nil
}
