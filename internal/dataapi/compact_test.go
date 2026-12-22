package dataapi

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
)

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

// Writes to documents whose older history was compacted away (issue #275)
// keep their versions and event types: an update is not a 404, a set is
// not a create, and a stale or zero version still conflicts.
func TestWritesAfterCompaction(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	want := func(got, want int, out map[string]any) {
		t.Helper()
		if got != want {
			t.Fatalf("status %d, want %d: %v", got, want, out)
		}
	}
	version := func(out map[string]any) uint64 { return uint64(out["version"].(float64)) }

	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/p1", body: post("alice", "private", false)})
	want(st, 201, out)
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=title", body: map[string]any{"title": "two"}})
	want(st, 200, out)
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=title", body: map[string]any{"title": "three"}})
	want(st, 200, out)
	v3 := version(out)
	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/gone", body: post("alice", "private", false)})
	want(st, 201, out)
	st, out = f.do(t, call{who: "alice", method: "DELETE", path: "posts/gone"})
	want(st, 200, out)
	last := version(out)

	// Archive everything, wait for the projection to acknowledge it, and
	// compact.
	store := &memArchive{}
	actx, cancel := context.WithCancel(ctx)
	segs := make(chan archive.Segment, 10)
	adone := make(chan error, 1)
	go func() {
		adone <- (&archive.Archiver{JS: f.log.JS, Scope: scope, Store: store, Prefix: "log", MaxAge: 50 * time.Millisecond,
			OnSegment: func(s archive.Segment) { segs <- s }}).Run(actx)
	}()
	for s := range segs {
		if s.Last >= last {
			break
		}
	}
	cancel()
	if err := <-adone; err != nil {
		t.Fatal(err)
	}
	c := &archive.Compactor{JS: f.log.JS, Scope: scope, Store: store, Prefix: "log", Keep: time.Minute,
		Now: func() time.Time { return time.Now().Add(time.Hour) }}
	// A pass removes only what the projection has applied, so while it is
	// still applying, a pass can remove part of it: keep passing until the
	// projection no longer holds the floor back.
	var res archive.Result
	var removed uint64
	for deadline := time.Now().Add(10 * time.Second); ; {
		var err error
		if res, err = c.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		removed += res.Removed
		if removed > 0 && res.PinnedBy == "" {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond) // the projection is still applying
	}
	if removed != 3 {
		t.Fatalf("compaction: removed %d (last pass %+v), want 3 (two of p1, gone's create)", removed, res)
	}

	// The current document and its version are unchanged.
	st, out = f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("posts/p1?minVersion=%d", v3)})
	want(st, 200, out)
	if version(out) != v3 || out["data"].(map[string]any)["title"] != "three" {
		t.Fatalf("after compaction: %v", out)
	}
	// A stale version and a create both conflict.
	st, out = f.do(t, call{who: "alice", method: "PUT", path: "posts/p1", ifMatch: fmt.Sprint(v3 - 1), body: post("alice", "private", false)})
	want(st, 409, out)
	st, out = f.do(t, call{who: "alice", method: "POST", path: "posts/p1", body: post("alice", "private", false)})
	want(st, 409, out)
	// An update works and a set is an update.
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=title", ifMatch: fmt.Sprint(v3), body: map[string]any{"title": "four"}})
	want(st, 200, out)
	st, out = f.do(t, call{who: "alice", method: "PUT", path: "posts/p1", ifMatch: fmt.Sprint(version(out)), body: post("alice", "private", false)})
	want(st, 200, out)
	ev, v, found, err := f.log.Current(ctx, "posts/p1")
	if err != nil || !found || v != version(out) || ev.Type != event.DocumentUpdated {
		t.Fatalf("set after compaction: %v %d %v %v", ev, v, found, err)
	}

	// The deleted document stays deleted, and a set recreates it.
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/gone?updateMask=title", body: map[string]any{"title": "x"}})
	want(st, 404, out)
	st, out = f.do(t, call{who: "alice", method: "PUT", path: "posts/gone", body: post("alice", "private", false)})
	want(st, 200, out)
	if ev, _, _, _ := f.log.Current(ctx, "posts/gone"); ev.Type != event.DocumentCreated {
		t.Fatalf("set on a compacted tombstone: %v", ev.Type)
	}
}
