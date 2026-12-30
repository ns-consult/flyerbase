package dispatch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A delivery that takes longer than the timeout is tried again, and the
// failure says that time ran out. One that only gets no answer doesn't.
func TestTimedOutDeliveries(t *testing.T) {
	f := setup(t)
	var calls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	few := func(tr *Trigger) { tr.MaxDeliver, tr.Timeout = 2, 150*time.Millisecond }
	ctx := context.Background()
	if err := f.d.Apply(ctx, []Trigger{f.trigger(t, "slow", "posts/{id}", slow.URL, few), f.trigger(t, "gone", "posts/{id}", gone.URL, few)}); err != nil {
		t.Fatal(err)
	}
	f.write(t, "posts/p1", 0, map[string]any{"title": "Jazz night"})

	list := Failures{JS: f.js, Stream: f.d.DeadLetterStream, Prefix: f.d.DeadLetterPrefix}
	failed := func(trigger string) Failure {
		t.Helper()
		var got []Failure
		eventually(t, "failure of "+trigger, func() bool {
			var err error
			if got, err = list.List(ctx, trigger); err != nil {
				t.Fatal(err)
			}
			return len(got) == 1 && got[0].Resent.IsZero()
		})
		return got[0]
	}
	want := func(x Failure, timeout time.Duration) {
		t.Helper()
		if x.Reason != ReasonRetriesExhausted || x.Status != 0 || x.Attempts != 2 || x.Timeout != timeout {
			t.Errorf("%s: %+v, want 2 attempts, no status and the timeout %s", x.Trigger, x, timeout)
		}
	}
	x := failed("slow")
	want(x, 150*time.Millisecond)
	want(failed("gone"), 0)
	if n := calls.Load(); n != 2 {
		t.Errorf("%d calls, want 2", n)
	}

	// The same when it is sent again.
	if errs, err := list.Resend(ctx, "slow", []Failure{x}); err != nil || errs[0] != nil {
		t.Fatal(err, errs)
	}
	eventually(t, "second round", func() bool { return calls.Load() == 4 })
	want(failed("slow"), 150*time.Millisecond)
}
