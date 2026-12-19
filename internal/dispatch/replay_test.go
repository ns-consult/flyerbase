package dispatch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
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
