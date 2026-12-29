package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const testWindow = time.Second

// short is an environment whose ids are held for testWindow, with a function that has 5 attempts.
func short(t *testing.T) (Env, jetstream.Consumer) {
	t.Helper()
	_, js := testenv.NATS(t)
	e := Env{JS: js, Project: "demo", Env: "dev", dedupe: testWindow}
	if err := e.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, err := js.CreateOrUpdateConsumer(t.Context(), e.Stream(), jetstream.ConsumerConfig{
		Durable: "q", FilterSubject: e.QueueSubject("emails"), AckPolicy: jetstream.AckExplicitPolicy, MaxDeliver: 5})
	if err != nil {
		t.Fatal(err)
	}
	return e, c
}

func put(t *testing.T, e Env, id string, data any, delay time.Duration) Enqueued {
	t.Helper()
	out, err := e.Enqueue(t.Context(), "emails", Task{ID: id, Data: data, Delay: delay}, origin)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// get is the next delivery, with what the function would get.
func get(t *testing.T, c jetstream.Consumer, wait time.Duration) (jetstream.Msg, string) {
	t.Helper()
	b, err := c.Fetch(1, jetstream.FetchMaxWait(wait))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := <-b.Messages()
	if !ok {
		return nil, ""
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data(), &ev); err != nil {
		t.Fatal(err)
	}
	return m, string(ev.Data)
}

// finish does what the dispatcher does with a task that is done.
func finish(t *testing.T, e Env, m jetstream.Msg) {
	t.Helper()
	if err := e.Finish(t.Context(), "emails", m.Headers(), m.Data()); err != nil {
		t.Fatal(err)
	}
	if err := m.DoubleAck(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func taken(t *testing.T, got Enqueued, pending bool, at time.Time) {
	t.Helper()
	if !got.Duplicate || got.Pending != pending || !got.At.Equal(at) {
		t.Fatalf("a repeat answers %+v, want a duplicate, pending %t, at %s", got, pending, at)
	}
}

const past = testWindow + 300*time.Millisecond // the tasks stream forgets ids meanwhile

func TestIDIsTakenWhileTaskWaitsAndRuns(t *testing.T) {
	e, c := short(t)
	for i := range 3 {
		put(t, e, fmt.Sprintf("before-%d", i), i, 0)
	}
	if got := put(t, e, "a/b c", "first", 0); got.Duplicate || got.Pending || !got.At.IsZero() {
		t.Fatalf("the first answers %+v", got)
	}
	time.Sleep(past)
	taken(t, put(t, e, "a/b c", "second", time.Hour), true, time.Time{})
	for range 3 {
		m, _ := get(t, c, time.Second)
		finish(t, e, m)
	}
	// In progress, and between two attempts.
	m, data := get(t, c, time.Second)
	if data != `"first"` {
		t.Fatalf("the function gets %s", data)
	}
	taken(t, put(t, e, "a/b c", "third", 0), true, time.Time{})
	if err := m.NakWithDelay(past); err != nil {
		t.Fatal(err)
	}
	time.Sleep(past / 2)
	taken(t, put(t, e, "a/b c", "fourth", 0), true, time.Time{})
	if m, data = get(t, c, 3*time.Second); data != `"first"` {
		t.Fatalf("the function gets %s", data)
	}
	finish(t, e, m)
	taken(t, put(t, e, "a/b c", "fifth", 0), false, time.Time{})
	if _, data := get(t, c, 200*time.Millisecond); data != "" {
		t.Fatalf("the function gets %s too", data)
	}
	// Free again, some time after it finished.
	time.Sleep(2 * testWindow)
	if got := put(t, e, "a/b c", "sixth", 0); got.Duplicate {
		t.Fatalf("after the hold, %+v", got)
	}
	if _, data := get(t, c, time.Second); data != `"sixth"` {
		t.Fatalf("the function gets %s", data)
	}
	// A late word about the first task doesn't finish the new one.
	if err := e.Finish(t.Context(), "emails", m.Headers(), m.Data()); err != nil {
		t.Fatal(err)
	}
	taken(t, put(t, e, "a/b c", "seventh", 0), true, time.Time{})
}

func TestIDIsTakenWhileTaskIsPlanned(t *testing.T) {
	e, c := short(t)
	first := put(t, e, "later", "first", 2500*time.Millisecond)
	time.Sleep(past)
	taken(t, put(t, e, "later", "second", 0), true, first.At)
	taken(t, put(t, e, "later", "second", time.Hour), true, first.At)
	// It comes due, and stays behind others that nobody takes.
	time.Sleep(time.Until(first.At) + 500*time.Millisecond)
	put(t, e, "other", 1, 0)
	taken(t, put(t, e, "later", "third", 0), true, first.At)
	taken(t, put(t, e, "later", "third", 0), true, first.At)
	m, data := get(t, c, time.Second)
	if data != `"first"` {
		t.Fatalf("the function gets %s", data)
	}
	finish(t, e, m)
	taken(t, put(t, e, "later", "fourth", 0), false, time.Time{})
	m, data = get(t, c, time.Second)
	if data != "1" {
		t.Fatalf("the function gets %s", data)
	}
	finish(t, e, m)
	if _, data := get(t, c, 300*time.Millisecond); data != "" {
		t.Fatalf("the function gets %s too", data)
	}
}

// The search looks everywhere before it says that a task is gone.
func TestIDIsFoundWithoutAHint(t *testing.T) {
	e, _ := short(t)
	for i := range 40 {
		put(t, e, fmt.Sprintf("t%d", i), i, 0)
	}
	time.Sleep(past)
	for _, id := range []string{"t0", "t17", "t39"} {
		k, err := e.readMark(t.Context(), "emails", id)
		if err != nil || k == nil {
			t.Fatal(k, err)
		}
		k.Seq, k.Due = 0, time.Now().Add(time.Hour)
		if err := e.writeMark(t.Context(), "emails", id, k); err != nil {
			t.Fatal(err)
		}
		taken(t, put(t, e, id, "again", 0), true, time.Time{})
		if k, err = e.readMark(t.Context(), "emails", id); err != nil || k.Seq == 0 {
			t.Errorf("what was found isn't kept: %+v, %v", k, err)
		}
	}
}

// Whoever took an id may die before the task is there, and a task may be lost.
func TestIDOfAMissingTaskIsFree(t *testing.T) {
	e, c := short(t)
	for _, age := range []time.Duration{0, time.Hour} {
		id := "missing-" + age.String()
		k := &mark{Key: "k", Claimed: time.Now().Add(-age), Due: time.Now().Add(-age)}
		if err := e.writeMark(t.Context(), "emails", id, k); err != nil {
			t.Fatal(err)
		}
		if got := put(t, e, id, id, 0); got.Duplicate {
			t.Errorf("%s: %+v", id, got)
		}
		taken(t, put(t, e, id, "again", 0), true, time.Time{})
		m, data := get(t, c, time.Second)
		if data != `"`+id+`"` {
			t.Fatalf("the function gets %s", data)
		}
		finish(t, e, m)
		taken(t, put(t, e, id, "again", 0), false, time.Time{})
	}
	put(t, e, "lost", 1, 0)
	m, _ := get(t, c, time.Second)
	_ = m.DoubleAck(t.Context()) // nobody says that it finished
	time.Sleep(past)
	if got := put(t, e, "lost", 2, 0); got.Duplicate {
		t.Errorf("a lost task's id: %+v", got)
	}
}

func TestIDIsTakenAfterDelete(t *testing.T) {
	e, c := short(t)
	put(t, e, "waits", 1, 0)
	put(t, e, "planned", 1, time.Hour)
	time.Sleep(past)
	look, err := e.Look(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"waits", "planned"} {
		if _, gone, err := look.Delete(t.Context(), "emails", id); err != nil || len(gone) != 1 {
			t.Fatal(gone, err)
		}
		taken(t, put(t, e, id, 2, 0), false, time.Time{})
	}
	time.Sleep(2 * testWindow)
	for _, id := range []string{"waits", "planned"} {
		if got := put(t, e, id, 3, 0); got.Duplicate {
			t.Errorf("%s, after the hold: %+v", id, got)
		}
		if _, data := get(t, c, time.Second); data != "3" {
			t.Errorf("the function gets %s", data)
		}
	}
}

// Of many at once, one adds the task, while the function takes tasks and finishes them.
func TestIDAtOnce(t *testing.T) {
	e, c := short(t)
	ctx, stop := context.WithCancel(t.Context())
	var delivered atomic.Int64
	var fn sync.WaitGroup
	fn.Go(func() {
		for ctx.Err() == nil {
			b, err := c.Fetch(10, jetstream.FetchMaxWait(100*time.Millisecond))
			if err != nil {
				return
			}
			for m := range b.Messages() {
				delivered.Add(1)
				if err := e.Finish(context.WithoutCancel(ctx), "emails", m.Headers(), m.Data()); err != nil {
					t.Error(err)
				}
				_ = m.Ack()
			}
		}
	})
	const ids = 8
	for i := range ids {
		var added atomic.Int64
		var wg sync.WaitGroup
		for n := range 12 {
			wg.Go(func() {
				got, err := e.Enqueue(ctx, "emails", Task{ID: fmt.Sprintf("id%d", i), Data: n, Delay: time.Duration(n%2) * time.Second}, origin)
				if err != nil {
					t.Error(err)
				}
				if !got.Duplicate {
					added.Add(1)
				}
			})
		}
		wg.Wait()
		if added.Load() != 1 {
			t.Errorf("%d of them added the task", added.Load())
		}
	}
	time.Sleep(2500 * time.Millisecond)
	stop()
	fn.Wait()
	if delivered.Load() != ids {
		t.Errorf("%d deliveries, want %d", delivered.Load(), ids)
	}
}
