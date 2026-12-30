package flyerbase_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func TestQueryAndBatch(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	db := flyerbase.New(url, token("qa"))
	posts := db.Collection("posts")

	b := db.Batch()
	for i := range 5 {
		p := post("qa")
		p["n"] = i
		b.Create(posts.Doc(fmt.Sprintf("q%d", i)), p)
	}
	r, err := b.Commit(ctx)
	if err != nil || len(r.Writes) != 5 || r.TransactionID == "" {
		t.Fatalf("batch %+v %v", r, err)
	}
	last := r.Writes[4].Version

	q := posts.Where(flyerbase.Where("owner", "==", "qa")).OrderBy("n", true).Limit(2).MinVersion(last)
	page, err := q.Get(ctx)
	if err != nil || len(page.Documents) != 2 || page.NextCursor == "" || page.ReadAt < last {
		t.Fatalf("page %+v %v", page, err)
	}
	if d := page.Documents[0]; !d.Exists || d.Path != "posts/q4" {
		t.Fatalf("first %+v", d)
	}
	all, err := q.All(ctx)
	if err != nil || len(all) != 5 || all[4].Path != "posts/q0" {
		t.Fatalf("all %d %v", len(all), err)
	}
	mine := func(n int) flyerbase.Filter {
		return flyerbase.And(flyerbase.Where("owner", "==", "qa"), flyerbase.Where("n", "==", n))
	}
	in, err := posts.Where(flyerbase.Or(mine(1), mine(3))).Limit(50).MinVersion(last).All(ctx)
	if err != nil || len(in) != 2 {
		t.Fatalf("or %d %v", len(in), err)
	}

	// One write that fails fails the whole batch.
	_, err = db.Batch().
		Update(posts.Doc("q0"), flyerbase.Data{"title": "x"}).
		Create(posts.Doc("q1"), post("qa")).
		Commit(ctx)
	if !errors.Is(err, flyerbase.ErrConflict) {
		t.Fatalf("batch with a failing create: %v", err)
	}
	if s, _ := posts.Doc("q0").Get(ctx); s.Data["title"] != "t" {
		t.Fatalf("q0 changed: %+v", s.Data)
	}
	_, err = db.Batch().Update(posts.Doc("q0"), flyerbase.Data{"title": "y"}, flyerbase.At(r.Writes[1].Version)).Commit(ctx)
	if !errors.Is(err, flyerbase.ErrConflict) {
		t.Fatalf("stale At: %v", err)
	}
	w, err := db.Batch().
		Update(posts.Doc("q0"), flyerbase.Data{"title": "y"}, flyerbase.At(r.Writes[0].Version), flyerbase.With(flyerbase.Increment("body", 10))).
		Delete(posts.Doc("q1")).
		Merge(posts.Doc("q9"), post("qa")).
		Commit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := posts.Doc("q0").Get(ctx, flyerbase.MinVersion(w.Writes[0].Version))
	if s.Data["title"] != "y" || s.Data["body"] != float64(10) {
		t.Fatalf("q0 after %+v", s.Data)
	}
	if s, _ := posts.Doc("q1").Get(ctx, flyerbase.MinVersion(w.Writes[1].Version)); s.Exists {
		t.Fatal("q1 not deleted")
	}
	if s, _ := posts.Doc("q9").Get(ctx, flyerbase.MinVersion(w.Writes[2].Version)); !s.Exists || s.Data["owner"] != "qa" {
		t.Fatalf("q9 not merged: %+v", s)
	}
}

func TestRunTransaction(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	db := flyerbase.New(url, token("tx"))
	ref := db.Doc("posts/counter")
	p := post("tx")
	p["body"] = 0
	c, err := ref.Create(ctx, p)
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent read-modify-writes: conflicts retry, none is lost.
	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	var mu sync.Mutex
	runs := 0
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
				mu.Lock()
				runs++
				mu.Unlock()
				s, err := tx.Get(ctx, ref, flyerbase.MinVersion(c.Version))
				if err != nil {
					return err
				}
				tx.Update(ref, flyerbase.Data{"body": s.Data["body"].(float64) + 1})
				return nil
			}, flyerbase.MaxAttempts(20))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var s *flyerbase.Snapshot
	_, err = db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
		var err error
		s, err = tx.Get(ctx, ref)
		if err != nil {
			return err
		}
		if _, err := tx.Get(ctx, db.Doc("posts/none")); err != nil {
			return err
		}
		return tx.Check(ctx)
	})
	if err != nil || s.Data["body"] != float64(workers) {
		t.Fatalf("n = %v (%d runs), %v", s.Data["body"], runs, err)
	}
	t.Logf("%d workers, %d runs", workers, runs)

	// An error from fn writes nothing and is returned as is.
	boom := errors.New("boom")
	_, err = db.RunTransaction(ctx, func(_ context.Context, tx *flyerbase.Tx) error {
		tx.Update(ref, flyerbase.Data{"body": -1})
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	_, err = db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
		tx.Delete(ref)
		_, err := tx.Get(ctx, ref)
		return err
	})
	if !errors.Is(err, flyerbase.ErrReadAfterWrite) {
		t.Fatal(err)
	}
	if s, _ := ref.Get(ctx); s.Data["body"] != float64(workers) {
		t.Fatalf("changed: %+v", s.Data)
	}
}

// behindTransport answers 503 for the first n reads of path that name a
// version, as the server does while its projection is behind the log.
type behindTransport struct {
	path string
	n    atomic.Int64
}

func (b *behindTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, b.path) && r.URL.Query().Has("minVersion") && b.n.Add(-1) >= 0 {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
			Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"error":"projection has not caught up"}`)),
		}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A retry reads at the version it lost to. When the projection does not
// catch up in time, that costs an attempt rather than the transaction.
func TestRunTransactionProjectionBehind(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	other := flyerbase.New(url, token("behind"))
	ref := other.Doc("posts/behind")
	c, err := ref.Create(ctx, post("behind"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ref.Get(ctx, flyerbase.MinVersion(c.Version)); err != nil {
		t.Fatal(err)
	}
	tr := &behindTransport{path: "/posts/behind"}
	db := flyerbase.New(url, token("behind"), flyerbase.WithHTTPClient(&http.Client{Transport: tr}))
	appendTitle := func(attempts int) (runs int, err error) {
		_, err = db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
			runs++
			s, err := tx.Get(ctx, db.Doc("posts/behind"))
			if err != nil {
				return fmt.Errorf("reading: %w", err)
			}
			if runs == 1 { // lose to a write made after the read
				if _, err := ref.Update(ctx, flyerbase.Data{"title": "other"}); err != nil {
					return err
				}
			}
			tx.Update(db.Doc("posts/behind"), flyerbase.Data{"title": s.Data["title"].(string) + "+1"})
			return nil
		}, flyerbase.MaxAttempts(attempts))
		return runs, err
	}

	tr.n.Store(2)
	if runs, err := appendTitle(5); err != nil || runs != 4 {
		t.Fatalf("%d runs, %v; want 4 runs and a commit", runs, err)
	}
	var s *flyerbase.Snapshot
	for range 100 {
		if s, err = ref.Get(ctx); err == nil && s.Data["title"] == "other+1" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || s.Data["title"] != "other+1" {
		t.Fatalf("title = %v, %v", s.Data["title"], err)
	}

	// It still ends after its attempts, with the read's error.
	tr.n.Store(100)
	var fe *flyerbase.Error
	if runs, err := appendTitle(3); runs != 3 || !errors.As(err, &fe) || fe.Status != http.StatusServiceUnavailable {
		t.Fatalf("%d runs, %v; want 3 runs and the read's 503", runs, err)
	}
}

// askedTransport writes down the documents it was asked for. With away set,
// that many of them get a 503.
type askedTransport struct {
	mu    sync.Mutex
	asked []string
	away  int
}

func (a *askedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet {
		a.mu.Lock()
		a.asked = append(a.asked, r.URL.Query().Get("consistency"))
		away := a.away > 0
		if away {
			a.away--
		}
		a.mu.Unlock()
		if away {
			w := httptest.NewRecorder()
			w.WriteHeader(http.StatusServiceUnavailable)
			return w.Result(), nil
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Transactions one after the other never lose to each other: each reads what
// the one before it wrote. A first read that the server's view isn't ready
// for runs again.
func TestRunTransactionReadsWhatWasCommitted(t *testing.T) {
	ctx := context.Background()
	tr := &askedTransport{}
	db := flyerbase.New(emulator(t), token("fresh"), flyerbase.WithHTTPClient(&http.Client{Transport: tr}))
	ref := db.Doc("posts/fresh")
	p := post("fresh")
	p["body"] = 0
	if _, err := ref.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	runs, last := 0, 0.0
	add := func(ctx context.Context, tx *flyerbase.Tx) error {
		runs++
		s, err := tx.Get(ctx, ref)
		if err != nil {
			return err
		}
		last = s.Data["body"].(float64) + 1
		tx.Update(ref, flyerbase.Data{"body": last})
		return nil
	}
	for range 20 {
		if _, err := db.RunTransaction(ctx, add); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 20 || last != 20 {
		t.Errorf("%d runs and %v at the end, want 20 and 20", runs, last)
	}
	tr.away = 2
	if _, err := db.RunTransaction(ctx, add); err != nil || runs != 23 || last != 21 {
		t.Errorf("behind twice: %d runs, %v at the end, %v; want 23 and 21", runs, last, err)
	}
	for _, c := range tr.asked {
		if c != "strong" {
			t.Errorf("a transaction read with consistency %q, want strong", c)
		}
	}
}
