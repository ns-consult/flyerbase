package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

var writeOnceKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

type writeOnceReq struct {
	Method  string
	Path    string
	Headers http.Header
	RawBody []byte
	Body    map[string]any
	Key     string
	At      time.Time
}

type writeOnceServer struct {
	mu      sync.Mutex
	reqs    []writeOnceReq
	handler func(w http.ResponseWriter, r *http.Request, rec writeOnceReq, attempt int)
}

func (s *writeOnceServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" && body != nil {
		if bk, ok := body["idempotencyKey"].(string); ok {
			key = bk
		}
	}
	rec := writeOnceReq{
		Method:  r.Method,
		Path:    r.URL.RequestURI(),
		Headers: r.Header.Clone(),
		RawBody: raw,
		Body:    body,
		Key:     key,
		At:      time.Now(),
	}
	s.mu.Lock()
	s.reqs = append(s.reqs, rec)
	n := len(s.reqs)
	h := s.handler
	s.mu.Unlock()
	if h != nil {
		h(w, r, rec, n)
		return
	}
	writeOnceReplyOK(w, rec, int64(n))
}

func (s *writeOnceServer) recorded() []writeOnceReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]writeOnceReq, len(s.reqs))
	copy(out, s.reqs)
	return out
}

func (s *writeOnceServer) reset() {
	s.mu.Lock()
	s.reqs = nil
	s.mu.Unlock()
}

func writeOnceReplyOK(w http.ResponseWriter, rec writeOnceReq, ver int64) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case rec.Path == "/v1/batch" || rec.Path == "/v1/transactions/commit":
		var writes []map[string]any
		if raw, ok := rec.Body["writes"].([]any); ok {
			for i, item := range raw {
				m, _ := item.(map[string]any)
				p, _ := m["path"].(string)
				writes = append(writes, map[string]any{
					"path":    p,
					"version": ver + int64(i),
					"eventId": fmt.Sprintf("ev-%d-%d", ver, i),
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"writes": writes})
	case rec.Method == http.MethodGet && strings.HasPrefix(rec.Path, "/v1/documents/"):
		p := strings.TrimPrefix(strings.Split(rec.Path, "?")[0], "/v1/documents/")
		_ = json.NewEncoder(w).Encode(map[string]any{"path": p, "data": map[string]any{"n": 1}, "version": ver})
	default:
		p := strings.TrimPrefix(strings.Split(rec.Path, "?")[0], "/v1/documents/")
		status := http.StatusOK
		if rec.Method == http.MethodPost {
			status = http.StatusCreated
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"path":    p,
			"version": ver,
			"eventId": fmt.Sprintf("ev-%d", ver),
		})
	}
}

func writeOnceReplyUnknown(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusGatewayTimeout)
	_, _ = w.Write([]byte(`{"error":"write outcome unknown","outcome":"unknown"}`))
}

func writeOnceWord(prefix string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 5+rand.IntN(4))
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return prefix + string(b)
}

type writeOnceRT struct {
	fn func(req *http.Request) (*http.Response, error)
}

func (rt writeOnceRT) RoundTrip(req *http.Request) (*http.Response, error) { return rt.fn(req) }

func writeOnceHTTPResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

type writeOnceBrokenReader struct {
	prefix []byte
	done   bool
}

func (r *writeOnceBrokenReader) Read(p []byte) (int, error) {
	if !r.done && len(r.prefix) > 0 {
		r.done = true
		n := copy(p, r.prefix)
		return n, nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (r *writeOnceBrokenReader) Close() error { return nil }

func TestWriteOnceRandomKeyEveryWrite(t *testing.T) {
	srv := &writeOnceServer{}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// Test both an authenticated client and an anonymous client (no token),
	// which requires random keys to be at least 32 characters.
	clients := []*flyerbase.Client{
		flyerbase.New(ts.URL, flyerbase.StaticToken(writeOnceWord("tok_"))),
		flyerbase.New(ts.URL, nil),
	}
	for ci, db := range clients {
		docPath := "orders/" + writeOnceWord("d_")
		ops := []struct {
			name string
			run  func(ctx context.Context) error
		}{
			{"Create", func(ctx context.Context) error {
				_, err := db.Doc(docPath).Create(ctx, flyerbase.Data{"n": 1})
				return err
			}},
			{"Set", func(ctx context.Context) error {
				_, err := db.Doc(docPath).Set(ctx, flyerbase.Data{"n": 2})
				return err
			}},
			{"Update", func(ctx context.Context) error {
				_, err := db.Doc(docPath).Update(ctx, flyerbase.Data{"n": 3})
				return err
			}},
			{"Delete", func(ctx context.Context) error {
				_, err := db.Doc(docPath).Delete(ctx)
				return err
			}},
			{"Batch", func(ctx context.Context) error {
				_, err := db.Batch().Set(db.Doc(docPath), flyerbase.Data{"n": 4}).Commit(ctx)
				return err
			}},
			{"Transaction", func(ctx context.Context) error {
				_, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
					if _, err := tx.Get(ctx, db.Doc(docPath)); err != nil {
						return err
					}
					tx.Set(db.Doc(docPath), flyerbase.Data{"n": 5})
					return nil
				})
				return err
			}},
		}

		for _, op := range ops {
			srv.reset()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			if err := op.run(ctx); err != nil {
				cancel()
				t.Fatalf("client %d %s #1 failed: %v", ci, op.name, err)
			}
			reqs1 := srv.recorded()
			w1 := reqs1[len(reqs1)-1]
			srv.reset()
			if err := op.run(ctx); err != nil {
				cancel()
				t.Fatalf("client %d %s #2 failed: %v", ci, op.name, err)
			}
			cancel()
			reqs2 := srv.recorded()
			w2 := reqs2[len(reqs2)-1]

			for idx, k := range []string{w1.Key, w2.Key} {
				if len(k) < 32 || !writeOnceKeyRe.MatchString(k) {
					t.Errorf("client %d %s #%d: random key %q must be 32..100 chars matching %s", ci, op.name, idx+1, k, writeOnceKeyRe)
				}
			}
			if w1.Key == w2.Key {
				t.Errorf("client %d %s: two separate writes reused the same key %q", ci, op.name, w1.Key)
			}
		}
	}
}

func TestWriteOnceRetryOnBrokenConnection(t *testing.T) {
	tok := writeOnceWord("tok_")
	docPath := "orders/" + writeOnceWord("b_")
	wantVer := int64(10 + rand.IntN(90))
	var failCount atomic.Int64

	srv := &writeOnceServer{}
	srv.handler = func(w http.ResponseWriter, _ *http.Request, rec writeOnceReq, _ int) {
		if rec.Method == http.MethodGet {
			writeOnceReplyOK(w, rec, 1)
			return
		}
		if failCount.Add(-1) >= 0 {
			// Break the connection before the answer arrives.
			panic(http.ErrAbortHandler)
		}
		writeOnceReplyOK(w, rec, wantVer)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken(tok))

	for _, drops := range []int{1, 2} {
		ops := []struct {
			name string
			run  func(ctx context.Context) (int64, int, error)
		}{
			{"Create", func(ctx context.Context) (int64, int, error) {
				r, err := db.Doc(docPath).Create(ctx, flyerbase.Data{"item": "book"})
				if err != nil {
					return 0, 0, err
				}
				return r.Version, 0, nil
			}},
			{"Set", func(ctx context.Context) (int64, int, error) {
				r, err := db.Doc(docPath).Set(ctx, flyerbase.Data{"item": "pen"}, flyerbase.IfVersion(2))
				if err != nil {
					return 0, 0, err
				}
				return r.Version, 0, nil
			}},
			{"Update", func(ctx context.Context) (int64, int, error) {
				r, err := db.Doc(docPath).Update(ctx, flyerbase.Data{"qty": 3}, flyerbase.IfVersion(2))
				if err != nil {
					return 0, 0, err
				}
				return r.Version, 0, nil
			}},
			{"Delete", func(ctx context.Context) (int64, int, error) {
				r, err := db.Doc(docPath).Delete(ctx, flyerbase.IfVersion(2))
				if err != nil {
					return 0, 0, err
				}
				return r.Version, 0, nil
			}},
			{"Batch", func(ctx context.Context) (int64, int, error) {
				r, err := db.Batch().Update(db.Doc(docPath), flyerbase.Data{"qty": 4}).Commit(ctx)
				if err != nil {
					return 0, 0, err
				}
				return r.Writes[0].Version, 0, nil
			}},
			{"Transaction", func(ctx context.Context) (int64, int, error) {
				fnCalls := 0
				r, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
					fnCalls++
					if _, err := tx.Get(ctx, db.Doc(docPath)); err != nil {
						return err
					}
					tx.Update(db.Doc(docPath), flyerbase.Data{"qty": 5})
					return nil
				})
				if err != nil {
					return 0, fnCalls, err
				}
				return r.Writes[0].Version, fnCalls, nil
			}},
		}

		for _, op := range ops {
			srv.reset()
			failCount.Store(int64(drops))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			ver, fnCalls, err := op.run(ctx)
			cancel()
			if err != nil {
				t.Fatalf("%s (%d drops): unexpected error: %v", op.name, drops, err)
			}
			if ver != wantVer {
				t.Errorf("%s (%d drops): version=%d, want %d", op.name, drops, ver, wantVer)
			}
			if op.name == "Transaction" && fnCalls != 1 {
				t.Errorf("Transaction (%d drops): fn ran %d times, want 1 (commit must retry without re-running fn)", drops, fnCalls)
			}
			var writes []writeOnceReq
			for _, rec := range srv.recorded() {
				if rec.Method != http.MethodGet {
					writes = append(writes, rec)
				}
			}
			if len(writes) != drops+1 {
				t.Fatalf("%s (%d drops): got %d write attempts, want %d", op.name, drops, len(writes), drops+1)
			}
			first := writes[0]
			if first.Key == "" {
				t.Fatalf("%s (%d drops): missing idempotency key", op.name, drops)
			}
			for i := 1; i < len(writes); i++ {
				if writes[i].Key != first.Key {
					t.Errorf("%s attempt %d: key %q != first key %q", op.name, i+1, writes[i].Key, first.Key)
				}
				if writes[i].Method != first.Method || writes[i].Path != first.Path {
					t.Errorf("%s attempt %d: %s %s != %s %s", op.name, i+1, writes[i].Method, writes[i].Path, first.Method, first.Path)
				}
				if !bytes.Equal(writes[i].RawBody, first.RawBody) {
					t.Errorf("%s attempt %d: body %q != first body %q", op.name, i+1, writes[i].RawBody, first.RawBody)
				}
				if writes[i].Headers.Get("If-Match") != first.Headers.Get("If-Match") {
					t.Errorf("%s attempt %d: If-Match %q != %q", op.name, i+1, writes[i].Headers.Get("If-Match"), first.Headers.Get("If-Match"))
				}
				if writes[i].Headers.Get("Authorization") != "Bearer "+tok {
					t.Errorf("%s attempt %d: Authorization=%q, want Bearer %s", op.name, i+1, writes[i].Headers.Get("Authorization"), tok)
				}
			}
		}
	}
}

func TestWriteOnceRetryOnUnknownOutcome504(t *testing.T) {
	docPath := "orders/" + writeOnceWord("u_")
	wantVer := int64(20 + rand.IntN(80))
	var remaining atomic.Int64

	srv := &writeOnceServer{}
	srv.handler = func(w http.ResponseWriter, _ *http.Request, rec writeOnceReq, _ int) {
		if rec.Method == http.MethodGet {
			writeOnceReplyOK(w, rec, 1)
			return
		}
		if remaining.Add(-1) >= 0 {
			writeOnceReplyUnknown(w)
			return
		}
		writeOnceReplyOK(w, rec, wantVer)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken(writeOnceWord("tok_")))

	ops := []struct {
		name string
		run  func(ctx context.Context) (int64, int, error)
	}{
		{"Create", func(ctx context.Context) (int64, int, error) {
			r, err := db.Doc(docPath).Create(ctx, flyerbase.Data{"k": "v"})
			if err != nil {
				return 0, 0, err
			}
			return r.Version, 0, nil
		}},
		{"Set", func(ctx context.Context) (int64, int, error) {
			r, err := db.Doc(docPath).Set(ctx, flyerbase.Data{"k": "v"})
			if err != nil {
				return 0, 0, err
			}
			return r.Version, 0, nil
		}},
		{"Update", func(ctx context.Context) (int64, int, error) {
			r, err := db.Doc(docPath).Update(ctx, flyerbase.Data{"k": "v"})
			if err != nil {
				return 0, 0, err
			}
			return r.Version, 0, nil
		}},
		{"Delete", func(ctx context.Context) (int64, int, error) {
			r, err := db.Doc(docPath).Delete(ctx)
			if err != nil {
				return 0, 0, err
			}
			return r.Version, 0, nil
		}},
		{"Batch", func(ctx context.Context) (int64, int, error) {
			r, err := db.Batch().Set(db.Doc(docPath), flyerbase.Data{"k": "v"}).Commit(ctx)
			if err != nil {
				return 0, 0, err
			}
			return r.Writes[0].Version, 0, nil
		}},
		{"Transaction", func(ctx context.Context) (int64, int, error) {
			fnCalls := 0
			r, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
				fnCalls++
				if _, err := tx.Get(ctx, db.Doc(docPath)); err != nil {
					return err
				}
				tx.Set(db.Doc(docPath), flyerbase.Data{"k": "v"})
				return nil
			})
			if err != nil {
				return 0, fnCalls, err
			}
			return r.Writes[0].Version, fnCalls, nil
		}},
	}

	for _, op := range ops {
		srv.reset()
		remaining.Store(2)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		ver, fnCalls, err := op.run(ctx)
		cancel()
		if err != nil {
			t.Fatalf("%s: unexpected error after 2 unknown-outcome 504s: %v", op.name, err)
		}
		if ver != wantVer {
			t.Errorf("%s: version=%d, want %d", op.name, ver, wantVer)
		}
		if op.name == "Transaction" && fnCalls != 1 {
			t.Errorf("Transaction: fn ran %d times, want 1", fnCalls)
		}
		var writes []writeOnceReq
		for _, rec := range srv.recorded() {
			if rec.Method != http.MethodGet {
				writes = append(writes, rec)
			}
		}
		if len(writes) != 3 {
			t.Fatalf("%s: got %d write attempts, want 3", op.name, len(writes))
		}
		if writes[0].Key == "" || writes[1].Key != writes[0].Key || writes[2].Key != writes[0].Key {
			t.Errorf("%s: keys across attempts = %q, %q, %q", op.name, writes[0].Key, writes[1].Key, writes[2].Key)
		}
		if !bytes.Equal(writes[0].RawBody, writes[2].RawBody) {
			t.Errorf("%s: body changed on retry: %q vs %q", op.name, writes[0].RawBody, writes[2].RawBody)
		}
	}
}

func TestWriteOnceMaxTwoRetriesAndUnknownError(t *testing.T) {
	for _, mode := range []string{"unknown-504", "truncated-body", "conn-reset"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var times []time.Time
				var keys []string
				rt := writeOnceRT{fn: func(req *http.Request) (*http.Response, error) {
					times = append(times, time.Now())
					keys = append(keys, req.Header.Get("Idempotency-Key"))
					if req.Body != nil {
						_, _ = io.ReadAll(req.Body)
					}
					switch mode {
					case "unknown-504":
						return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"outcome unknown","outcome":"unknown"}`), nil
					case "truncated-body":
						return &http.Response{
							StatusCode: http.StatusOK,
							Status:     "200 OK",
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       &writeOnceBrokenReader{prefix: []byte(`{"path":"orders/1"`)},
						}, nil
					default:
						return nil, io.ErrUnexpectedEOF
					}
				}}
				db := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
				_, err := db.Doc("orders/x").Set(t.Context(), flyerbase.Data{"n": 1})
				if err == nil {
					t.Fatal("expected error when all attempts stay unknown, got nil")
				}
				if !errors.Is(err, flyerbase.ErrUnknownOutcome) {
					t.Errorf("err = %v, want errors.Is(err, flyerbase.ErrUnknownOutcome)", err)
				}
				if !strings.Contains(strings.ToLower(err.Error()), "unknown") {
					t.Errorf("err.Error() = %q, want it to say the outcome is unknown", err.Error())
				}
				if len(times) != 3 {
					t.Fatalf("attempts = %d, want exactly 3 (initial try + 2 retries)", len(times))
				}
				if keys[0] == "" || keys[1] != keys[0] || keys[2] != keys[0] {
					t.Errorf("keys = %v, want one identical non-empty key on all 3 attempts", keys)
				}
				if times[1].Sub(times[0]) <= 0 || times[2].Sub(times[1]) <= 0 {
					t.Errorf("expected a pause before each retry; attempt times = %v", times)
				}
			})
		})
	}
	t.Run("batch-and-transaction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var batchCalls, txCommitCalls, txFnCalls int
			rt := writeOnceRT{fn: func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_, _ = io.ReadAll(req.Body)
				}
				if req.Method == http.MethodGet {
					return writeOnceHTTPResp(http.StatusOK, `{"path":"orders/bt","data":{"n":1},"version":1}`), nil
				}
				switch req.URL.Path {
				case "/v1/batch":
					batchCalls++
				case "/v1/transactions/commit":
					txCommitCalls++
				}
				return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"outcome unknown","outcome":"unknown"}`), nil
			}}
			db := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
			_, err := db.Batch().Set(db.Doc("orders/bt"), flyerbase.Data{"n": 1}).Commit(t.Context())
			if !errors.Is(err, flyerbase.ErrUnknownOutcome) || batchCalls != 3 {
				t.Errorf("Batch: calls=%d err=%v, want 3 calls and ErrUnknownOutcome", batchCalls, err)
			}
			_, err = db.RunTransaction(t.Context(), func(ctx context.Context, tx *flyerbase.Tx) error {
				txFnCalls++
				if _, err := tx.Get(ctx, db.Doc("orders/bt")); err != nil {
					return err
				}
				tx.Set(db.Doc("orders/bt"), flyerbase.Data{"n": 2})
				return nil
			})
			if !errors.Is(err, flyerbase.ErrUnknownOutcome) || txCommitCalls != 3 || txFnCalls != 1 {
				t.Errorf("Transaction: fnCalls=%d commitCalls=%d err=%v, want fn=1 commits=3 and ErrUnknownOutcome", txFnCalls, txCommitCalls, err)
			}
		})
	})
}

func TestWriteOnceCustomIdempotencyKey(t *testing.T) {
	srv := &writeOnceServer{}
	var remaining atomic.Int64
	srv.handler = func(w http.ResponseWriter, _ *http.Request, rec writeOnceReq, _ int) {
		if remaining.Add(-1) >= 0 {
			writeOnceReplyUnknown(w)
			return
		}
		writeOnceReplyOK(w, rec, 42)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken(writeOnceWord("tok_")))

	keys := []string{
		"a",                         // minimum length: 1
		"order-42:v1_2.a",           // every allowed character class
		strings.Repeat("K", 100),    // exact maximum length: 100
		writeOnceWord("custom-42-"), // randomized
	}

	for i, key := range keys {
		docPath := "orders/" + writeOnceWord("c_")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		srv.reset()
		remaining.Store(1)
		var err error
		switch i % 4 {
		case 0:
			_, err = db.Doc(docPath).Create(ctx, flyerbase.Data{"n": i}, flyerbase.IdempotencyKey(key))
		case 1:
			_, err = db.Doc(docPath).Set(ctx, flyerbase.Data{"n": i}, flyerbase.IfVersion(3), flyerbase.IdempotencyKey(key))
		case 2:
			_, err = db.Doc(docPath).Update(ctx, flyerbase.Data{"n": i}, flyerbase.IdempotencyKey(key), flyerbase.IfVersion(3))
		case 3:
			_, err = db.Doc(docPath).Delete(ctx, flyerbase.IfVersion(3), flyerbase.IdempotencyKey(key))
		}
		cancel()
		if err != nil {
			t.Fatalf("key %q (len %d): unexpected error: %v", key, len(key), err)
		}
		reqs := srv.recorded()
		if len(reqs) != 2 {
			t.Fatalf("key %q: got %d attempts, want 2", key, len(reqs))
		}
		if reqs[0].Key != key || reqs[1].Key != key {
			t.Errorf("key %q: sent %q then %q", key, reqs[0].Key, reqs[1].Key)
		}
	}
}

func TestWriteOnceRejectsInvalidKeys(t *testing.T) {
	srv := &writeOnceServer{}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken(writeOnceWord("tok_")))

	badKeys := []string{
		"",
		strings.Repeat("x", 101), // 1 over the 100-char limit
		"order 42",
		"order/42",
		"order\n42",
		"order\r\n42",
		"order-€",
		"order-緑",
		"a;b",
		"a?b",
		"a@b",
		"a\x00b",
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ref := db.Doc("orders/bad")
	for _, bad := range badKeys {
		for _, call := range []struct {
			name string
			fn   func() error
		}{
			{"Create", func() error {
				_, err := ref.Create(ctx, flyerbase.Data{"n": 1}, flyerbase.IdempotencyKey(bad))
				return err
			}},
			{"Set", func() error {
				_, err := ref.Set(ctx, flyerbase.Data{"n": 1}, flyerbase.IdempotencyKey(bad))
				return err
			}},
			{"Update", func() error {
				_, err := ref.Update(ctx, flyerbase.Data{"n": 1}, flyerbase.IdempotencyKey(bad))
				return err
			}},
			{"Delete", func() error { _, err := ref.Delete(ctx, flyerbase.IdempotencyKey(bad)); return err }},
		} {
			err := call.fn()
			if err == nil {
				t.Errorf("%s accepted invalid key %q", call.name, bad)
			}
			if errors.Is(err, flyerbase.ErrUnknownOutcome) {
				t.Errorf("%s invalid key %q returned ErrUnknownOutcome: %v", call.name, bad, err)
			}
		}
	}
	if got := srv.recorded(); len(got) != 0 {
		t.Errorf("invalid keys sent %d HTTP requests, want 0", len(got))
	}
}

func TestWriteOnceFinalErrorsNeverRetried(t *testing.T) {
	docPath := "orders/" + writeOnceWord("f_")
	cases := []struct {
		name     string
		status   int
		body     string
		sentinel error
	}{
		{"400 bad request", http.StatusBadRequest, `{"error":"bad input"}`, nil},
		{"401 unauthenticated", http.StatusUnauthorized, `{"error":"no token"}`, flyerbase.ErrUnauthenticated},
		{"403 forbidden", http.StatusForbidden, `{"error":"denied"}`, flyerbase.ErrPermissionDenied},
		{"404 not found", http.StatusNotFound, `{"error":"missing"}`, flyerbase.ErrNotFound},
		{"409 conflict", http.StatusConflict, `{"error":"version conflict","path":"` + docPath + `","version":9}`, flyerbase.ErrConflict},
		{"412 precondition failed", http.StatusPreconditionFailed, `{"error":"version mismatch","path":"` + docPath + `","version":9}`, flyerbase.ErrConflict},
		{"422 unprocessable", http.StatusUnprocessableEntity, `{"error":"invalid"}`, nil},
		{"429 rate limited", http.StatusTooManyRequests, `{"error":"too many"}`, nil},
		{"503 with unknown field is still final", http.StatusServiceUnavailable, `{"error":"unavailable","outcome":"unknown"}`, nil},
		{"500 internal error", http.StatusInternalServerError, `{"error":"boom"}`, nil},
		{"502 bad gateway", http.StatusBadGateway, `{"error":"bad gw"}`, nil},
		{"503 unavailable", http.StatusServiceUnavailable, `{"error":"busy"}`, nil},
		{"504 plain timeout without unknown outcome", http.StatusGatewayTimeout, `{"error":"request timed out"}`, nil},
		{"504 error mentions unknown without outcome field", http.StatusGatewayTimeout, `{"error":"unknown upstream timeout"}`, nil},
		{"504 non-unknown outcome", http.StatusGatewayTimeout, `{"error":"timed out","outcome":"failed"}`, nil},
		{"504 empty body", http.StatusGatewayTimeout, ``, nil},
	}

	var mu sync.Mutex
	var curStatus int
	var curBody string
	srv := &writeOnceServer{
		handler: func(w http.ResponseWriter, _ *http.Request, _ writeOnceReq, _ int) {
			mu.Lock()
			st, bd := curStatus, curBody
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			_, _ = w.Write([]byte(bd))
		},
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken(writeOnceWord("tok_")))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, tc := range cases {
		mu.Lock()
		curStatus, curBody = tc.status, tc.body
		mu.Unlock()
		for _, op := range []struct {
			name string
			run  func() error
		}{
			{"Create", func() error { _, err := db.Doc(docPath).Create(ctx, flyerbase.Data{"n": 1}); return err }},
			{"Set", func() error { _, err := db.Doc(docPath).Set(ctx, flyerbase.Data{"n": 1}); return err }},
			{"Update", func() error { _, err := db.Doc(docPath).Update(ctx, flyerbase.Data{"n": 1}); return err }},
			{"Delete", func() error { _, err := db.Doc(docPath).Delete(ctx); return err }},
			{"Batch", func() error {
				_, err := db.Batch().Set(db.Doc(docPath), flyerbase.Data{"n": 1}).Commit(ctx)
				return err
			}},
		} {
			srv.reset()
			err := op.run()
			if err == nil {
				t.Fatalf("%s %s: expected error, got nil", tc.name, op.name)
			}
			if n := len(srv.recorded()); n != 1 {
				t.Errorf("%s %s: sent %d requests, want 1 (final error must never be retried)", tc.name, op.name, n)
			}
			if errors.Is(err, flyerbase.ErrUnknownOutcome) {
				t.Errorf("%s %s: final error matched ErrUnknownOutcome: %v", tc.name, op.name, err)
			}
			if errors.Is(tc.sentinel, flyerbase.ErrConflict) {
				var detail *flyerbase.Error
				if !errors.As(err, &detail) || detail.Path != docPath || detail.Version != 9 {
					t.Errorf("%s %s: conflict should retain the document path and current version: %v", tc.name, op.name, err)
				}
			}
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Errorf("%s %s: err %v does not match sentinel %v", tc.name, op.name, err, tc.sentinel)
			}
		}
	}

	// RunTransaction on 409 Conflict re-runs fn and uses a fresh key on the new attempt.
	var commitKeys []string
	txAttempt := 0
	srv.mu.Lock()
	srv.handler = func(w http.ResponseWriter, _ *http.Request, rec writeOnceReq, _ int) {
		mu.Lock()
		attempt := txAttempt
		if rec.Method == http.MethodGet {
			mu.Unlock()
			writeOnceReplyOK(w, rec, int64(attempt+1))
			return
		}
		commitKeys = append(commitKeys, rec.Key)
		if txAttempt == 0 {
			txAttempt++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"conflict","path":"` + docPath + `","version":2}`))
			return
		}
		mu.Unlock()
		writeOnceReplyOK(w, rec, 3)
	}
	srv.mu.Unlock()
	fnRuns := 0
	if _, err := db.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
		fnRuns++
		if _, err := tx.Get(ctx, db.Doc(docPath)); err != nil {
			return err
		}
		tx.Set(db.Doc(docPath), flyerbase.Data{"n": fnRuns})
		return nil
	}); err != nil {
		t.Fatalf("RunTransaction after conflict failed: %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), commitKeys...)
	mu.Unlock()
	if fnRuns != 2 || len(gotKeys) != 2 || gotKeys[0] == "" || gotKeys[0] == gotKeys[1] {
		t.Errorf("RunTransaction conflict retry: fnRuns=%d commitKeys=%v, want 2 runs with distinct non-empty keys", fnRuns, gotKeys)
	}
}

func TestWriteOnceStopsWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 1. Pre-canceled context sends nothing.
		calls := 0
		rt := writeOnceRT{fn: func(_ *http.Request) (*http.Response, error) {
			calls++
			return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"unknown","outcome":"unknown"}`), nil
		}}
		db := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := db.Doc("orders/c1").Create(canceled, flyerbase.Data{"n": 1}); err == nil {
			t.Fatal("expected error for pre-canceled context")
		}
		if calls != 0 {
			t.Errorf("pre-canceled context sent %d requests, want 0", calls)
		}

		// 2. Context canceled immediately after an unknown-outcome 504 prevents any retry.
		calls = 0
		ctx2, cancel2 := context.WithCancel(t.Context())
		rt2 := writeOnceRT{fn: func(_ *http.Request) (*http.Response, error) {
			calls++
			cancel2()
			return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"unknown","outcome":"unknown"}`), nil
		}}
		db2 := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rt2}))
		_, err := db2.Doc("orders/c2").Set(ctx2, flyerbase.Data{"n": 1})
		if err == nil {
			t.Fatal("expected error when context ends after unknown outcome")
		}
		if calls != 1 {
			t.Errorf("got %d attempts after context cancel, want 1", calls)
		}
		if !errors.Is(err, flyerbase.ErrUnknownOutcome) {
			t.Errorf("err = %v, want errors.Is(err, flyerbase.ErrUnknownOutcome)", err)
		}
	})
}

func TestWriteOnceStopsAfter90Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Past 90s on attempt 1: no retry is sent.
		calls := 0
		rtSlow := writeOnceRT{fn: func(_ *http.Request) (*http.Response, error) {
			calls++
			time.Sleep(91 * time.Second)
			return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"unknown","outcome":"unknown"}`), nil
		}}
		dbSlow := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rtSlow}))
		_, err := dbSlow.Doc("orders/t1").Create(t.Context(), flyerbase.Data{"n": 1})
		if err == nil || !errors.Is(err, flyerbase.ErrUnknownOutcome) {
			t.Errorf("after 91s: err = %v, want ErrUnknownOutcome", err)
		}
		if calls != 1 {
			t.Errorf("after 91s: attempts = %d, want 1 (nothing sent more than 90s after first try)", calls)
		}

		// Past 90s cumulatively after attempt 2 (46s + 46s = 92s): attempt 3 is not sent.
		calls = 0
		rtTwo := writeOnceRT{fn: func(_ *http.Request) (*http.Response, error) {
			calls++
			time.Sleep(46 * time.Second)
			return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"unknown","outcome":"unknown"}`), nil
		}}
		dbTwo := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rtTwo}))
		_, err = dbTwo.Doc("orders/t2").Update(t.Context(), flyerbase.Data{"n": 1})
		if err == nil || !errors.Is(err, flyerbase.ErrUnknownOutcome) {
			t.Errorf("after 92s across 2 tries: err = %v, want ErrUnknownOutcome", err)
		}
		if calls != 2 {
			t.Errorf("after 92s across 2 tries: attempts = %d, want 2", calls)
		}

		// Within 90s (86s on attempt 1): retry IS sent and succeeds.
		calls = 0
		var keys []string
		rtWithin := writeOnceRT{fn: func(req *http.Request) (*http.Response, error) {
			calls++
			keys = append(keys, req.Header.Get("Idempotency-Key"))
			if calls == 1 {
				time.Sleep(86 * time.Second)
				return writeOnceHTTPResp(http.StatusGatewayTimeout, `{"error":"unknown","outcome":"unknown"}`), nil
			}
			return writeOnceHTTPResp(http.StatusOK, `{"path":"orders/t3","version":5,"eventId":"ev-5"}`), nil
		}}
		dbWithin := flyerbase.New("http://data.local", flyerbase.StaticToken("tok"), flyerbase.WithHTTPClient(&http.Client{Transport: rtWithin}))
		res, err := dbWithin.Doc("orders/t3").Set(t.Context(), flyerbase.Data{"n": 1})
		if err != nil || res.Version != 5 {
			t.Fatalf("within 90s: res=%+v err=%v, want version 5", res, err)
		}
		if calls != 2 || keys[0] == "" || keys[0] != keys[1] {
			t.Errorf("within 90s: calls=%d keys=%v, want 2 attempts with same key", calls, keys)
		}
	})
}

func TestWriteOnceReadsAndListenersUnchanged(t *testing.T) {
	srv := &writeOnceServer{}
	srv.handler = func(w http.ResponseWriter, r *http.Request, rec writeOnceReq, _ int) {
		if strings.HasPrefix(r.URL.Path, "/v1/listen") {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "id: 1\nevent: snapshot\ndata: {\"documents\":[{\"path\":\"orders/r1\",\"data\":{\"n\":1},\"version\":1}]}\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/v1/documents/orders/fail" {
			writeOnceReplyUnknown(w)
			return
		}
		if r.URL.Path == "/v1/query" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"documents":[{"path":"orders/r1","data":{"n":1},"version":1}]}`))
			return
		}
		writeOnceReplyOK(w, rec, 1)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken("tok"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Get and Query work without sending an Idempotency-Key.
	snap, err := db.Doc("orders/r1").Get(ctx)
	if err != nil || !snap.Exists || snap.Version != 1 {
		t.Fatalf("Get: snap=%+v err=%v", snap, err)
	}
	if _, err := db.Collection("orders").Get(ctx); err != nil {
		t.Fatalf("Query: %v", err)
	}
	for _, rec := range srv.recorded() {
		if rec.Key != "" {
			t.Errorf("read %s %s sent Idempotency-Key %q, want none", rec.Method, rec.Path, rec.Key)
		}
	}

	// Reads must not retry or become ErrUnknownOutcome on 504 outcome:unknown.
	srv.reset()
	_, err = db.Doc("orders/fail").Get(ctx)
	if err == nil || errors.Is(err, flyerbase.ErrUnknownOutcome) {
		t.Errorf("Get on 504: err=%v, want non-nil and not ErrUnknownOutcome", err)
	}
	if recs := srv.recorded(); len(recs) != 1 {
		t.Errorf("Get on 504 sent %d requests, want 1", len(recs))
	} else if recs[0].Key != "" {
		t.Errorf("Get on 504 sent Idempotency-Key %q, want none", recs[0].Key)
	}

	// Listener still receives initial snapshot without sending Idempotency-Key.
	srv.reset()
	l := db.Doc("orders/r1").Listen(ctx)
	view, err := l.Next(ctx)
	l.Close()
	if err != nil || len(view.Docs) != 1 || view.Docs[0].Path != "orders/r1" {
		t.Fatalf("Listen: view=%+v err=%v", view, err)
	}
	for _, rec := range srv.recorded() {
		if rec.Key != "" {
			t.Errorf("listen %s %s sent Idempotency-Key %q, want none", rec.Method, rec.Path, rec.Key)
		}
	}
}

func TestWriteOnceDemo(t *testing.T) {
	var applied atomic.Int64
	seen := map[string]map[string]any{}
	var mu sync.Mutex

	srv := &writeOnceServer{
		handler: func(w http.ResponseWriter, _ *http.Request, rec writeOnceReq, _ int) {
			if rec.Path == "/v1/documents/orders/stuck" {
				writeOnceReplyUnknown(w)
				return
			}
			mu.Lock()
			prev, ok := seen[rec.Key]
			if !ok {
				applied.Add(1)
				prev = map[string]any{"path": "orders/order-42", "version": int64(7), "eventId": "ev-order-42"}
				seen[rec.Key] = prev
				mu.Unlock()
				// First try commits on the server, then the connection drops before the reply arrives.
				panic(http.ErrAbortHandler)
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(prev)
		},
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	db := flyerbase.New(ts.URL, flyerbase.StaticToken("demo-token"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res, err := db.Doc("orders/order-42").Create(ctx, flyerbase.Data{"total": 42}, flyerbase.IdempotencyKey("order-42"))
	reqs1 := srv.recorded()
	firstKey := ""
	if len(reqs1) > 0 {
		firstKey = reqs1[0].Key
	}
	ver := int64(0)
	if res != nil {
		ver = res.Version
	}
	fmt.Printf("Create orders/order-42 with IdempotencyKey(\"order-42\"):\n")
	fmt.Printf("  attempts=%d, key=%q, applied=%d, version=%d, err=%v\n", len(reqs1), firstKey, applied.Load(), ver, err)

	srv.reset()
	_, err2 := db.Doc("orders/stuck").Set(ctx, flyerbase.Data{"total": 99})
	reqs2 := srv.recorded()
	fmt.Printf("Set orders/stuck when outcome stays unknown:\n")
	fmt.Printf("  attempts=%d, isUnknown=%v, err=%v\n", len(reqs2), errors.Is(err2, flyerbase.ErrUnknownOutcome), err2)

	if err != nil || res == nil || res.Version != 7 || applied.Load() != 1 || len(reqs1) != 2 {
		t.Fatalf("demo create: res=%+v err=%v applied=%d attempts=%d", res, err, applied.Load(), len(reqs1))
	}
	if len(reqs2) != 3 || !errors.Is(err2, flyerbase.ErrUnknownOutcome) {
		t.Fatalf("demo unknown: attempts=%d err=%v", len(reqs2), err2)
	}
}

// TestWriteOnceMixed exercises transitions between different failures. A
// caller-supplied key and the serialized request must survive both retries.
func TestWriteOnceMixed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for i, prefix := range []string{".", ":", "-", "_"} {
			key := writeOnceWord(prefix)
			path := "orders/" + writeOnceWord("purchase-")
			var firstBody []byte
			var attempts int
			rt := writeOnceRT{fn: func(req *http.Request) (*http.Response, error) {
				attempts++
				var body []byte
				if req.Body != nil {
					var err error
					body, err = io.ReadAll(req.Body)
					_ = req.Body.Close()
					if err != nil {
						return nil, err
					}
				}
				if got := req.Header.Get("Idempotency-Key"); got != key {
					t.Errorf("attempt %d: got key %q want %q", attempts, got, key)
				}
				if attempts == 1 {
					firstBody = body
				} else if !bytes.Equal(firstBody, body) {
					t.Errorf("attempt %d changed the write", attempts)
				}
				switch attempts {
				case 1:
					// The response began, but its body ended early.
					r := writeOnceHTTPResp(200, "")
					r.Body = &writeOnceBrokenReader{prefix: []byte(`{"version":`)}
					return r, nil
				case 2:
					// An unknown outcome does not require a separate error message.
					return writeOnceHTTPResp(504, `{"outcome":"unknown"}`), nil
				default:
					return writeOnceHTTPResp(200, fmt.Sprintf(`{"path":%q,"version":27,"eventId":"saved"}`, path)), nil
				}
			}}
			db := flyerbase.New("http://data.local", flyerbase.StaticToken("test-token"), flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
			ref := db.Doc(path)
			opt := flyerbase.IdempotencyKey(key)
			data := flyerbase.Data{"id": writeOnceWord("line-"), "quantity": i}
			var result *flyerbase.WriteResult
			var err error
			switch i {
			case 0:
				result, err = ref.Create(t.Context(), data, opt)
			case 1:
				result, err = ref.Set(t.Context(), data, opt)
			case 2:
				result, err = ref.Update(t.Context(), data, opt)
			case 3:
				result, err = ref.Delete(t.Context(), opt)
			}
			if attempts != 3 || err != nil || result == nil || result.Version != 27 {
				t.Errorf("key %q: attempts %d, result %v, error %v, want 3 attempts and version 27", key, attempts, result, err)
			}
		}
	})
}

// TestWriteOnceResolved checks that a final error settles a previously unknown
// outcome, with the same sentinel as if it had been the first response.
func TestWriteOnceResolved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			status int
			want   error
		}{{409, flyerbase.ErrConflict}, {404, flyerbase.ErrNotFound}} {
			var keys []string
			rt := writeOnceRT{fn: func(req *http.Request) (*http.Response, error) {
				keys = append(keys, req.Header.Get("Idempotency-Key"))
				if req.Body != nil {
					_ = req.Body.Close()
				}
				if len(keys) == 1 {
					return writeOnceHTTPResp(504, `{"outcome":"unknown","error":"try again"}`), nil
				}
				return writeOnceHTTPResp(tc.status, `{"error":"final"}`), nil
			}}
			db := flyerbase.New("http://data.local", flyerbase.StaticToken("test-token"), flyerbase.WithHTTPClient(&http.Client{Transport: rt}))
			_, err := db.Doc("orders/"+writeOnceWord("id-")).Update(t.Context(), flyerbase.Data{"amount": 1})
			if !errors.Is(err, tc.want) || errors.Is(err, flyerbase.ErrUnknownOutcome) || len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
				t.Errorf("after 504 then %d: got %v and keys %v, want %v and two identical keys", tc.status, err, keys, tc.want)
			}
		}
	})
}
