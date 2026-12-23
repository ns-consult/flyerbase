package firestoreapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// loseCommits delivers commits to the Data API but loses the answer to
// the first n: as a broken connection, or as the Data API's 504 for an
// unknown outcome.
type loseCommits struct {
	mu      sync.Mutex
	n       int
	as504   bool
	commits []string // idempotency keys, in order
}

func (l *loseCommits) RoundTrip(r *http.Request) (*http.Response, error) {
	commit := r.Method == http.MethodPost && (r.URL.Path == "/v1/batch" || r.URL.Path == "/v1/transactions/commit")
	var body []byte
	if commit {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	res, err := http.DefaultTransport.RoundTrip(r)
	if !commit || err != nil {
		return res, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, key, _ := strings.Cut(string(body), `"idempotencyKey":"`)
	key, _, _ = strings.Cut(key, `"`)
	l.commits = append(l.commits, key)
	if l.n == 0 {
		return res, nil
	}
	l.n--
	_ = res.Body.Close()
	if l.as504 {
		return &http.Response{StatusCode: http.StatusGatewayTimeout, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":"the write may have committed","outcome":"unknown"}`)), Request: r}, nil
	}
	return nil, errors.New("connection reset by peer")
}

// A commit whose answer is lost is settled by repeating it with the same
// idempotency key, so neither a blind increment nor a transaction is
// applied twice, and the SDK hears success.
func TestUnknownCommitOutcomes(t *testing.T) {
	settleWait = 10 * time.Millisecond
	for _, as504 := range []bool{false, true} {
		t.Run(map[bool]string{false: "connection lost", true: "504 unknown"}[as504], func(t *testing.T) {
			lose := &loseCommits{as504: as504}
			s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, transport: lose})
			c := client(t, s)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			ref := c.Doc("counters/c")
			if _, err := ref.Set(ctx, map[string]any{"n": 0}); err != nil {
				t.Fatal(err)
			}
			lose.mu.Lock()
			lose.n, lose.commits = 2, nil
			lose.mu.Unlock()
			if _, err := ref.Update(ctx, []firestore.Update{{Path: "n", Value: firestore.Increment(1)}}); err != nil {
				t.Fatalf("increment: %v", err)
			}
			lose.mu.Lock()
			lose.n = 1
			lose.mu.Unlock()
			if err := c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
				snap, err := tx.Get(ref)
				if err != nil {
					return err
				}
				n, _ := snap.DataAt("n")
				return tx.Set(ref, map[string]any{"n": n.(int64) + 10})
			}); err != nil {
				t.Fatalf("transaction: %v", err)
			}
			snap, err := ref.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := snap.DataAt("n"); n != int64(11) {
				t.Errorf("n = %v, want 11: a lost commit was applied twice or not at all", n)
			}
			lose.mu.Lock()
			keys := lose.commits
			lose.mu.Unlock()
			// The increment: three attempts with one key; the transaction:
			// two with another.
			if len(keys) != 5 || keys[0] == "" || keys[0] != keys[1] || keys[1] != keys[2] || keys[3] != keys[4] || keys[2] == keys[3] {
				t.Errorf("idempotency keys %q, want one per commit, repeated", keys)
			}
		})
	}
}

// A commit that stays unknown answers DEADLINE_EXCEEDED, which the Admin
// SDKs don't resend by themselves.
func TestUnknownCommitGivesUp(t *testing.T) {
	settleWait, settleFor = 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { settleFor = 90 * time.Second })
	lose := &loseCommits{n: 1 << 20}
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, transport: lose})
	_, err := client(t, s).Doc("counters/x").Set(context.Background(), map[string]any{"n": 1})
	if code := grpcstatus.Code(err); code != codes.DeadlineExceeded {
		t.Fatalf("err %v (%s), want DeadlineExceeded", err, code)
	}
}
