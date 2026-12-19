package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
)

func TestScheduledTriggerDelivers(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	env := schedule.Env{JS: f.js, Project: "demo", Env: "dev"}
	if err := env.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	fn := newFn(t)
	ts, specs := WithSchedules(env, []Trigger{{Name: "fn-tick", URL: fn.srv.URL, Schedule: &schedule.Spec{Every: "1s"}}})
	if len(specs) != 1 || specs[0].Name != "fn-tick" || ts[0].Stream != env.Stream() || ts[0].Filter != env.FiredSubject("fn-tick") {
		t.Fatalf("trigger %+v, specs %+v", ts[0], specs)
	}
	if err := f.d.Apply(ctx, ts); err != nil {
		t.Fatal(err)
	}
	if err := env.Apply(ctx, specs); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for len(fn.got()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("got %d deliveries, want 2", len(fn.got()))
		}
		time.Sleep(50 * time.Millisecond)
	}
	got := fn.got()
	for _, r := range got[:2] {
		if r.h.Get("Ce-Type") != event.ScheduleFired || r.h.Get("Ce-Subject") != "schedules/fn-tick" {
			t.Errorf("headers %v", r.h)
		}
	}
	if a, b := got[0].h.Get("Ce-Id"), got[1].h.Get("Ce-Id"); a == b || a == "" {
		t.Errorf("ids %q and %q", a, b)
	}
}
