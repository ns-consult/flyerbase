package projection

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

type env struct {
	log   *commitlog.Log
	store *Store
	stop  func()
}

func setup(t *testing.T) env {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	stop := run(t, &Materializer{JS: js, Scope: scope, Store: st, Gen: 1})
	return env{log: l, store: st, stop: stop}
}

func run(t *testing.T, m *Materializer) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(stop)
	return stop
}

func write(t *testing.T, l *commitlog.Log, typ, path string, expect uint64, data map[string]any) uint64 {
	t.Helper()
	e, _ := event.New(typ, "documents/"+path,
		event.Origin{Source: "//flyerbase/test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: data})
	seq, err := l.Append(context.Background(), path, expect, e)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func TestWritesBecomeReadable(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	v1 := write(t, e.log, event.DocumentCreated, "posts/p1", 0, map[string]any{"title": "a", "owner": "alice"})
	v2 := write(t, e.log, event.DocumentUpdated, "posts/p1", v1, map[string]any{"title": "b", "owner": "alice"})
	write(t, e.log, event.DocumentCreated, "posts/p1/comments/c1", 0, map[string]any{"text": "hi"})
	if err := e.store.WaitFor(ctx, v2+1, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	d, ok, err := e.store.Get(ctx, "posts/p1")
	if err != nil || !ok || d.Data["title"] != "b" || d.Seq != v2 {
		t.Fatalf("%+v %v %v", d, ok, err)
	}
	var coll string
	_ = e.store.Pool.QueryRow(ctx, `SELECT collection FROM documents WHERE path='posts/p1/comments/c1'`).Scan(&coll)
	if coll != "posts/p1/comments" {
		t.Fatal(coll)
	}
}

func TestDeleteIsATombstone(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	// An erasure (ADR-0014) removes the document as a delete does.
	for i, typ := range []string{event.DocumentDeleted, event.DocumentErased} {
		path := fmt.Sprintf("posts/p%d", i)
		v1 := write(t, e.log, event.DocumentCreated, path, 0, map[string]any{"title": "a"})
		v2 := write(t, e.log, typ, path, v1, nil)
		if err := e.store.WaitFor(ctx, v2, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := e.store.Get(ctx, path); ok {
			t.Fatalf("%s: document still readable", typ)
		}
	}
}

func TestRestartReplaysWithoutHarm(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var last uint64
	for i := range 50 {
		last = write(t, e.log, event.DocumentCreated, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": i})
	}
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	e.stop()
	// Rewind: force the projection to forget it applied anything, then
	// replay the whole log into the same table. The seq guard keeps rows.
	_, _ = e.store.Pool.Exec(ctx, `UPDATE projection_generations SET applied = 0`)
	_ = e.log.JS.DeleteConsumer(ctx, scope.Stream(), Durable(1))
	run(t, &Materializer{JS: e.log.JS, Scope: scope, Store: e.store, Gen: 1})
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = e.store.Pool.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&n)
	if n != 50 {
		t.Fatalf("%d rows", n)
	}
}

func TestRebuildIntoNewGenerationAndSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var last uint64
	for i := range 200 {
		last = write(t, e.log, event.DocumentCreated, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": i})
	}
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateGeneration(ctx, 2); err != nil {
		t.Fatal(err)
	}
	run(t, &Materializer{JS: e.log.JS, Scope: scope, Store: e.store, Gen: 2})
	if err := SwitchWhenCaughtUp(ctx, e.log.JS, scope, e.store, 2, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if g, _ := e.store.Live(ctx); g != 2 {
		t.Fatalf("live generation %d", g)
	}
	var a, b string
	_ = e.store.Pool.QueryRow(ctx, `SELECT md5(string_agg(path||seq||data::text, ',' ORDER BY path)) FROM docs_g1`).Scan(&a)
	_ = e.store.Pool.QueryRow(ctx, `SELECT md5(string_agg(path||seq||data::text, ',' ORDER BY path)) FROM documents`).Scan(&b)
	if a != b || a == "" {
		t.Fatal("generation 2 differs from generation 1")
	}
}

func TestRulesLoader(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	v := write(t, e.log, event.DocumentCreated, "posts/p1", 0, map[string]any{"owner": "alice"})
	_ = e.store.WaitFor(ctx, v, 5*time.Second)
	l := RulesLoader{Store: e.store, Collections: map[string]string{"Post": "posts"}}
	got, err := l.Load(ctx, types.NewEntityUID("Post", "p1"))
	if err != nil || got == nil || got.Attrs["owner"] != "alice" || got.Parents[0].ID != "posts" {
		t.Fatalf("%+v %v", got, err)
	}
	if got, _ := l.Load(ctx, types.NewEntityUID("User", "alice")); got != nil {
		t.Fatal("unmapped types are not in the projection")
	}
}

// A projection database lost and replaced by an empty one is rebuilt
// from the start of the log, though the generation's durable consumer
// already acknowledged everything.
func TestRebuildIntoEmptyDatabase(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var last uint64
	for i := range 20 {
		last = write(t, e.log, event.DocumentCreated, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": i})
	}
	if err := e.store.WaitFor(ctx, last, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	e.stop()
	fresh := &Store{Pool: testenv.Postgres(t)}
	if err := fresh.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	run(t, &Materializer{JS: e.log.JS, Scope: scope, Store: fresh, Gen: 1})
	if err := fresh.WaitFor(ctx, last, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = fresh.Pool.QueryRow(ctx, `SELECT count(*) FROM documents`).Scan(&n)
	if n != 20 {
		t.Fatalf("%d rows", n)
	}
}
