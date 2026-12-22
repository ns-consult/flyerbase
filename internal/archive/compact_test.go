package archive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func docEvent(t *testing.T, typ, path string, n int) *event.Event {
	t.Helper()
	e, err := event.New(typ, "documents/"+path,
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: map[string]any{"n": n}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type history struct {
	l    *commitlog.Log
	js   jetstream.JetStream
	last map[string]uint64
}

func (h *history) write(t *testing.T, typ, path string, n int) uint64 {
	t.Helper()
	expect := h.last[path]
	seq, err := h.l.Append(context.Background(), path, expect, docEvent(t, typ, path, n))
	if err != nil {
		t.Fatalf("%s %s: %v", typ, path, err)
	}
	h.last[path] = seq
	return seq
}

// subjects returns the sequences the stream holds, by subject.
func (h *history) held(t *testing.T) map[string][]uint64 {
	t.Helper()
	ctx := context.Background()
	c, err := h.js.OrderedConsumer(ctx, scope.Stream(), jetstream.OrderedConsumerConfig{HeadersOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := h.js.Stream(ctx, scope.Stream())
	info, _ := s.Info(ctx)
	out := map[string][]uint64{}
	for range info.State.Msgs {
		m, err := c.Next(jetstream.FetchMaxWait(2 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		md, _ := m.Metadata()
		out[m.Subject()] = append(out[m.Subject()], md.Sequence.Stream)
	}
	return out
}

func newHistory(t *testing.T) *history {
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	return &history{l: l, js: js, last: map[string]uint64{}}
}

func archiveUpTo(t *testing.T, h *history, st Store, last uint64) {
	t.Helper()
	stop, segs := runArchiver(t, &Archiver{JS: h.js, Scope: scope, Store: st, Prefix: "log", MaxRecords: 1000, MaxAge: 50 * time.Millisecond})
	waitSeg(t, segs, last)
	stop()
}

func TestCompactKeepsLatestEventPerDocument(t *testing.T) {
	ctx := context.Background()
	h := newHistory(t)
	st := &memStore{}
	h.write(t, event.DocumentCreated, "posts/a", 0)
	for i := 1; i <= 3; i++ {
		h.write(t, event.DocumentUpdated, "posts/a", i)
	}
	h.write(t, event.DocumentCreated, "posts/b", 0)
	h.write(t, event.DocumentDeleted, "posts/b", 0)
	h.write(t, event.DocumentCreated, "posts/c", 0)
	// A transaction with a read check.
	tx := []commitlog.Write{{Path: "posts/d", Expect: 0, Event: docEvent(t, event.DocumentCreated, "posts/d", 0)}}
	tx[0].Event.TransactionID, tx[0].Event.TransactionSize = "tx1", 1
	seqs, err := h.l.AppendBatch(ctx, "tx1", tx, []commitlog.Read{{Path: "posts/c", Version: h.last["posts/c"]}})
	if err != nil {
		t.Fatal(err)
	}
	h.last["posts/d"] = seqs[0]
	archived := seqs[0]
	archiveUpTo(t, h, st, archived)

	// Written after the archive's high water: kept whole.
	h.write(t, event.DocumentUpdated, "posts/c", 1)
	h.write(t, event.DocumentUpdated, "posts/c", 2)

	c := &Compactor{JS: h.js, Scope: scope, Store: st, Prefix: "log", Keep: time.Hour,
		Now: func() time.Time { return time.Now().Add(2 * time.Hour) }}
	res, err := c.Pass(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Floor != archived+1 || res.Removed != 6 {
		t.Fatalf("pass: %+v, want floor %d and 6 removed (3 of a, 1 of b, c's create, the read check)", res, archived+1)
	}
	got := h.held(t)
	a, _ := scope.Document("posts/a")
	b, _ := scope.Document("posts/b")
	cs, _ := scope.Document("posts/c")
	if len(got[a]) != 1 || got[a][0] != h.last["posts/a"] {
		t.Errorf("a holds %v, want only %d", got[a], h.last["posts/a"])
	}
	if len(got[b]) != 1 || got[b][0] != h.last["posts/b"] {
		t.Errorf("b holds %v, want only its delete %d", got[b], h.last["posts/b"])
	}
	if len(got[cs]) != 2 || got[cs][1] != h.last["posts/c"] {
		t.Errorf("c holds %v, want only its two unarchived updates", got[cs])
	}
	if len(got[scope.ReadCheckPrefix()]) != 0 {
		t.Errorf("read checks %v survived", got[scope.ReadCheckPrefix()])
	}

	// Writes still see each document's current state and version.
	cur, v, found, err := h.l.Current(ctx, "posts/a")
	if err != nil || !found || v != h.last["posts/a"] || cur.Type != event.DocumentUpdated {
		t.Fatalf("a: %v %d %v %v", cur, v, found, err)
	}
	if _, err := h.l.Append(ctx, "posts/a", v-1, docEvent(t, event.DocumentUpdated, "posts/a", 9)); !errors.Is(err, commitlog.ErrConflict) {
		t.Fatalf("stale version must conflict after compaction, got %v", err)
	}
	if _, err := h.l.Append(ctx, "posts/a", 0, docEvent(t, event.DocumentCreated, "posts/a", 9)); !errors.Is(err, commitlog.ErrConflict) {
		t.Fatalf("create over a compacted document must conflict, got %v", err)
	}
	h.write(t, event.DocumentUpdated, "posts/a", 4)
	if _, _, found, _ := h.l.Current(ctx, "posts/b"); found {
		t.Fatal("deleted b must stay deleted")
	}
	if v, _ := h.l.Version(ctx, "posts/b"); v != h.last["posts/b"] {
		t.Fatalf("b's version %d, want its tombstone %d", v, h.last["posts/b"])
	}

	// A second pass with nothing new archived does nothing.
	if res, err := c.Pass(ctx); err != nil || res.Removed != 0 {
		t.Fatalf("second pass: %+v %v", res, err)
	}

	// The archive still has every event, for replay.
	var n int
	if err := ReadFrom(ctx, st, "log", scope.Stream(), 1, func(Record) error { n++; return nil }); err != nil || n != int(archived) {
		t.Fatalf("archive holds %d events, want %d (%v)", n, archived, err)
	}
}

func TestCompactHonoursKeepAndConsumers(t *testing.T) {
	ctx := context.Background()
	h := newHistory(t)
	st := &memStore{}
	for i := range 4 {
		h.write(t, event.DocumentUpdated, "posts/a", i)
	}
	archiveUpTo(t, h, st, h.last["posts/a"])

	// Everything is younger than Keep: nothing goes.
	c := &Compactor{JS: h.js, Scope: scope, Store: st, Prefix: "log", Keep: time.Hour}
	if res, err := c.Pass(ctx); err != nil || res.Removed != 0 || res.Floor != 1 {
		t.Fatalf("within keep: %+v %v", res, err)
	}

	// A durable consumer that has acknowledged only the first event holds
	// the floor at the second.
	cons, err := h.js.CreateConsumer(ctx, scope.Stream(), jetstream.ConsumerConfig{
		Durable: "slow", AckPolicy: jetstream.AckExplicitPolicy, FilterSubject: scope.Prefix() + ".>",
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := cons.Next()
	if err != nil {
		t.Fatal(err)
	}
	if err := m.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	c.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	res, err := c.Pass(ctx)
	if err != nil || res.Floor != 2 || res.PinnedBy != "slow" || res.Removed != 1 {
		t.Fatalf("pinned: %+v %v", res, err)
	}

	// Once it has handled everything it holds nothing back.
	for range 3 {
		m, err := cons.Next()
		if err != nil {
			t.Fatal(err)
		}
		_ = m.DoubleAck(ctx)
	}
	res, err = c.Pass(ctx)
	if err != nil || res.PinnedBy != "" || res.Removed != 2 {
		t.Fatalf("caught up: %+v %v", res, err)
	}
	if got := h.held(t); len(got) != 1 {
		t.Fatalf("held %v", got)
	}
}
