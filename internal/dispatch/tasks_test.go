package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

func TestQueueTriggerDeliversWithRetriesAndRateLimit(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	env := tasks.Env{JS: f.js, Project: "demo", Env: "dev"}
	if err := env.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// Tasks enqueued before the trigger exists still get delivered.
	for i := range 5 {
		if _, err := env.Enqueue(ctx, "thumbs", tasks.Task{ID: fmt.Sprintf("t%d", i)},
			event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	fn := newFn(t, 500) // the first attempt fails and is retried
	ts, err := WithQueues(env, []Trigger{{Name: "fn-thumbs", URL: fn.srv.URL, Queue: "thumbs", RateLimit: 4,
		Backoff: []time.Duration{20 * time.Millisecond}}})
	if err != nil {
		t.Fatal(err)
	}
	if ts[0].Stream != env.Stream() || ts[0].Filter != env.QueueSubject("thumbs") {
		t.Fatalf("trigger %+v", ts[0])
	}
	start := time.Now()
	if err := f.d.Apply(ctx, ts); err != nil {
		t.Fatal(err)
	}
	eventually := func(n int) {
		deadline := time.Now().Add(10 * time.Second)
		for len(fn.got()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("got %d deliveries, want %d", len(fn.got()), n)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	eventually(6) // five tasks, one of them twice
	// Four a second with a burst of four: six deliveries take over 0.4 s.
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Errorf("six deliveries in %s at 4/s", d)
	}
	ids := map[string]int{}
	for _, r := range fn.got() {
		if r.h.Get("Ce-Type") != event.TaskDispatched {
			t.Errorf("type %q", r.h.Get("Ce-Type"))
		}
		ids[r.h.Get("Ce-Id")]++
	}
	if len(ids) != 5 {
		t.Errorf("ids %v", ids)
	}
	if _, err := WithQueues(env, []Trigger{{Name: "x", Queue: "Bad.Queue"}}); err == nil {
		t.Error("a bad queue name was accepted")
	}
}

// A task's id stays taken when its function took it and when it failed for good, and the queue
// says that it isn't pending any more.
func TestQueueTriggerKeepsIDsOfFinishedTasks(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	env := tasks.Env{JS: f.js, Project: "demo", Env: "dev"}
	if err := env.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	f.d.Tasks = env
	o := event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"}
	add := func(queue string) tasks.Enqueued {
		t.Helper()
		got, err := env.Enqueue(ctx, queue, tasks.Task{ID: "x"}, o)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	fns := map[string]*fn{"good": newFn(t), "refused": newFn(t, 400), "broken": newFn(t, 500, 500, 500)}
	var all []Trigger
	for queue, fn := range fns {
		add(queue)
		if got := add(queue); !got.Duplicate || !got.Pending {
			t.Fatalf("%s, while it waits: %+v", queue, got)
		}
		all = append(all, Trigger{Name: "fn-" + queue, URL: fn.srv.URL, Queue: queue, MaxDeliver: 2, Backoff: []time.Duration{20 * time.Millisecond}})
	}
	ts, err := WithQueues(env, all)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.d.Apply(ctx, ts); err != nil {
		t.Fatal(err)
	}
	for queue, fn := range fns {
		deadline := time.Now().Add(10 * time.Second)
		for got := add(queue); !got.Duplicate || got.Pending; got = add(queue) {
			if !got.Duplicate || time.Now().After(deadline) {
				t.Fatalf("%s: %+v", queue, got)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// Not only because the stream still remembers when it was added.
		ids, err := f.js.Stream(ctx, env.IDStream())
		if err != nil {
			t.Fatal(err)
		}
		if m, err := ids.GetLastMsgForSubject(ctx, "fb.demo.dev.taskid."+queue+".x"); err != nil ||
			!strings.Contains(string(m.Data), `"finished":true`) || m.Header.Get("Nats-TTL") != tasks.DedupeWindow.String() {
			t.Errorf("%s: the id isn't held after the task: %+v, %v", queue, m, err)
		}
		want := map[string]int{"good": 1, "refused": 1, "broken": 2}[queue]
		if n := len(fn.got()); n != want {
			t.Errorf("%s: %d deliveries, want %d", queue, n, want)
		}
	}
}
