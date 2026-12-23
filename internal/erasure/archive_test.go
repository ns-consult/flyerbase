package erasure

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// memArchive is an in-memory archive.RewriteStore.
type memArchive struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memArchive) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(body)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs == nil {
		m.objs = map[string][]byte{}
	}
	m.objs[key] = b
	return err
}

func (m *memArchive) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.objs[key]; ok {
		return b, nil
	}
	return nil, storage.ErrNotFound
}

func (m *memArchive) List(_ context.Context, prefix string) ([]string, error) {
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

func (m *memArchive) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

// archivedPaths is how many archived records each document path has.
func (m *memArchive) archivedPaths(t *testing.T) map[string]int {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for k, b := range m.objs {
		if !strings.HasSuffix(k, ".parquet") {
			continue
		}
		recs, err := parquet.Read[archive.Record](bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			out[r.Path]++
		}
	}
	return out
}

// An erasure rewrites the archive too: the erased document's earlier
// events leave its segments, the erased event and other documents stay.
func TestWorkerRewritesTheArchive(t *testing.T) {
	f := setup(t, 1)
	ctx := context.Background()
	mem := &memArchive{}
	actx, cancel := context.WithCancel(ctx)
	arcDone := make(chan struct{})
	go func() {
		defer close(arcDone)
		a := &archive.Archiver{JS: f.js, Scope: scope, Store: mem, Prefix: "archive", MaxRecords: 2, MaxAge: 50 * time.Millisecond}
		_ = a.Run(actx)
	}()
	t.Cleanup(func() { cancel(); <-arcDone })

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
	f.er.Archive, f.er.Prefix = mem, "archive"
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := l.RequestPaths(ctx, "ops", []string{"posts/a"})
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{Ledger: l, Eraser: f.er}
	if err := w.Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	evs := ledgerEvents(t, f.js, l, id)
	var c Completed
	_ = json.Unmarshal(evs[len(evs)-1].Data, &c)
	if c.Archived != 2 {
		t.Errorf("completed %+v, want 2 archived events rewritten", c)
	}
	got := mem.archivedPaths(t)
	if got["posts/a"] != 1 || got["posts/b"] != 1 {
		t.Errorf("archived records per path %v; want posts/a only its erased event, posts/b untouched", got)
	}
}
