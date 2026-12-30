package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
)

func ledger(f fixture) Ledger { return Ledger{JS: f.js, Project: scope.Project, Env: scope.Env} }

// A request goes requested, planned, completed: the plan freezes the paths,
// the documents are erased, and completed names no path.
func TestWorkerRunsARequest(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	w1, err := f.api.Create(ctx, alice, "posts/a", post("a"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.api.Update(ctx, alice, "posts/a", map[string]any{"title": "b"}, nil, w1.Version, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.api.Create(ctx, alice, "posts/b", post("b"), ""); err != nil {
		t.Fatal(err)
	}
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := l.RequestPaths(ctx, "ops", []string{"posts/b", "/posts/a", "posts/a", "posts/missing"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	w := &Worker{Ledger: l, Eraser: f.er, Projection: f.store, Now: func() time.Time { return now }}
	if err := w.Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	// The worker vacuumed the projection, so the erased rows' old versions
	// are freed.
	vacuumed := false
	for deadline := time.Now().Add(5 * time.Second); !vacuumed && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err := f.store.Pool.QueryRow(ctx, `SELECT last_vacuum IS NOT NULL FROM pg_stat_user_tables WHERE relid = 'docs_g1'::regclass`).Scan(&vacuumed); err != nil {
			t.Fatal(err)
		}
	}
	if !vacuumed {
		t.Error("projection not vacuumed")
	}

	evs := ledgerEvents(t, f.js, l, id)
	if len(evs) != 3 || evs[0].Type != event.ErasureRequested || evs[1].Type != event.ErasurePlanned || evs[2].Type != event.ErasureCompleted {
		t.Fatalf("ledger: %v", types(evs))
	}
	var p Planned
	_ = json.Unmarshal(evs[1].Data, &p)
	if want := []string{"posts/a", "posts/b", "posts/missing"}; !slices.Equal(p.Documents, want) {
		t.Errorf("plan %v, want %v", p.Documents, want)
	}
	var c Completed
	_ = json.Unmarshal(evs[2].Data, &c)
	if c.Documents != 2 || c.Events != 3 || !c.CompleteBy.Equal(now.Add(Window)) || slices.Contains(c.Residuals, "projection dead tuples until VACUUM") {
		t.Errorf("completed %+v", c)
	}
	if strings.Contains(string(evs[2].Data), "posts/") {
		t.Errorf("completed names a document: %s", evs[2].Data)
	}
	for _, path := range []string{"posts/a", "posts/b"} {
		if _, err := f.api.Get(ctx, alice, path, 0); !errors.Is(err, dataapi.ErrNotFound) {
			t.Errorf("%s still readable: %v", path, err)
		}
		if got := f.subjectMsgs(t, path); len(got) != 1 {
			t.Errorf("%s: left %v", path, got)
		}
	}
	// Running a finished request again does nothing.
	if err := w.Process(ctx, id); err != nil || len(ledgerEvents(t, f.js, l, id)) != 3 {
		t.Fatalf("rerun: %v", err)
	}
}

// A request whose erasure failed stays planned, and the next try finishes it
// without planning again.
func TestWorkerResumesAPlannedRequest(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	if _, err := f.api.Create(ctx, alice, "posts/a", post("a"), ""); err != nil {
		t.Fatal(err)
	}
	c, err := f.js.CreateConsumer(ctx, scope.Stream(), jetstream.ConsumerConfig{Durable: "slowfn", AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := l.RequestPaths(ctx, "ops", []string{"posts/a"})
	if err != nil {
		t.Fatal(err)
	}
	f.er.Timeout = 200 * time.Millisecond
	w := &Worker{Ledger: l, Eraser: f.er}
	if err := w.Process(ctx, id); !errors.Is(err, ErrReadersBehind) {
		t.Fatalf("want readers behind, got %v", err)
	}
	if got := types(ledgerEvents(t, f.js, l, id)); len(got) != 2 || got[1] != event.ErasurePlanned {
		t.Fatalf("after a failed run: %v", got)
	}
	msgs, _ := c.Fetch(10, jetstream.FetchMaxWait(time.Second))
	for m := range msgs.Messages() {
		_ = m.Ack()
	}
	f.er.Timeout = 10 * time.Second
	if err := w.Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := types(ledgerEvents(t, f.js, l, id)); len(got) != 3 || got[2] != event.ErasureCompleted {
		t.Fatalf("after resume: %v", got)
	}
}

// Run picks up requests from the ledger.
func TestWorkerRun(t *testing.T) {
	f := setup(t, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := f.api.Create(ctx, alice, "posts/a", post("a"), ""); err != nil {
		t.Fatal(err)
	}
	l := ledger(f)
	w := &Worker{Ledger: l, Eraser: f.er}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	var id string
	for i := 0; i < 50 && id == ""; i++ {
		id, _ = l.RequestPaths(ctx, "ops", []string{"posts/a"}) // fails until Run made the stream
		time.Sleep(20 * time.Millisecond)
	}
	if id == "" {
		t.Fatal("no ledger")
	}
	for i := 0; i < 200; i++ {
		if st, err := l.State(ctx, id); err == nil && st.Type == event.ErasureCompleted {
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("request not completed")
}

func TestRequestPathsRefusesBadPaths(t *testing.T) {
	l := Ledger{}
	for _, bad := range [][]string{nil, {"posts"}, {"posts/a/comments"}, {""}} {
		if _, err := l.RequestPaths(context.Background(), "ops", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func ledgerEvents(t *testing.T, js jetstream.JetStream, l Ledger, id string) []event.Event {
	t.Helper()
	s, err := js.Stream(context.Background(), l.Stream())
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for from := uint64(1); ; {
		m, err := s.GetMsg(context.Background(), from, jetstream.WithGetMsgSubject(l.Subject(id)))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		var ev event.Event
		_ = json.Unmarshal(m.Data, &ev)
		out = append(out, ev)
		from = m.Sequence + 1
	}
}

func types(evs []event.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

// A copy of the database as it was before the erasure loses the document too.
func TestWorkerErasesFromCopies(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	for _, p := range []string{"posts/a", "posts/b"} {
		if _, err := f.api.Create(ctx, alice, p, post(p), ""); err != nil {
			t.Fatal(err)
		}
	}
	cp := &projection.Copy{JS: f.js, Scope: scope, Store: f.store, At: time.Now()}
	old, err := cp.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := l.RequestPaths(ctx, "ops", []string{"posts/a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Worker{Ledger: l, Eraser: f.er, Projection: f.store}).Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	// One of the same time that is made now can't have it either. The log lacks its events, and says so.
	if _, err := cp.Run(ctx); !errors.Is(err, projection.ErrEventsMissing) {
		t.Errorf("a copy of a log with a gap: %v", err)
	}
	cp.ErasedOK = true
	again, err := cp.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, gen := range []int{old.Gen, again.Gen} {
		var paths []string
		if err := f.store.Pool.QueryRow(ctx, `SELECT array_agg(path) FROM `+projection.Table(gen)).Scan(&paths); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(paths, []string{"posts/b"}) {
			t.Errorf("generation %d has %v", gen, paths)
		}
	}
}
