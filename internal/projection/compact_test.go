package projection

import (
	"context"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// After compaction (issue #275) a new generation still builds the same
// state: from the archive when it has one, and from the compacted stream,
// which keeps every document's latest event, when it has not. An atomic
// batch whose other members were compacted away does not stall it.
func TestRebuildAfterCompaction(t *testing.T) {
	for _, withArchive := range []bool{true, false} {
		name := "stream only"
		if withArchive {
			name = "from archive"
		}
		t.Run(name, func(t *testing.T) { testRebuildAfterCompaction(t, withArchive) })
	}
}

func testRebuildAfterCompaction(t *testing.T, withArchive bool) {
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
	store := &memStore{}

	v := write(t, l, event.DocumentCreated, "posts/p1", 0, map[string]any{"title": "a"})
	v = write(t, l, event.DocumentUpdated, "posts/p1", v, map[string]any{"title": "a2"})
	write(t, l, event.DocumentUpdated, "posts/p1", v, map[string]any{"title": "a3"})
	v = write(t, l, event.DocumentCreated, "posts/gone", 0, map[string]any{"title": "x"})
	write(t, l, event.DocumentDeleted, "posts/gone", v, nil)
	var ws []commitlog.Write
	for _, p := range []string{"posts/t1", "posts/t2", "posts/t3"} {
		e, _ := event.New(event.DocumentCreated, "documents/"+p, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"title": p}})
		e.TransactionID, e.TransactionSize = "tx", 3
		ws = append(ws, commitlog.Write{Path: p, Expect: 0, Event: e})
	}
	seqs, err := l.AppendBatch(ctx, "tx", ws, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Overwrite two of the batch's documents, so compaction leaves one
	// member of the batch alone in the stream.
	write(t, l, event.DocumentUpdated, "posts/t1", seqs[0], map[string]any{"title": "t1b"})
	last := write(t, l, event.DocumentUpdated, "posts/t2", seqs[1], map[string]any{"title": "t2b"})

	actx, cancel := context.WithCancel(ctx)
	got := make(chan archive.Segment, 10)
	adone := make(chan error, 1)
	go func() {
		adone <- (&archive.Archiver{JS: js, Scope: scope, Store: store, Prefix: "arch", MaxAge: 50 * time.Millisecond,
			OnSegment: func(s archive.Segment) { got <- s }}).Run(actx)
	}()
	for s := range got {
		if s.Last >= last {
			break
		}
	}
	cancel()
	if err := <-adone; err != nil {
		t.Fatal(err)
	}
	c := &archive.Compactor{JS: js, Scope: scope, Store: store, Prefix: "arch", Keep: time.Minute,
		Now: func() time.Time { return time.Now().Add(time.Hour) }}
	res, err := c.Pass(ctx)
	if err != nil || res.Removed != 5 {
		t.Fatalf("compaction: %+v %v", res, err)
	}
	after := write(t, l, event.DocumentCreated, "posts/p3", 0, map[string]any{"title": "c"})

	sup := &Supervisor{JS: js, Scope: scope, Store: st, Poll: 50 * time.Millisecond}
	if withArchive {
		sup.Archive, sup.ArchivePrefix = store, "arch"
	}
	sctx, scancel := context.WithCancel(ctx)
	sdone := make(chan error, 1)
	go func() { sdone <- sup.Run(sctx) }()
	t.Cleanup(func() {
		scancel()
		if err := <-sdone; err != nil {
			t.Error(err)
		}
	})
	waitApplied(t, st, 1, after)
	for path, want := range map[string]string{"posts/p1": "a3", "posts/t1": "t1b", "posts/t2": "t2b", "posts/t3": "posts/t3", "posts/p3": "c"} {
		d, ok, err := st.Get(ctx, path)
		if err != nil || !ok || d.Data["title"] != want {
			t.Errorf("%s: %+v %v %v", path, d, ok, err)
		}
	}
	if _, ok, _ := st.Get(ctx, "posts/gone"); ok {
		t.Error("a deleted document came back")
	}
}
