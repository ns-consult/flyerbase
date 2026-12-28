package desk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// keeps is a Data API with documents that only grow in number, and what was asked of it.
type keeps struct {
	mu     sync.Mutex
	have   []string       // the documents' names, by when they were made
	hidden map[string]int // those that a query doesn't show yet, for so many queries
	asked  []string
	noSum  bool
	fails  bool
}

func (k *keeps) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var q dataapi.QueryRequest
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if k.fails {
		http.Error(w, "away", http.StatusServiceUnavailable)
		return
	}
	if r.URL.Path == "/v1/aggregate" {
		k.asked = append(k.asked, "count")
		if k.noSum {
			http.Error(w, "can't plan that", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(dataapi.AggregateResult{Result: map[string]any{"n": len(k.have)}})
		return
	}
	names := slices.Clone(k.have)
	if len(q.OrderBy) > 0 {
		k.asked = append(k.asked, "newest")
		slices.Reverse(names)
		names = names[:min(len(names), q.Limit)]
		q.Limit = 0
	} else {
		if q.StartAfter == "" {
			k.asked = append(k.asked, "all")
		}
		slices.Sort(names)
	}
	names = slices.DeleteFunc(names, func(n string) bool {
		k.hidden[n]--
		return k.hidden[n] >= 0
	})
	from := 0
	_, _ = fmt.Sscan(q.StartAfter, &from)
	var res dataapi.QueryResult
	for i := from; i < len(names) && (q.Limit == 0 || i < from+q.Limit); i++ {
		res.Documents = append(res.Documents, dataapi.Doc{Path: q.Collection + "/" + names[i]})
	}
	if q.Limit > 0 && from+q.Limit < len(names) {
		res.NextCursor = fmt.Sprint(from + q.Limit)
	}
	_ = json.NewEncoder(w).Encode(res)
}

// what was asked since the last look, in one line.
func (k *keeps) what() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := strings.Join(k.asked, " ")
	k.asked = nil
	return out
}

func (k *keeps) add(names ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.have = append(k.have, names...)
}

func TestKept(t *testing.T) {
	k := &keeps{hidden: map[string]int{}}
	for i := range 45 {
		k.add(fmt.Sprintf("m%02d", i))
	}
	srv := httptest.NewServer(k)
	defer srv.Close()
	c := Client{URL: srv.URL, Kept: &Kept{}}
	read := func(step, collection, asked string) {
		t.Helper()
		docs, err := c.OfProblem(context.Background(), collection, "p1")
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		want := slices.Clone(k.have)
		slices.Sort(want)
		var got []string
		for _, d := range docs {
			got = append(got, strings.TrimPrefix(d.Path, collection+"/"))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", step, got, want)
		}
		if a := k.what(); a != asked {
			t.Errorf("%s: asked for %q, want %q", step, a, asked)
		}
		clear(docs) // the list is the caller's own
	}
	read("the first time", "specs", "all")
	read("nothing new", "specs", "count")
	k.add("a", "z")
	read("two more, before and after the others", "specs", "count newest")
	read("nothing new since", "specs", "count")
	read("another collection", "cards", "all")
	k.add("late")
	k.hidden["late"] = 1
	read("a new one that the newest don't show", "specs", "count newest all")
	for i := range 11 {
		k.add(fmt.Sprintf("n%02d", i))
	}
	read("many more", "specs", "count all")
	k.have = k.have[1:]
	read("one fewer, which the rules don't let happen", "specs", "count all")
	k.noSum = true
	read("no count", "specs", "count all")
	read("documents that change", "tasks", "all")
	read("documents that change, again", "tasks", "all")
	c.Kept = nil
	read("a client that keeps none", "specs", "all")
}

// What it has kept is no answer while the Data API gives none.
func TestKeptWhileAway(t *testing.T) {
	k := &keeps{hidden: map[string]int{}, have: []string{"a"}}
	srv := httptest.NewServer(k)
	defer srv.Close()
	c := Client{URL: srv.URL, Kept: &Kept{}}
	if _, err := c.OfProblem(context.Background(), "specs", "p1"); err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.fails = true
	k.mu.Unlock()
	if docs, err := c.OfProblem(context.Background(), "specs", "p1"); err == nil {
		t.Errorf("got %d documents from a Data API that is away", len(docs))
	}
}

// Many who ask at once read a collection once, and somebody who gives up waits no longer.
func TestKeptAtOnce(t *testing.T) {
	k := &keeps{hidden: map[string]int{}, have: []string{"a", "b"}}
	in, gate := make(chan struct{}, 1), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case in <- struct{}{}:
			<-gate
		default:
		}
		k.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var open sync.Once
	defer open.Do(func() { close(gate) })
	c := Client{URL: srv.URL, Kept: &Kept{}}
	errs := make(chan error, 8)
	ask := func() {
		docs, err := c.OfProblem(context.Background(), "specs", "p1")
		if err == nil && len(docs) != 2 {
			err = fmt.Errorf("%d documents", len(docs))
		}
		errs <- err
	}
	go ask()
	for len(in) == 0 {
		select {
		case err := <-errs:
			t.Fatalf("it answered before the Data API did: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	for range 7 {
		go ask()
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.OfProblem(gone, "specs", "p1"); err == nil {
		t.Error("somebody who gave up got an answer")
	}
	open.Do(func() { close(gate) })
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if n := strings.Count(k.what(), "all"); n != 1 {
		t.Errorf("read all of it %d times, want once", n)
	}
}

// It lets go of what was used longest ago.
func TestKeptIsBounded(t *testing.T) {
	var k Kept
	first := k.set("specs/first")
	for i := range maxKept - 1 {
		k.set(fmt.Sprint(i))
	}
	if k.set("specs/first") != first {
		t.Fatal("it let go of one before there were too many")
	}
	k.set("one more")
	if len(k.sets) != maxKept || k.sets["0"] != nil || k.set("specs/first") != first {
		t.Errorf("it keeps %d, want %d without the one used longest ago", len(k.sets), maxKept)
	}
}
