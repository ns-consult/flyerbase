package archive

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

// memStore is an in-memory Store.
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
	b, ok := m.objs[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return b, nil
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

func writeN(t *testing.T, l *commitlog.Log, from, n int) uint64 {
	t.Helper()
	var last uint64
	for i := from; i < from+n; i++ {
		e, _ := event.New(event.DocumentCreated, fmt.Sprintf("documents/posts/p%d", i),
			event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"n": i}})
		seq, err := l.Append(context.Background(), fmt.Sprintf("posts/p%d", i), 0, e)
		if err != nil {
			t.Fatal(err)
		}
		last = seq
	}
	return last
}

func runArchiver(t *testing.T, a *Archiver) (stop func(), segs chan Segment) {
	t.Helper()
	segs = make(chan Segment, 100)
	a.OnSegment = func(s Segment) { segs <- s }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	stopped := false
	stop = func() {
		if !stopped {
			stopped = true
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(stop)
	return stop, segs
}

func waitSeg(t *testing.T, segs chan Segment, last uint64) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case s := <-segs:
			if s.Last >= last {
				return
			}
		case <-timeout:
			t.Fatalf("no segment reached %d", last)
		}
	}
}

// Large documents end a segment before their number does, so that the archiver
// doesn't hold ten thousand of them.
func TestSegmentsOfLargeDocuments(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	const docs = 60
	doc := map[string]any{"text": strings.Repeat("x", 1<<20-100)}
	for i := range docs {
		path := fmt.Sprintf("posts/p%d", i)
		e, err := event.New(event.DocumentUpdated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{Old: doc, New: doc, UpdateMask: []string{"text"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(ctx, path, commitlog.Any, e); err != nil {
			t.Fatal(err)
		}
	}
	st := &memStore{}
	stop, segs := runArchiver(t, &Archiver{JS: js, Scope: scope, Store: st, Prefix: "big", MaxAge: time.Second})
	waitSeg(t, segs, docs)
	stop()
	got, err := Segments(ctx, st, "big", scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	next := uint64(1)
	for _, s := range got {
		if s.First != next || s.Last-s.First+1 > commitlog.MaxHeld>>21+1 {
			t.Errorf("a segment from %d to %d, want one from %d with at most %d events", s.First, s.Last, next, commitlog.MaxHeld>>21+1)
		}
		next = s.Last + 1
	}
	if next != docs+1 {
		t.Errorf("the segments end at %d of %d", next-1, docs)
	}
}

func testArchive(t *testing.T, st Store, prefix string) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	last := writeN(t, l, 0, 25)

	a := &Archiver{JS: js, Scope: scope, Store: st, Prefix: prefix, MaxRecords: 10, MaxAge: 100 * time.Millisecond}
	stop, segs := runArchiver(t, a)
	waitSeg(t, segs, last)
	stop()

	got, err := Segments(ctx, st, prefix, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].First != 1 || got[0].Last != 10 || got[2].Last != 25 || HighWater(got) != 25 {
		t.Fatalf("%+v", got)
	}
	if !strings.Contains(got[0].Key, prefix+"/"+scope.Stream()+"/date=") {
		t.Fatalf("key %s", got[0].Key)
	}

	// Restarting resumes after the high-water mark: nothing is archived twice.
	last = writeN(t, l, 100, 5)
	stop, segs = runArchiver(t, &Archiver{JS: js, Scope: scope, Store: st, Prefix: prefix, MaxRecords: 10, MaxAge: 100 * time.Millisecond})
	waitSeg(t, segs, last)
	stop()
	got, _ = Segments(ctx, st, prefix, scope.Stream())
	if len(got) != 4 || got[3].First != 26 || got[3].Last != 30 {
		t.Fatalf("%+v", got)
	}

	// Read back from the middle.
	var seqs []int64
	var paths []string
	err = ReadFrom(ctx, st, prefix, scope.Stream(), 8, func(r Record) error {
		seqs = append(seqs, r.Seq)
		paths = append(paths, r.Path)
		if r.Type != event.DocumentCreated || r.AuthID != "alice" || !strings.Contains(r.Event, `"specversion"`) {
			return fmt.Errorf("bad record %+v", r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) != 23 || seqs[0] != 8 || seqs[22] != 30 || paths[0] != "posts/p7" {
		t.Fatalf("%v %v", seqs, paths[:3])
	}
}

func TestArchiveInMemory(t *testing.T) { testArchive(t, &memStore{}, "archive") }

func TestArchiveOnS3(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	// One bucket for every run (each bucket costs SeaweedFS volumes); a
	// fresh prefix per run.
	s3 := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: "flyerbase-archive-test", AccessKey: key, SecretKey: secret})
	if err := s3.EnsureBucket(context.Background()); err != nil {
		t.Fatal(err)
	}
	testArchive(t, s3, fmt.Sprintf("run-%d", time.Now().UnixNano()))
}

func TestHighWaterStopsAtGap(t *testing.T) {
	segs := []Segment{{First: 1, Last: 10}, {First: 11, Last: 20}, {First: 31, Last: 40}}
	if hw := HighWater(segs); hw != 20 {
		t.Fatal(hw)
	}
	if _, ok := parseKey("x/date=2026-01-01/00000000000000000001-00000000000000000010.parquet"); !ok {
		t.Fatal("key not parsed")
	}
	for _, k := range []string{"x/_manifest.json", "x/10-1.parquet", "x/a-b.parquet"} {
		if _, ok := parseKey(k); ok {
			t.Errorf("%s parsed", k)
		}
	}
}
