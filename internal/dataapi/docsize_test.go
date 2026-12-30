package dataapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The sizes are those of https://firebase.google.com/docs/firestore/storage-size.
func TestDocumentSize(t *testing.T) {
	for _, c := range []struct {
		name, path, doc string
		types           map[string]string
		want            int
	}{
		// Google's own example of a document.
		{"task", "users/jeff/tasks/my_task_id", `{"type": "Personal", "done": false, "priority": 1, "description": "Learn Cloud Firestore"}`, nil, 147},
		{"empty", "a/b", `{}`, nil, 4 + 16 + 32},
		{"nested", "a/b", `{"m": {"x": [null, true, 1.5, "ab"]}}`, nil, 52 + 2 + 2 + 1 + 1 + 8 + 3},
		{"two bytes for a letter", "a/b", `{"é": "é"}`, nil, 52 + 3 + 3},
		{"timestamp", "a/b", `{"t": "2027-01-01T00:00:00.000000Z"}`, map[string]string{"t": "timestamp"}, 52 + 2 + 8},
		{"NaN", "a/b", `{"t": ["NaN"]}`, map[string]string{"t.0": "double"}, 52 + 2 + 8},
		{"double", "a/b", `{"t": 1}`, map[string]string{"t": "double"}, 52 + 2 + 8},
		{"bytes", "a/b", `{"t": "AQI="}`, map[string]string{"t": "bytes"}, 52 + 2 + 2},
		{"geopoint", "a/b", `{"t": {"latitude": 1, "longitude": 2}}`, map[string]string{"t": "geopoint"}, 52 + 2 + 16},
		{"reference", "a/b", `{"t": "c/d"}`, map[string]string{"t": "reference"}, 52 + 2 + 4 + 16},
		{"no such value", "a/b", `{}`, map[string]string{"t.9": "bytes", "a.b": "geopoint"}, 52},
	} {
		var doc map[string]any
		if err := event.Unmarshal([]byte(c.doc), &doc); err != nil {
			t.Fatal(err)
		}
		if got := documentSize(c.path, doc, c.types); got != c.want {
			t.Errorf("%s: %d bytes, want %d", c.name, got, c.want)
		}
	}
}

// large is a post whose size is exactly size.
func large(path, fill string, size int) map[string]any {
	d := post("alice", "private", false)
	d["body"] = ""
	n := size - documentSize(path, d, nil)
	body := strings.Repeat(fill, n/len(fill)+1)[:n]
	d["body"] = body
	return d
}

// A document of the largest size is created, changed to another such document
// and deleted, with the rules in a service of their own, and what is larger is
// refused at once and says why.
func TestLargestDocument(t *testing.T) {
	f := setup(t)
	rs := httptest.NewServer(rules.Handler(f.api.Rules.(*rules.Engine)))
	t.Cleanup(rs.Close)
	f.api.Rules = &rules.Client{BaseURL: rs.URL}

	const path = "posts/large"
	// Quotes and line ends take twice their size as JSON.
	a, b := large(path, "a \"quoted\" line\n", maxDocumentSize), large(path, "another one, ", maxDocumentSize)
	read := func(want map[string]any) {
		t.Helper()
		st, out := f.do(t, call{who: "alice", method: "GET", path: path + "?consistency=strong"})
		if st != 200 || out["data"].(map[string]any)["body"] != want["body"] {
			t.Fatalf("read: %d", st)
		}
	}
	ok := func(st int, out map[string]any) {
		t.Helper()
		if st >= 300 {
			t.Fatal(st, out)
		}
	}
	ok(f.do(t, call{who: "alice", method: "POST", path: path, body: a}))
	read(a)
	ok(f.do(t, call{who: "alice", method: "PATCH", path: path, body: map[string]any{"body": b["body"]}}))
	read(b)
	ok(f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("update", path, map[string]any{"body": a["body"]})}}))
	read(a)

	refused := func(what, want string, st int, out map[string]any, start time.Time) {
		t.Helper()
		if msg, _ := out["error"].(string); st != 400 || !strings.Contains(msg, want) || len(msg) > 500 {
			t.Errorf("%s: %d %.300v, want 400 and %q", what, st, out, want)
		}
		// The status tells a refusal from a write that timed out. A busy machine takes seconds for 10 MiB.
		if d := time.Since(start); d > 15*time.Second {
			t.Errorf("%s: refused after %s", what, d)
		}
	}
	over := large("posts/over", "x", maxDocumentSize+1)
	limit := "exceeds the maximum allowed size of 1048576 bytes"
	start := time.Now()
	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/over", body: over})
	refused("a create above the limit", limit, st, out, start)
	start = time.Now()
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: path, body: map[string]any{"body": a["body"].(string) + "x"}})
	refused("an update above the limit", limit, st, out, start)
	start = time.Now()
	st, out = f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/small", post("alice", "private", false)), w("create", "posts/over", over)}})
	refused("a batch with one above the limit", limit, st, out, start)
	start = time.Now()
	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/over", body: map[string]any{"body": strings.Repeat("x", maxBody)}})
	refused("a body above the limit", "above the limit of 10485760 bytes", st, out, start)
	if st, _ = f.do(t, call{who: "alice", method: "GET", path: "posts/small?consistency=strong"}); st != 404 {
		t.Errorf("something of the refused batch was written: %d", st)
	}
	read(a)
	ok(f.do(t, call{who: "alice", method: "DELETE", path: path}))
}

// On a NATS server that takes only small messages, a change that doesn't fit in
// one is refused at once, and not as one that may have been written.
func TestChangeAboveTheServersLimit(t *testing.T) {
	ns, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	nc, err := nats.Connect(ns.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	ev := func(n int) *event.Event {
		e, err := event.New(event.DocumentCreated, "documents/posts/a", event.Origin{Source: "//test", AuthType: event.AuthSystem, Sensitivity: event.Internal},
			event.DocumentData{New: map[string]any{"body": strings.Repeat("x", n)}})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	for name, write := range map[string]func(n int) error{
		"alone": func(n int) error {
			_, err := l.Append(context.Background(), "posts/a", commitlog.Any, ev(n))
			return err
		},
		"in a batch": func(n int) error {
			_, err := l.AppendBatch(context.Background(), fmt.Sprintf("b%d", n), []commitlog.Write{
				{Path: "posts/b", Expect: commitlog.Any, Event: ev(1)}, {Path: "posts/a", Expect: commitlog.Any, Event: ev(n)},
			}, nil)
			return err
		},
	} {
		if err := write(1000_000); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		// Just around the limit, with whatever the headers take.
		for n := 1<<20 - 1500; n < 1<<20+10; n += 97 {
			start := time.Now()
			err := write(n)
			if err != nil && (!errors.Is(err, commitlog.ErrTooLarge) || errors.Is(err, commitlog.ErrUnknownOutcome) || Status(err) != 400) {
				t.Errorf("%s, %d bytes: %v", name, n, err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("%s, %d bytes: took %s", name, n, d)
			}
		}
		if err := write(1 << 20); !errors.Is(err, commitlog.ErrTooLarge) {
			t.Errorf("%s: %v, want ErrTooLarge", name, err)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A projection that starts late gets through many large documents. Without a
// limit on the bytes it asks for, NATS cuts it off again and again.
func TestCatchUpOnLargeDocuments(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"body": strings.Repeat("x", 1<<20-100)}
	const docs = 100
	for i := range docs {
		path := fmt.Sprintf("posts/p%d", i)
		e, err := event.New(event.DocumentUpdated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthSystem, Sensitivity: event.Internal},
			event.DocumentData{Old: doc, New: doc, UpdateMask: []string{"body"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(ctx, path, commitlog.Any, e); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	var warnings syncBuffer
	m := &projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1, Logger: slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	go func() { _ = m.Run(ctx) }()
	if err := st.WaitFor(ctx, docs, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	if w := warnings.String(); w != "" {
		t.Errorf("the projection had to start again:\n%s", w)
	}
	t.Logf("%d updates of 2 MiB in %s", docs, time.Since(start))
}
