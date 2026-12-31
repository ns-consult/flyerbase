package diagnose

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const (
	admin  = `{"sub":"ana","roles":["admin"]}`
	secret = "4111-card-number"
	writer = "writer-uid-77"
)

type fixture struct {
	env     Env
	logs    *commitlog.Sharded
	applied atomic.Uint64
	h       http.Handler
	lines   *lines
}

// lines is what the service logged.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.b.Reset()
	return l.b.String()
}

func setup(t *testing.T, shards int) *fixture {
	t.Helper()
	_, js := testenv.NATS(t)
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	logs, err := commitlog.NewSharded(js, scope, shards, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	dlq := subject.EnvStream("demo", "dev", "DLQ")
	if _, err := js.CreateOrUpdateStream(t.Context(), dispatch.DeadLetterConfig(dlq, "fb.demo.dev.dlq", 1)); err != nil {
		t.Fatal(err)
	}
	f := &fixture{logs: logs, lines: &lines{}}
	f.applied.Store(1 << 40)
	f.env = Env{JS: js, Scope: scope, Shards: shards, Applied: func(context.Context, int) (uint64, error) { return f.applied.Load(), nil }}
	mux := http.NewServeMux()
	(&API{Env: f.env, Auth: caller.Authenticator{TrustPayloadHeader: true}}).Register(mux)
	f.h = mux
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(f.lines, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return f
}

// trigger is a function that listens.
func (f *fixture) trigger(t *testing.T, name, pattern string, answer http.HandlerFunc) dispatch.Trigger {
	t.Helper()
	srv := httptest.NewServer(answer)
	t.Cleanup(srv.Close)
	filter, err := f.env.Scope.DocumentPattern(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return dispatch.Trigger{Name: name, Stream: f.env.Scope.Stream(), Filter: filter, URL: srv.URL, StartAt: time.Now().Add(-time.Minute),
		Backoff: []time.Duration{20 * time.Millisecond}, Timeout: 300 * time.Millisecond}
}

func (f *fixture) listen(t *testing.T, triggers ...dispatch.Trigger) *dispatch.Dispatcher {
	t.Helper()
	d := &dispatch.Dispatcher{JS: f.env.JS, DeadLetterStream: subject.EnvStream("demo", "dev", "DLQ"), DeadLetterPrefix: "fb.demo.dev.dlq"}
	if err := d.Apply(t.Context(), triggers); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	return d
}

// write appends a change, caused by another if there is one.
func (f *fixture) write(t *testing.T, path string, cause *event.Event) *event.Event {
	t.Helper()
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: writer,
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}, event.DocumentData{New: map[string]any{"card": secret}})
	if err != nil {
		t.Fatal(err)
	}
	if cause != nil {
		ev.CorrelationID, ev.CausationID, ev.Hops = cause.CorrelationID, cause.ID, cause.Hops+1
	}
	log, err := f.logs.Log(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(t.Context(), path, commitlog.Any, ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func (f *fixture) post(claims, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	if claims != "" {
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(claims)))
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func call(tool string, args any) string {
	b, _ := json.Marshal(args)
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, b)
}

// use calls a tool as ana, and returns what a bad call says.
func use[T any](t *testing.T, f *fixture, tool string, args any) (T, string) {
	t.Helper()
	var out T
	w := f.post(admin, call(tool, args))
	if s := w.Body.String(); strings.Contains(s, secret) || strings.Contains(s, writer) {
		t.Fatalf("the answer has what is in the document, or who wrote it: %s", s)
	}
	var rpc struct {
		Result struct {
			IsError           bool
			StructuredContent json.RawMessage
			Content           []struct{ Text string }
		}
		Error *struct{ Message string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rpc); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if rpc.Error != nil {
		return out, rpc.Error.Message
	}
	if rpc.Result.IsError {
		return out, rpc.Result.Content[0].Text
	}
	if err := json.Unmarshal(rpc.Result.StructuredContent, &out); err != nil {
		t.Fatal(err)
	}
	return out, ""
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// An order's change is taken by one function, whose own change is stuck at the next.
func TestAnOperationStuckAtAFunction(t *testing.T) {
	f := setup(t, 1)
	hangs := f.trigger(t, "charge", "payments/{id}", func(http.ResponseWriter, *http.Request) { time.Sleep(500 * time.Millisecond) })
	hangs.MaxDeliver = 1000
	f.listen(t, f.trigger(t, "reserve", "orders/{id}", func(http.ResponseWriter, *http.Request) {}), hangs)
	order := f.write(t, "orders/o1", nil)
	f.write(t, "orders/other", nil)
	pay := f.write(t, "payments/p1", order)

	var got Trace
	eventually(t, "a second attempt", func() bool {
		got, _ = use[Trace](t, f, toolTrace, Ask{CorrelationID: order.ID})
		return len(got.Changes) == 2 && strings.Contains(got.Changes[1].Next, "will be tried again") && got.Changes[0].LastStage == "functions finished"
	})
	a, b := got.Changes[0], got.Changes[1]
	if a.Path != "orders/o1" || a.EventID != order.ID || a.Projection != "applied" || a.Change != "created" || a.WrittenBy != "user" ||
		a.TraceID != "0af7651916cd43dd8448eb211c80319c" || a.Version != 1 {
		t.Errorf("first change %+v", a)
	}
	if b.Path != "payments/p1" || b.EventID != pay.ID || b.CausedBy != order.ID || b.LastStage != "projected" || b.Version != 3 ||
		len(b.Functions) != 1 || b.Functions[0].Name != "charge" || b.Functions[0].State != dispatch.ReachGiven {
		t.Errorf("second change %+v", b)
	}
	// The same from the document that somebody asks about.
	if byPath, msg := use[Trace](t, f, toolTrace, Ask{Path: "payments/p1"}); byPath.CorrelationID != order.ID || len(byPath.Changes) != 2 {
		t.Errorf("by path: %+v %s", byPath, msg)
	}
	all, msg := use[Consumers](t, f, toolConsumers, struct{}{})
	if len(all.Functions) != 2 || all.Functions[0].Name != "charge" || !all.Functions[0].Stalled || all.Functions[0].Retried != 1 ||
		all.Functions[1].Stalled || all.Functions[1].LastFinished == nil {
		t.Errorf("consumers %+v %s", all, msg)
	}
	// Behind in the database too.
	f.applied.Store(1)
	if got, _ := use[Trace](t, f, toolTrace, Ask{CorrelationID: order.ID}); got.Changes[0].Projection != "applied" ||
		got.Changes[1].Projection != "waiting" || got.Changes[1].LastStage != "committed" {
		t.Errorf("behind: %+v", got)
	}
}

func TestAFailedChangeAndNoDispatcher(t *testing.T) {
	f := setup(t, 1)
	d := f.listen(t, f.trigger(t, "charge", "payments/{id}", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, secret, http.StatusBadRequest) }))
	ev := f.write(t, "payments/p1", nil)
	var c Change
	eventually(t, "the failure", func() bool {
		got, _ := use[Trace](t, f, toolTrace, Ask{CorrelationID: ev.ID})
		c = got.Changes[0]
		return c.Functions[0].State == dispatch.ReachFailed
	})
	if fn := c.Functions[0]; fn.Status != 400 || fn.FailedID == "" || c.LastStage != "projected" || !strings.Contains(c.Next, "flyerbase functions resend "+fn.FailedID) {
		t.Errorf("%+v", c)
	}
	d.Stop()
	ev = f.write(t, "payments/p2", nil)
	eventually(t, "the dispatcher to be gone", func() bool {
		got, _ := use[Trace](t, f, toolTrace, Ask{CorrelationID: ev.ID})
		return strings.Contains(got.Changes[0].Next, "no dispatcher runs for it")
	})
	if all, _ := use[Consumers](t, f, toolConsumers, struct{}{}); !all.Functions[0].Stalled || all.Functions[0].Waiting != 1 || all.Functions[0].OldestWaiting == nil {
		t.Errorf("%+v", all)
	}
	// Nobody listens to this one.
	ev = f.write(t, "notes/n1", nil)
	if got, _ := use[Trace](t, f, toolTrace, Ask{CorrelationID: ev.ID}); !strings.Contains(got.Changes[0].Next, "no function listens") {
		t.Errorf("%+v", got)
	}
}

func TestShardsAndLimits(t *testing.T) {
	f := setup(t, 4)
	first := f.write(t, "orders/o0", nil)
	for i := 1; i < 12; i++ {
		f.write(t, fmt.Sprintf("orders/o%d", i), first)
	}
	got, msg := use[Trace](t, f, toolTrace, Ask{CorrelationID: first.ID})
	if len(got.Changes) != 12 || got.Partial != "" {
		t.Fatalf("%d changes %s", len(got.Changes), msg)
	}
	for _, c := range got.Changes {
		log, _ := f.logs.Log(c.Path)
		v := commitlog.DecodeVersion(c.Version, 4)
		if _, seq, _, err := log.Latest(t.Context(), c.Path); err != nil || seq != v.Seq || f.logs.Logs[v.Shard] != log {
			t.Errorf("%s: version %d is %+v", c.Path, c.Version, v)
		}
	}
	few := f.env
	few.maxScan = 5
	if got, err := few.Trace(t.Context(), Ask{CorrelationID: first.ID}); err != nil || got.Partial == "" || len(got.Changes) != 5 {
		t.Errorf("%d changes, partial %q, %v", len(got.Changes), got.Partial, err)
	}
	for i := 12; i < 60; i++ {
		f.write(t, fmt.Sprintf("orders/o%d", i), first)
	}
	if got, _ := use[Trace](t, f, toolTrace, Ask{CorrelationID: first.ID}); len(got.Changes) != maxChanges || got.Partial == "" {
		t.Errorf("%d changes, partial %q", len(got.Changes), got.Partial)
	}
	for _, a := range []Ask{{}, {CorrelationID: "a", Path: "orders/o1"}, {Path: "orders"}, {Path: "orders/none"},
		{CorrelationID: "a", Since: "169h"}, {CorrelationID: "a", Since: "-1h"}, {CorrelationID: "a", Since: "soon"},
		{CorrelationID: strings.Repeat("a", maxWord+1)}} {
		if _, msg := use[Trace](t, f, toolTrace, a); !strings.Contains(msg, "bad ask") {
			t.Errorf("%+v: %q", a, msg)
		}
	}
	if got, msg := use[Trace](t, f, toolTrace, Ask{CorrelationID: "nobody's"}); msg != "" || len(got.Changes) != 0 {
		t.Errorf("%+v %s", got, msg)
	}
}

// Every call leaves a line that says who asked for what and how it ended.
func TestWhoMayAskAndWhatIsWrittenDown(t *testing.T) {
	f := setup(t, 1)
	audit := func() (out []string) {
		for l := range strings.Lines(f.lines.take()) {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "diagnostic tool" && m["outcome"] != nil {
				if m["time"] == nil || m["project"] != "demo" || m["env"] != "dev" {
					t.Errorf("line %s", l)
				}
				out = append(out, fmt.Sprintf("%v %v %v", m["by"], m["tool"], m["outcome"]))
			}
		}
		return out
	}
	consumers := call(toolConsumers, struct{}{})
	for name, c := range map[string]struct {
		claims, body string
		code         int
		line         string
	}{
		"nobody":               {"", consumers, 401, " list_consumers refused: no permission"},
		"without the role":     {`{"sub":"bo","roles":["editor"]}`, consumers, 403, "bo list_consumers refused: no permission"},
		"anonymous":            {`{"sub":"x","anonymous":true,"roles":["admin"]}`, consumers, 403, "x list_consumers refused: no permission"},
		"a function":           {`{"sub":"fn","kind":"workload","roles":["admin"]}`, consumers, 403, "fn list_consumers refused: no permission"},
		"an agent":             {`{"sub":"ag","kind":"agent","obo":"ana","obo_roles":["admin"],"roles":["admin"]}`, call(toolTrace, Ask{Path: "a/b"}), 403, "ag trace_operation refused: no permission"},
		"a tenant's":           {`{"sub":"te","roles":["admin"],"token":{"firebase":{"tenant":"acme"}}}`, consumers, 403, "te list_consumers refused: no permission"},
		"a made-up tool":       {`{"sub":"bo"}`, call("drop everything", struct{}{}), 403, "bo unknown refused: no permission"},
		"a list without a say": {`{"sub":"bo"}`, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 403, "bo none refused: no permission"},
		"ana":                  {admin, consumers, 200, "ana list_consumers answered"},
		"ana's bad ask":        {admin, call(toolTrace, Ask{}), 200, "ana trace_operation bad ask"},
	} {
		audit()
		w := f.post(c.claims, c.body)
		if lines := audit(); w.Code != c.code || !slices.Equal(lines, []string{c.line}) {
			t.Errorf("%s: %d %s\nwrote %q, want %q", name, w.Code, w.Body, lines, c.line)
		}
	}
	if w := f.post(admin, strings.Repeat(" ", maxBody+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a long body: %d", w.Code)
	}
	// Both tools say that they only read, and there is no other.
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations struct{ ReadOnlyHint bool }
			}
		}
	}
	w := f.post(admin, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Result.Tools) != 2 {
		t.Fatalf("%v %s", err, w.Body)
	}
	for _, tl := range list.Result.Tools {
		if !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s doesn't say that it only reads", tl.Name)
		}
	}
}
