package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/event"
)

// A handler that posts each paid invoice to a ledger outside Flyerbase, as
// docs/functions.md#posting-only-once has it: the amount to one account and,
// less a fee, to another. It is a process of its own, so that it can be killed.
const postingHandlerEnv = "FLYERBASE_TEST_POSTING_HANDLER"

type postingHandler struct {
	Addr, Ledger string
	Fee          int
	RandomKeys   bool // what the docs warn of
}

type posting struct {
	Account string `json:"account"`
	Cents   int    `json:"cents"`
}

func init() {
	conf := os.Getenv(postingHandlerEnv)
	if conf == "" {
		return
	}
	var h postingHandler
	if err := json.Unmarshal([]byte(conf), &h); err != nil {
		panic(err)
	}
	fmt.Fprintln(os.Stderr, http.ListenAndServe(h.Addr, http.HandlerFunc(h.serve))) //nolint:gosec // a test's process
	os.Exit(1)
}

func (h postingHandler) serve(w http.ResponseWriter, r *http.Request) {
	var data struct {
		New struct {
			Cents int `json:"cents"`
		} `json:"new"`
	}
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := r.Header.Get("Ce-Id")
	calls := []map[string]any{}
	for part, p := range map[string]posting{
		"debit":  {"customers", data.New.Cents},
		"credit": {"sales", data.New.Cents - h.Fee},
	} {
		if r.Header.Get(DryRunHeader) == "true" {
			calls = append(calls, map[string]any{"method": "POST", "address": h.Ledger, "body": p})
			continue
		}
		key := id + "-" + part
		if h.RandomKeys {
			key = event.NewID()
		}
		b, _ := json.Marshal(p)
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, h.Ledger, bytes.NewReader(b))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Event", id)
		res, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own ledger
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusCreated {
			http.Error(w, res.Status, http.StatusBadGateway)
			return
		}
	}
	if r.Header.Get(DryRunHeader) == "true" {
		w.Header().Set("Ce-Type", DryRunResultType)
		_ = json.NewEncoder(w).Encode(map[string]any{"writes": []any{}, "calls": calls})
	}
}

// pod runs a postingHandler and starts it again when it is gone.
type pod struct {
	mu    sync.Mutex
	cmd   *exec.Cmd
	kills int
}

func startPod(t *testing.T, h postingHandler) (*pod, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.Addr = l.Addr().String()
	_ = l.Close()
	conf, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	p, done := &pod{}, make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, os.Args[0])
			cmd.Env = append(os.Environ(), postingHandlerEnv+"="+string(conf))
			p.mu.Lock()
			err := cmd.Start()
			p.cmd = cmd
			p.mu.Unlock()
			if err != nil {
				t.Errorf("start the handler: %v", err)
				return
			}
			_ = cmd.Wait()
		}
	}()
	t.Cleanup(func() { stop(); <-done })
	eventually(t, "the handler", func() bool {
		c, err := net.Dial("tcp", h.Addr)
		if err != nil {
			return false
		}
		return c.Close() == nil
	})
	return p, "http://" + h.Addr
}

func (p *pod) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kills++
	_ = p.cmd.Process.Kill()
}

// ledger enters a posting once for each key, like a payment provider. It can
// have the handler killed when it has entered one, before it answers.
type ledger struct {
	*httptest.Server
	mu       sync.Mutex
	keys     map[string]bool
	entries  map[string][]posting // by event
	requests int
	entered  func(n int) // called without the lock
}

func newLedger(t *testing.T) *ledger {
	l := &ledger{keys: map[string]bool{}, entries: map[string][]posting{}}
	l.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p posting
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &p); err != nil {
			t.Errorf("posting %q: %v", b, err)
		}
		key, ev := r.Header.Get("Idempotency-Key"), r.Header.Get("Event")
		l.mu.Lock()
		l.requests++
		isNew := !l.keys[key]
		if isNew {
			l.keys[key] = true
			l.entries[ev] = append(l.entries[ev], p)
		}
		n, entered := len(l.keys), l.entered
		l.mu.Unlock()
		if isNew && entered != nil {
			entered(n)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(l.Close)
	return l
}

func (l *ledger) counts() (events, entries, requests int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries), len(l.keys), l.requests
}

// settled waits until every event is done at the named trigger's consumer.
func (f fixture) settled(t *testing.T, trigger string, events uint64) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		c, err := f.js.Consumer(context.Background(), scope.Stream(), trigger)
		if err == nil {
			if info, err := c.Info(context.Background()); err == nil && info.AckFloor.Stream >= events && info.NumPending == 0 && info.NumAckPending == 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s isn't done after a minute: %v", trigger, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The handler is killed right after the ledger has entered a posting, so that
// nobody knows of it, again and again, and the dispatcher stops in between.
// Later all events are delivered to a new consumer, and replayed from the
// archive to a version with another fee.
func TestPostsOnceThroughCrashesAndReplays(t *testing.T) {
	const invoices = 40
	f := setup(t)
	cents := map[string]int{}
	for i := range invoices {
		c := 100 + rand.IntN(100_000)
		cents[f.write(t, fmt.Sprintf("invoices/i%d", i), 0, map[string]any{"cents": c}).ID] = c
	}
	l := newLedger(t)
	p, url := startPod(t, postingHandler{Ledger: l.URL})
	l.entered = func(n int) {
		if n%5 == 0 {
			p.kill()
		}
	}
	// A handler that is starting takes nothing, so the attempts must outlast it.
	patient := func(tr *Trigger) {
		tr.MaxDeliver, tr.Backoff, tr.Timeout = 200, []time.Duration{50 * time.Millisecond}, time.Second
		tr.StartAt = time.Now().Add(-time.Hour)
	}
	tr := f.trigger(t, "ledger", "invoices/{id}", url, patient)
	if err := f.d.Apply(t.Context(), []Trigger{tr}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "some postings", func() bool { _, n, _ := l.counts(); return n > invoices/2 })
	f.d.Stop()
	d := &Dispatcher{JS: f.js, DeadLetterStream: f.d.DeadLetterStream, DeadLetterPrefix: f.d.DeadLetterPrefix}
	t.Cleanup(d.Stop)
	if err := d.Apply(t.Context(), []Trigger{tr}); err != nil {
		t.Fatal(err)
	}
	f.settled(t, "ledger", invoices)

	once := func(what string) (requests int) {
		t.Helper()
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(l.entries) != invoices {
			t.Errorf("%s: postings of %d events, want %d", what, len(l.entries), invoices)
		}
		for id, got := range l.entries {
			slices.SortFunc(got, func(a, b posting) int { return strings.Compare(a.Account, b.Account) })
			if want := []posting{{"customers", cents[id]}, {"sales", cents[id]}}; !slices.Equal(got, want) {
				t.Errorf("%s: %s posted %v, want %v", what, id, got, want)
			}
		}
		return l.requests
	}
	requests := once("after the crashes")
	p.mu.Lock()
	kills := p.kills
	p.mu.Unlock()
	if kills == 0 || requests <= 2*invoices {
		t.Fatalf("%d kills and %d requests for %d postings: nothing was in doubt", kills, requests, 2*invoices)
	}

	// Every event once more: a trigger with a new name that starts in the past.
	again := f.trigger(t, "ledger-again", "invoices/{id}", url, patient)
	if err := d.Apply(t.Context(), []Trigger{again}); err != nil {
		t.Fatal(err)
	}
	f.settled(t, "ledger-again", invoices)
	if n := once("after a second delivery of all"); n < requests+2*invoices {
		t.Fatalf("%d requests more, want %d: not all was delivered again", n-requests, 2*invoices)
	}

	// From the archive, after the stream has dropped the events.
	st := f.archived(t, invoices)
	_, _, before := l.counts()
	_, dearer := startPod(t, postingHandler{Ledger: l.URL, Fee: 5})
	rep, err := Replay{Trigger: tr, StableURL: url, CandidateURL: dearer, Archive: st, ArchivePrefix: "log", MaxExamples: invoices}.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Events != invoices || rep.Results[comparisonDiffer] != invoices || len(rep.Examples) != invoices {
		t.Fatalf("report %+v", rep)
	}
	for _, ex := range rep.Examples {
		was, is := fmt.Sprintf(`"account":"sales","cents":%d}`, cents[ex.EventID]), fmt.Sprintf(`"account":"sales","cents":%d}`, cents[ex.EventID]-5)
		if s, c := strings.Join(ex.Stable, " "), strings.Join(ex.Candidate, " "); !strings.Contains(s, was) || !strings.Contains(c, is) || strings.Contains(c, was) {
			t.Errorf("%s: %s and %s, want the amounts %s and %s", ex.EventID, s, c, was, is)
		}
	}
	if _, _, after := l.counts(); after != before {
		t.Errorf("the replay sent %d requests to the ledger", after-before)
	}
	once("after the replay")
}

// The control: with a random key at each delivery, a crash posts twice.
func TestRandomKeysPostTwice(t *testing.T) {
	f := setup(t)
	f.write(t, "invoices/i", 0, map[string]any{"cents": 100})
	l := newLedger(t)
	p, url := startPod(t, postingHandler{Ledger: l.URL, RandomKeys: true})
	l.entered = func(n int) {
		if n == 1 {
			p.kill()
		}
	}
	tr := f.trigger(t, "ledger", "invoices/{id}", url, func(tr *Trigger) {
		tr.MaxDeliver, tr.Backoff = 200, []time.Duration{50 * time.Millisecond}
		tr.StartAt = time.Now().Add(-time.Hour)
	})
	if err := f.d.Apply(t.Context(), []Trigger{tr}); err != nil {
		t.Fatal(err)
	}
	f.settled(t, "ledger", 1)
	if _, n, _ := l.counts(); n != 3 {
		t.Errorf("%d entries, want 3 for the 2 postings", n)
	}
}

// archived is an archive of the log up to sequence last, which the stream then
// drops.
func (f fixture) archived(t *testing.T, last uint64) *memArchive {
	t.Helper()
	st, segs := &memArchive{}, make(chan archive.Segment, last)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	a := &archive.Archiver{JS: f.js, Scope: scope, Store: st, Prefix: "log", MaxRecords: 3, MaxAge: 50 * time.Millisecond,
		OnSegment: func(s archive.Segment) { segs <- s }}
	go func() { done <- a.Run(ctx) }()
	for s := range segs {
		if s.Last >= last {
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
	return st
}
