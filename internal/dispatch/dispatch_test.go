package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "demo", Env: "dev", Database: "default"}

// fn is a function under test: it records requests and answers with the
// status codes in plan, then 200.
type fn struct {
	mu   sync.Mutex
	reqs []recorded
	plan []int
	srv  *httptest.Server
}

type recorded struct {
	h    http.Header
	body string
}

func newFn(t *testing.T, plan ...int) *fn {
	f := &fn{plan: plan}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Header.Clone(), string(b)})
		status := 200
		if len(f.plan) > 0 {
			status, f.plan = f.plan[0], f.plan[1:]
		}
		f.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fn) got() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs...)
}

type fixture struct {
	js  jetstream.JetStream
	log *commitlog.Log
	d   *Dispatcher
}

func setup(t *testing.T) fixture {
	t.Helper()
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateOrUpdateStream(ctx, DeadLetterConfig("FB_DEMO_DEV_DLQ", "fb.demo.dev.dlq", 1)); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{JS: js, DeadLetterStream: "FB_DEMO_DEV_DLQ", DeadLetterPrefix: "fb.demo.dev.dlq"}
	t.Cleanup(d.Stop)
	return fixture{js: js, log: l, d: d}
}

func (f fixture) trigger(t *testing.T, name, pattern, url string, mod func(*Trigger)) Trigger {
	t.Helper()
	filter, err := scope.DocumentPattern(pattern)
	if err != nil {
		t.Fatal(err)
	}
	tr := Trigger{Name: name, Stream: scope.Stream(), Filter: filter, URL: url,
		Backoff: []time.Duration{20 * time.Millisecond}, Timeout: 2 * time.Second}
	if mod != nil {
		mod(&tr)
	}
	return tr
}

func (f fixture) write(t *testing.T, path string, hops int, data map[string]any) *event.Event {
	t.Helper()
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{
		Source: "//test", AuthType: event.AuthUser, AuthID: "alice",
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	}, event.DocumentData{New: data})
	if err != nil {
		t.Fatal(err)
	}
	if hops > 0 {
		ev.Hops, ev.CausationID = hops, event.NewID()
	}
	if _, err := f.log.Append(context.Background(), path, commitlog.Any, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f fixture) deadLetters(t *testing.T, trigger string) []*jetstream.RawStreamMsg {
	t.Helper()
	s, err := f.js.Stream(context.Background(), "FB_DEMO_DEV_DLQ")
	if err != nil {
		t.Fatal(err)
	}
	var out []*jetstream.RawStreamMsg
	info, _ := s.Info(context.Background())
	for seq := uint64(1); seq <= info.State.LastSeq; seq++ {
		m, err := s.GetMsg(context.Background(), seq)
		if err == nil && m.Subject == "fb.demo.dev.dlq."+trigger {
			out = append(out, m)
		}
	}
	return out
}

func TestDeliversBinaryCloudEvent(t *testing.T) {
	f := setup(t)
	fn := newFn(t)
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", fn.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	ev := f.write(t, "posts/p1", 2, map[string]any{"title": "Jazz night"})
	f.write(t, "posts/p1/comments/c1", 0, map[string]any{"text": "not for this trigger"})
	eventually(t, "delivery", func() bool { return len(fn.got()) == 1 })

	r := fn.got()[0]
	for k, want := range map[string]string{
		"Ce-Id": ev.ID, "Ce-Type": event.DocumentCreated, "Ce-Specversion": "1.0", "Ce-Subject": "documents/posts/p1",
		"Ce-Authtype": "user", "Ce-Authid": "alice", "Ce-Hops": "2", "Ce-Correlationid": ev.ID,
		"Content-Type": "application/json", "Flyerbase-Delivery-Attempt": "1", "Flyerbase-Trigger": "on-post",
	} {
		if got := r.h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if r.h.Get("Ce-Data") != "" || r.h.Get("Ce-Datacontenttype") != "" {
		t.Error("data must be the body, not a header")
	}
	if tp := r.h.Get("Traceparent"); len(tp) != 55 || tp[3:35] != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("traceparent %q does not continue the writer's trace", tp)
	}
	var body event.DocumentData
	if err := json.Unmarshal([]byte(r.body), &body); err != nil || body.New["title"] != "Jazz night" {
		t.Errorf("body %s", r.body)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(fn.got()); n != 1 {
		t.Fatalf("%d deliveries, want 1 (subcollection filtered by NATS)", n)
	}
}

func TestRetriesThenDelivers(t *testing.T) {
	f := setup(t)
	fn := newFn(t, 503, 429)
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "flaky", "posts/{id}", fn.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.write(t, "posts/p1", 0, map[string]any{})
	eventually(t, "third attempt", func() bool { return len(fn.got()) == 3 })
	if a := fn.got()[2].h.Get("Flyerbase-Delivery-Attempt"); a != "3" {
		t.Fatalf("attempt header %q", a)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(fn.got()); n != 3 {
		t.Fatalf("%d deliveries after success", n)
	}
	if dl := f.deadLetters(t, "flaky"); len(dl) != 0 {
		t.Fatalf("%d dead letters", len(dl))
	}
}

func TestDeadLetters(t *testing.T) {
	f := setup(t)
	rejecting := newFn(t, 400)
	failing := newFn(t, 500, 500, 500, 500)
	deep := newFn(t)
	err := f.d.Apply(context.Background(), []Trigger{
		f.trigger(t, "rejects", "posts/{id}", rejecting.srv.URL, nil),
		f.trigger(t, "fails", "posts/{id}", failing.srv.URL, func(tr *Trigger) { tr.MaxDeliver = 3 }),
		f.trigger(t, "deep", "orders/{id}", deep.srv.URL, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "posts/p1", 0, map[string]any{})
	f.write(t, "orders/o1", event.MaxHops, map[string]any{})

	check := func(trigger, reason, status, attempts string) {
		t.Helper()
		eventually(t, trigger+" dead letter", func() bool { return len(f.deadLetters(t, trigger)) == 1 })
		h := f.deadLetters(t, trigger)[0].Header
		if h.Get("Flyerbase-Reason") != reason || h.Get("Flyerbase-Status") != status || h.Get("Flyerbase-Attempts") != attempts ||
			h.Get("Flyerbase-Source-Stream") != scope.Stream() || h.Get("Flyerbase-Source-Sequence") == "" {
			t.Errorf("%s: headers %v", trigger, h)
		}
	}
	check("rejects", "rejected", "400", "1")
	check("fails", "retries-exhausted", "500", "3")
	check("deep", "too-many-hops", "0", "1")
	if n := len(rejecting.got()); n != 1 {
		t.Errorf("rejected event delivered %d times, want 1", n)
	}
	if n := len(failing.got()); n != 3 {
		t.Errorf("failing function called %d times, want 3", n)
	}
	if n := len(deep.got()); n != 0 {
		t.Errorf("too-deep event delivered %d times", n)
	}
}

func TestApplyUpdatesAndRemoves(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	a, b := newFn(t), newFn(t)
	if err := f.d.Apply(ctx, []Trigger{f.trigger(t, "moving", "posts/{id}", a.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.write(t, "posts/p1", 0, map[string]any{})
	eventually(t, "first target", func() bool { return len(a.got()) == 1 })

	// Same trigger, new URL: the consumer keeps its position.
	if err := f.d.Apply(ctx, []Trigger{f.trigger(t, "moving", "posts/{id}", b.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.write(t, "posts/p2", 0, map[string]any{})
	eventually(t, "second target", func() bool { return len(b.got()) == 1 })
	if len(a.got()) != 1 {
		t.Fatal("old target still receiving")
	}

	if err := f.d.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.js.Consumer(ctx, scope.Stream(), "moving"); err == nil {
		t.Fatal("consumer of a removed trigger still exists")
	}
	if err := f.d.Apply(ctx, []Trigger{{Name: "bad name", Stream: "x", Filter: "y", URL: "http://z"}}); err == nil {
		t.Fatal("invalid trigger accepted")
	}
}

func TestOrdered(t *testing.T) {
	f := setup(t)
	fn := newFn(t, 503) // first event fails once; order must still hold
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "ordered", "posts/{id}", fn.srv.URL, func(tr *Trigger) { tr.Ordered = true })}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range []string{"posts/a", "posts/b", "posts/c"} {
		ids = append(ids, f.write(t, p, 0, map[string]any{}).ID)
	}
	eventually(t, "all delivered", func() bool { return len(fn.got()) == 4 })
	var seen []string
	for _, r := range fn.got() {
		seen = append(seen, r.h.Get("Ce-Id"))
	}
	want := []string{ids[0], ids[0], ids[1], ids[2]}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("order %v, want %v", seen, want)
		}
	}
}
