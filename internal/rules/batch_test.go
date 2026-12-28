package rules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cedar-policy/cedar-go/types"
)

// countingLoader counts the loads of each entity.
type countingLoader struct {
	Loader
	n map[types.EntityUID]int
}

func (c countingLoader) Load(ctx context.Context, uid types.EntityUID) (*Loaded, error) {
	c.n[uid]++
	return c.Loader.Load(ctx, uid)
}

func getPost(user, post string) Request {
	return Request{Subject: Ref{Type: "User", ID: user}, Action: "get", Resource: Ref{Type: "Post", ID: post}}
}

// A batch answers as one call per request does, in order, and loads what
// the requests share once.
func TestEvaluateAll(t *testing.T) {
	e := engine(t)
	reqs := []Request{
		getPost("bob", "shared"), getPost("bob", "no-such-post"), getPost("bob", "shared"), getPost("no-such-user", "shared"),
	}
	var want []Decision
	for _, r := range reqs {
		d, err := e.Evaluate(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, d)
	}
	if !want[0].Allow || want[1].Allow || want[3].Allow {
		t.Fatalf("the requests must differ in their answer: %+v", want)
	}

	var calls atomic.Int32
	h := Handler(e)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	for name, all := range map[string]func(context.Context, []Request) ([]Decision, error){
		"engine": e.EvaluateAll, "client": (&Client{BaseURL: srv.URL}).EvaluateAll,
	} {
		loads := countingLoader{Loader: e.Loader, n: map[types.EntityUID]int{}}
		e.Loader = loads
		got, err := all(context.Background(), reqs)
		e.Loader = loads.Loader
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: %d decisions, %v", name, len(got), err)
		}
		for i := range got {
			if got[i].Allow != want[i].Allow || !reflect.DeepEqual(got[i].Reasons, want[i].Reasons) || got[i].ID == "" {
				t.Errorf("%s: request %d: %+v, one by one %+v", name, i, got[i], want[i])
			}
		}
		for uid, n := range loads.n {
			if n != 1 {
				t.Errorf("%s: loaded %s %d times", name, uid, n)
			}
		}
	}
	if calls.Load() != 1 {
		t.Errorf("the client made %d calls", calls.Load())
	}
}

// Nothing loaded for one batch is kept for the next.
func TestEvaluateAllReadsAgain(t *testing.T) {
	e := engine(t)
	loader := e.Loader
	reqs := []Request{getPost("bob", "shared")}
	if ds, err := e.EvaluateAll(context.Background(), reqs); err != nil || !ds[0].Allow {
		t.Fatalf("%+v %v", ds, err)
	}
	e.Loader = MapLoader{}
	if ds, err := e.EvaluateAll(context.Background(), reqs); err != nil || ds[0].Allow {
		t.Fatalf("a removed document still counts: %+v %v", ds, err)
	}
	e.Loader = loader
}

// Large batches go out in parts, and a request too large for a part alone.
func TestClientEvaluateAllParts(t *testing.T) {
	var batches []int
	var single int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := func(q authzenRequest) (a authzenResponse) {
			a.Decision, a.Context.ID = q.Resource.ID != "deny", q.Resource.ID
			return a
		}
		if r.URL.Path == "/access/v1/evaluation" {
			single++
			var q authzenRequest
			if decode(w, r, &q) {
				reply(w, answer(q))
			}
			return
		}
		var in struct{ Evaluations []authzenRequest }
		if !decode(w, r, &in) {
			return
		}
		batches = append(batches, len(in.Evaluations))
		out := []authzenResponse{}
		for _, q := range in.Evaluations {
			out = append(out, answer(q))
		}
		reply(w, map[string]any{"evaluations": out})
	}))
	defer srv.Close()

	var reqs []Request
	add := func(n int, id string, size int) {
		for range n {
			r := getPost("bob", id)
			r.Resource.Properties = map[string]any{"body": strings.Repeat("x", size)}
			reqs = append(reqs, r)
		}
	}
	add(maxBatch, "a", 1)
	add(1, "deny", 1)
	add(1, "huge", maxBatchBytes+1)
	add(2, "big", maxBatchBytes*2/3)
	ds, err := (&Client{BaseURL: srv.URL}).EvaluateAll(context.Background(), reqs)
	if err != nil || len(ds) != len(reqs) {
		t.Fatalf("%d decisions, %v", len(ds), err)
	}
	for i, d := range ds {
		if id := reqs[i].Resource.ID; d.ID != id || d.Allow != (id != "deny") {
			t.Fatalf("answer %d is for %s, not %s", i, d.ID, id)
		}
	}
	if want := []int{maxBatch, 1, 1, 1}; !reflect.DeepEqual(batches, want) || single != 1 {
		t.Errorf("batches %v and %d alone, want %v and 1", batches, single, want)
	}
}

// Fewer answers than requests are no decision.
func TestClientEvaluateAllShortAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"evaluations": []any{map[string]any{"decision": true}}})
	}))
	defer srv.Close()
	if ds, err := (&Client{BaseURL: srv.URL}).EvaluateAll(context.Background(), []Request{getPost("bob", "a"), getPost("bob", "b")}); err == nil {
		t.Fatalf("%+v", ds)
	}
}

func TestClientEvaluateAllBadInput(t *testing.T) {
	srv := httptest.NewServer(Handler(engine(t)))
	defer srv.Close()
	bad := getPost("bob", "shared")
	bad.Action = "no-such-action"
	_, err := (&Client{BaseURL: srv.URL}).EvaluateAll(context.Background(), []Request{getPost("bob", "shared"), bad})
	if !errors.Is(err, ErrBadInput) {
		t.Fatal(err)
	}
}
