package projection

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type memStore struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memStore) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(body)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs == nil {
		m.objs = map[string][]byte{}
	}
	m.objs[key] = b
	return err
}

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.objs[key]; ok {
		return b, nil
	}
	return nil, storage.ErrNotFound
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

// A generation built after the stream dropped its oldest events replays
// them from the archive, then continues from the stream.
func TestRebuildFromArchive(t *testing.T) {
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

	v1 := write(t, l, event.DocumentCreated, "posts/p1", 0, map[string]any{"title": "a"})
	write(t, l, event.DocumentCreated, "posts/p2", 0, map[string]any{"title": "b"})
	write(t, l, event.DocumentUpdated, "posts/p1", v1, map[string]any{"title": "a2"})
	// A batch, so the replay has a transaction to keep whole.
	var ws []commitlog.Write
	for _, p := range []string{"posts/t1", "posts/t2", "posts/t3"} {
		e, _ := event.New(event.DocumentCreated, "documents/"+p, event.Origin{Source: "//test", AuthType: event.AuthSystem}, event.DocumentData{New: map[string]any{"title": p}})
		e.TransactionID, e.TransactionSize = "tx", 3
		ws = append(ws, commitlog.Write{Path: p, Expect: 0, Event: e})
	}
	// It read posts/p2, so the archive also holds a read check to skip.
	seqs, err := l.AppendBatch(ctx, "tx", ws, []commitlog.Read{{Path: "posts/p2", Version: 2}})
	if err != nil {
		t.Fatal(err)
	}
	archivedTo := seqs[2]

	// Archive everything so far, then let retention drop it from the stream.
	actx, cancel := context.WithCancel(ctx)
	got := make(chan archive.Segment, 10)
	adone := make(chan error, 1)
	go func() {
		adone <- (&archive.Archiver{JS: js, Scope: scope, Store: store, Prefix: "arch", MaxRecords: 2, MaxAge: 50 * time.Millisecond,
			OnSegment: func(s archive.Segment) { got <- s }}).Run(actx)
	}()
	for s := range got {
		if s.Last >= archivedTo {
			break
		}
	}
	cancel()
	if err := <-adone; err != nil {
		t.Fatal(err)
	}
	stream, _ := js.Stream(ctx, scope.Stream())
	if err := stream.Purge(ctx, jetstream.WithPurgeSequence(archivedTo+1)); err != nil {
		t.Fatal(err)
	}
	after := write(t, l, event.DocumentCreated, "posts/p3", 0, map[string]any{"title": "c"})

	// Generation 1 started before the purge would be fine; build it now, as a
	// fresh install restoring from the archive would.
	sctx, scancel := context.WithCancel(ctx)
	sdone := make(chan error, 1)
	go func() {
		sdone <- (&Supervisor{JS: js, Scope: scope, Store: st, Archive: store, ArchivePrefix: "arch", Poll: 50 * time.Millisecond}).Run(sctx)
	}()
	t.Cleanup(func() {
		scancel()
		if err := <-sdone; err != nil {
			t.Error(err)
		}
	})
	waitApplied(t, st, 1, after)
	for path, want := range map[string]string{"posts/p1": "a2", "posts/p2": "b", "posts/t2": "posts/t2", "posts/p3": "c"} {
		d, ok, err := st.Get(ctx, path)
		if err != nil || !ok || d.Data["title"] != want {
			t.Errorf("%s: %+v %v %v", path, d, ok, err)
		}
	}
}
