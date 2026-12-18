package dispatch

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rollout"
)

func TestKeyedSplitKeepsDocumentsTogether(t *testing.T) {
	f := setup(t)
	stable, cand := newFn(t), newFn(t)
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", stable.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	spec := rollout.Spec{ID: "ro-fn", Kind: rollout.KindFunction, Target: "fns/publisher", Stable: "p-1", Candidate: "p-2"}
	rt := Router{D: f.d, Resolve: func(rollout.Spec) ([]string, string, string, error) {
		return []string{"on-post"}, stable.srv.URL, cand.srv.URL, nil
	}}
	if err := rt.Route(context.Background(), spec, rollout.Traffic{Stable: "p-1", Candidate: "p-2", Weight: 50}); err != nil {
		t.Fatal(err)
	}
	const docs, each = 20, 3
	for i := range docs {
		for j := range each {
			f.write(t, fmt.Sprintf("posts/p%d", i), 0, map[string]any{"n": j})
		}
	}
	eventually(t, "all deliveries", func() bool { return len(stable.got())+len(cand.got()) == docs*each })
	seen := map[string]string{}
	count := func(fn *fn, name string) {
		for _, r := range fn.got() {
			doc := r.h.Get("Ce-Subject")
			if prev, ok := seen[doc]; ok && prev != name {
				t.Errorf("%s went to both revisions", doc)
			}
			seen[doc] = name
			if r.h.Get(DryRunHeader) != "" {
				t.Error("canary deliveries are real, not dry runs")
			}
		}
	}
	count(stable, "stable")
	count(cand, "candidate")
	if len(stable.got()) == 0 || len(cand.got()) == 0 {
		t.Errorf("a 50%% split should use both: stable %d, candidate %d", len(stable.got()), len(cand.got()))
	}

	// Promotion removes the split; the trigger's own URL serves again.
	if err := rt.Route(context.Background(), spec, rollout.Traffic{Weight: 100}); err != nil {
		t.Fatal(err)
	}
	if f.d.split("on-post") != nil {
		t.Fatal("split should be cleared")
	}
}

func TestMirrorSendsDryRuns(t *testing.T) {
	f := setup(t)
	stable, cand := newFn(t), newFn(t, 500, 500, 500) // a failing candidate must not affect delivery
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", stable.srv.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.d.SetSplit("on-post", &Split{Rollout: "ro", Traffic: rollout.Traffic{Stable: "a", Candidate: "b", Mirror: true},
		StableURL: stable.srv.URL, CandidateURL: cand.srv.URL})
	for i := range 3 {
		f.write(t, fmt.Sprintf("posts/m%d", i), 0, map[string]any{})
	}
	// Stable gets each event for real and once more as a dry run, for comparison.
	eventually(t, "mirrored deliveries", func() bool { return len(stable.got()) == 6 && len(cand.got()) == 3 })
	for _, r := range cand.got() {
		if r.h.Get(DryRunHeader) != "true" {
			t.Error("mirrored delivery lacks the dry-run marker")
		}
	}
	live := 0
	for _, r := range stable.got() {
		if r.h.Get(DryRunHeader) == "" {
			live++
		}
	}
	if live != 3 {
		t.Errorf("stable got %d real deliveries, want 3", live)
	}
	if dl := f.deadLetters(t, "on-post"); len(dl) != 0 {
		t.Errorf("shadow failures must not dead-letter: %d", len(dl))
	}
}

func TestKnativeResolver(t *testing.T) {
	f := setup(t)
	trs := []Trigger{
		f.trigger(t, "a", "posts/{id}", "http://publisher.fns.svc.cluster.local/events", nil),
		f.trigger(t, "b", "posts/{id}/comments/{c}", "http://publisher.fns.svc.cluster.local/events", nil),
		f.trigger(t, "c", "users/{id}", "http://other.fns.svc.cluster.local", nil),
	}
	if err := f.d.Apply(context.Background(), trs); err != nil {
		t.Fatal(err)
	}
	res := KnativeResolver(f.d, "current", "candidate")
	names, su, cu, err := res(rollout.Spec{Target: "fns/publisher"})
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 || !strings.HasPrefix(su, "http://current-publisher.fns.svc.cluster.local/events") ||
		cu != "http://candidate-publisher.fns.svc.cluster.local/events" {
		t.Fatalf("%v %s %s", names, su, cu)
	}
	if names, _, _, _ := res(rollout.Spec{Target: "fns/none"}); len(names) != 0 {
		t.Fatal(names)
	}
}

// dryRunFn answers dry runs with the writes body returns for the event.
func dryRunFn(t *testing.T, body func(subject string) string) (*httptest.Server, func() int) {
	var mu sync.Mutex
	dry := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get(DryRunHeader) != "true" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mu.Lock()
		dry++
		mu.Unlock()
		w.Header().Set("Ce-Type", DryRunResultType)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body(r.Header.Get("Ce-Subject")))
	}))
	t.Cleanup(srv.Close)
	return srv, func() int { mu.Lock(); defer mu.Unlock(); return dry }
}

func TestMirrorComparesDryRuns(t *testing.T) {
	f := setup(t)
	write := func(path string, extra string) string {
		return `{"writes":[{"method":"PATCH","path":"` + path + `","body":{"a":1,"b":2}}` + extra + `]}`
	}
	stable, stableDry := dryRunFn(t, func(s string) string { return write(s, "") })
	// The candidate writes the same, keys reordered, except for posts/m2,
	// where it also deletes something.
	cand, candDry := dryRunFn(t, func(s string) string {
		if strings.HasSuffix(s, "/m2") {
			return write(s, `,{"method":"DELETE","path":"x/1"}`)
		}
		return `{"writes":[{"body":{"b":2,"a":1},"path":"` + s + `","method":"PATCH"}]}`
	})
	var logs syncBuffer
	f.d.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	if err := f.d.Apply(context.Background(), []Trigger{f.trigger(t, "on-post", "posts/{id}", stable.URL, nil)}); err != nil {
		t.Fatal(err)
	}
	f.d.SetSplit("on-post", &Split{Rollout: "ro", Traffic: rollout.Traffic{Stable: "a", Candidate: "b", Mirror: true},
		StableURL: stable.URL, CandidateURL: cand.URL})
	for i := range 3 {
		f.write(t, fmt.Sprintf("posts/m%d", i), 0, map[string]any{})
	}
	eventually(t, "dry runs", func() bool { return stableDry() == 3 && candDry() == 3 })
	eventually(t, "one difference logged", func() bool { return strings.Count(logs.String(), "shadow writes differ") == 1 })
	if !strings.Contains(logs.String(), `x/1`) {
		t.Errorf("log should show the extra write: %s", logs.String())
	}
}

func TestCompareDryRuns(t *testing.T) {
	a := []byte(`{"writes":[{"method":"PUT","path":"a/1"},{"method":"PUT","path":"b/1"}]}`)
	reordered := []byte(`{"writes":[{"path":"b/1","method":"PUT"},{"method":"PUT","path":"a/1"}]}`)
	for name, tc := range map[string]struct {
		sRes, cRes outcome
		s, c       []byte
		want       string
	}{
		"same":                  {delivered, delivered, a, a, comparisonMatch},
		"order does not matter": {delivered, delivered, a, reordered, comparisonMatch},
		"no writes on both":     {delivered, delivered, []byte(`{"writes":[]}`), []byte(`{"writes":[]}`), comparisonMatch},
		"differ":                {delivered, delivered, a, []byte(`{"writes":[{"method":"PUT","path":"a/1"}]}`), comparisonDiffer},
		"old SDK answers 204":   {delivered, delivered, a, nil, comparisonUnsupported},
		"not a write list":      {delivered, delivered, []byte(`{"x":1}`), a, comparisonUnsupported},
		"candidate failed":      {delivered, retry, a, nil, comparisonFailed},
		"stable failed":         {permanent, delivered, nil, a, comparisonFailed},
	} {
		if got, _, _ := compareDryRuns(tc.sRes, tc.s, tc.cRes, tc.c); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent log writes.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
