package dispatch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// replayFn answers every dry run with the writes answer(subject) returns,
// or a plain 200 when answer returns "".
func replayFn(t *testing.T, answer func(subject string) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.Header.Get(DryRunHeader) != "true" {
			t.Error("replay must only send dry runs")
		}
		body := answer(r.Header.Get("Ce-Subject"))
		if body == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Ce-Type", DryRunResultType)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestReplayComparesRevisions(t *testing.T) {
	f := setup(t)
	for i := range 4 {
		f.write(t, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": i})
	}
	f.write(t, "users/u1", 0, map[string]any{}) // outside the trigger's filter

	writes := func(doc string) string {
		return `{"writes":[{"op":"set","path":"` + doc + `/summary","data":{"ok":true}}]}`
	}
	stable, sn := replayFn(t, writes)
	cand, cn := replayFn(t, func(s string) string {
		switch s {
		case "documents/posts/p2":
			return `{"writes":[{"op":"set","path":"elsewhere","data":{}}]}`
		case "documents/posts/p3":
			return "" // a revision without dry-run support
		}
		return writes(s)
	})

	tr := f.trigger(t, "on-post", "posts/{id}", "http://unused", nil)
	rep, err := Replay{JS: f.js, Trigger: tr, StableURL: stable.URL, CandidateURL: cand.URL}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Events != 4 || sn.Load() != 4 || cn.Load() != 4 {
		t.Fatalf("events %d, stable %d, candidate %d; want 4 each", rep.Events, sn.Load(), cn.Load())
	}
	if rep.Results["match"] != 2 || rep.Results["differ"] != 1 || rep.Results["unsupported"] != 1 {
		t.Fatalf("results %v", rep.Results)
	}
	if !rep.Differs() || len(rep.Examples) != 2 || rep.Examples[0].Subject != "documents/posts/p2" {
		t.Fatalf("examples %+v", rep.Examples)
	}
	if rep.Examples[0].Candidate[0] != `{"data":{},"op":"set","path":"elsewhere"}` {
		t.Errorf("candidate writes %v", rep.Examples[0].Candidate)
	}

	var md strings.Builder
	if err := rep.WriteMarkdown(&md, "Preview replay: on-post"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{ReplayCommentMarker, "Replayed 4 events", "| differ | 1 |", "elsewhere", "dry-run result"} {
		if !strings.Contains(md.String(), want) {
			t.Errorf("markdown lacks %q:\n%s", want, md.String())
		}
	}
}

func TestReplaySliceAndLimit(t *testing.T) {
	f := setup(t)
	for i := range 6 {
		f.write(t, fmt.Sprintf("posts/s%d", i), 0, map[string]any{})
	}
	same := func(string) string { return `{"writes":[]}` }
	stable, _ := replayFn(t, same)
	cand, _ := replayFn(t, same)
	tr := f.trigger(t, "on-post", "posts/{id}", "http://unused", nil)

	// The third write is stream sequence 3: start there and take two.
	rep, err := Replay{JS: f.js, Trigger: tr, StableURL: stable.URL, CandidateURL: cand.URL, FromSeq: 3, Limit: 2}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Events != 2 || rep.FirstSeq != 3 || rep.LastSeq != 4 || rep.Differs() {
		t.Fatalf("report %+v", rep)
	}

	// A type filter that nothing matches replays nothing, and says so.
	tr.Types = []string{event.DocumentDeleted}
	rep, err = Replay{JS: f.js, Trigger: tr, StableURL: stable.URL, CandidateURL: cand.URL}.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var md strings.Builder
	_ = rep.WriteMarkdown(&md, "t")
	if rep.Events != 0 || !strings.Contains(md.String(), "nothing was compared") {
		t.Fatalf("report %+v\n%s", rep, md.String())
	}
}

func TestReplayEmptyFilter(t *testing.T) {
	f := setup(t)
	stable, _ := replayFn(t, func(string) string { return "" })
	tr := f.trigger(t, "on-post", "posts/{id}", "http://unused", nil)
	rep, err := Replay{JS: f.js, Trigger: tr, StableURL: stable.URL, CandidateURL: stable.URL}.Run(context.Background())
	if err != nil || rep.Events != 0 {
		t.Fatalf("empty stream: %+v, %v", rep, err)
	}
}

// memArchive is an in-memory archive.Store.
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
	b, ok := m.objs[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return b, nil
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

func TestReplayFromArchive(t *testing.T) {
	f := setup(t)
	for i := range 5 {
		f.write(t, fmt.Sprintf("posts/a%d", i), 0, map[string]any{"n": i})
		f.write(t, fmt.Sprintf("users/u%d", i), 0, map[string]any{}) // outside the filter
	}
	// Archive all ten events in segments of three, then drop them from the
	// stream, as retention would.
	st := &memArchive{}
	segs := make(chan archive.Segment, 10)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	a := &archive.Archiver{JS: f.js, Scope: scope, Store: st, Prefix: "log", MaxRecords: 3, MaxAge: 50 * time.Millisecond,
		OnSegment: func(s archive.Segment) { segs <- s }}
	go func() { done <- a.Run(ctx) }()
	for s := range segs {
		if s.Last >= 10 {
			break
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stream, err := f.js.Stream(context.Background(), scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}

	var seen []string
	var mu sync.Mutex
	stable, _ := replayFn(t, func(s string) string {
		mu.Lock()
		seen = append(seen, s)
		mu.Unlock()
		return `{"writes":[]}`
	})
	cand, _ := replayFn(t, func(string) string { return `{"writes":[]}` })
	tr := f.trigger(t, "on-post", "posts/{id}", "http://unused", nil)
	r := Replay{Trigger: tr, StableURL: stable.URL, CandidateURL: cand.URL, Archive: st, ArchivePrefix: "log"}

	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Events != 5 || rep.Results["match"] != 5 || rep.FirstSeq != 1 || rep.LastSeq != 9 {
		t.Fatalf("report %+v", rep)
	}
	if len(seen) != 5 || seen[0] != "documents/posts/a0" || seen[4] != "documents/posts/a4" {
		t.Fatalf("stable saw %v", seen)
	}

	// From sequence 4 (users/u1), two events: posts/a2 and posts/a3.
	r.FromSeq, r.Limit = 4, 2
	rep, err = r.Run(context.Background())
	if err != nil || rep.Events != 2 || rep.FirstSeq != 5 || rep.LastSeq != 7 {
		t.Fatalf("slice %+v, %v", rep, err)
	}
	// A start time after every event replays nothing.
	r.FromSeq, r.Limit, r.FromTime = 0, 0, time.Now().Add(time.Hour)
	if rep, err = r.Run(context.Background()); err != nil || rep.Events != 0 {
		t.Fatalf("future start %+v, %v", rep, err)
	}
	var md strings.Builder
	r.FromTime = time.Time{}
	r.Limit = 1
	rep, _ = r.Run(context.Background())
	_ = rep.WriteMarkdown(&md, "t")
	if !strings.Contains(md.String(), "Replayed 1 event of") {
		t.Errorf("singular: %s", md.String())
	}
}
