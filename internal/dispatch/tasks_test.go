package dispatch

import (
	"context"
	"fmt"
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
