package firestoreapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

// stopProjection keeps the materializer from applying anything until the
// returned function is called: it can't move its position while another
// transaction holds the tables. Reads still work.
func stopProjection(t *testing.T, s stack) func() {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resume := func() { _ = tx.Rollback(ctx) }
	t.Cleanup(resume)
	if _, err := tx.Exec(ctx, "LOCK TABLE projection_generations, projection_shard_applied IN EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	return resume
}

// Reads wait for a projection that is behind for longer than the Data API
// waits (2 seconds), in and out of transactions, and see the last write.
func TestReadsWhileProjectionIsBehind(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ref := c.Doc("counters/a")
	n := func(d *firestore.DocumentSnapshot) int64 {
		v, _ := d.DataAt("n")
		i, _ := v.(int64)
		return i
	}
	reads := map[string]func() (int64, error){
		"document": func() (int64, error) {
			d, err := ref.Get(ctx)
			return n(d), err
		},
		"query": func() (int64, error) {
			ds, err := c.Collection("counters").Documents(ctx).GetAll()
			if err != nil {
				return 0, err
			}
			return n(ds[0]), nil
		},
		"aggregation": func() (int64, error) {
			res, err := c.Collection("counters").NewAggregationQuery().WithSum("n", "sum").Get(ctx)
			if err != nil {
				return 0, err
			}
			return res["sum"].(*pb.Value).GetIntegerValue(), nil
		},
		"transaction": func() (got int64, err error) {
			err = c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
				d, err := tx.Get(ref)
				got = n(d)
				return err
			})
			return got, err
		},
		"query in a transaction": func() (got int64, err error) {
			err = c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
				ds, err := tx.Documents(c.Collection("counters")).GetAll()
				if err != nil {
					return err
				}
				got = n(ds[0])
				return nil
			})
			return got, err
		},
	}
	if _, err := ref.Set(ctx, map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := ref.Get(ctx); err != nil {
		t.Fatal(err)
	}
	resume := stopProjection(t, s)
	if _, err := ref.Set(ctx, map[string]any{"n": 2}); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		name string
		n    int64
		err  error
	}
	answers := make(chan answer, len(reads))
	for name, read := range reads {
		go func() {
			got, err := read()
			answers <- answer{name, got, err}
		}()
	}
	select {
	case a := <-answers:
		t.Errorf("%s answered %d, %v while the projection was behind", a.name, a.n, a.err)
		answers <- a
	case <-time.After(3 * time.Second):
	}
	resume()
	for range reads {
		if a := <-answers; a.err != nil || a.n != 2 {
			t.Errorf("%s = %d, %v; want 2", a.name, a.n, a.err)
		}
	}
}

// notYet answers 503 to the Data API calls whose path has a prefix.
type notYet struct {
	prefix atomic.Value // string; "" answers everything
	calls  atomic.Int64
}

func (u *notYet) RoundTrip(r *http.Request) (*http.Response, error) {
	if p, _ := u.prefix.Load().(string); p == "" || !strings.HasPrefix(r.URL.Path, p) {
		return http.DefaultTransport.RoundTrip(r)
	}
	u.calls.Add(1)
	if r.Body != nil {
		_ = r.Body.Close()
	}
	return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"error":"projection has not caught up: at 1, want 2"}`)), Request: r}, nil
}

// A call Flyerbase can't serve for longer than readFor fails: with ABORTED
// in a transaction, which every SDK's transaction runner repeats, and with
// UNAVAILABLE outside one.
func TestUnavailableInTransactions(t *testing.T) {
	was := readFor
	readFor = 300 * time.Millisecond
	t.Cleanup(func() { readFor = was })
	u := &notYet{}
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, transport: u})
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer owner"), 60*time.Second)
	defer cancel()
	const db = "projects/demo-acme/databases/(default)"
	const docs = db + "/documents"
	set := &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: docs + "/counters/a"}}}
	all := &pb.StructuredQuery{From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "counters"}}}
	calls := map[string]struct {
		prefix string
		repeat bool
		call   func(txn []byte) error
	}{
		"GetDocument": {"/v1/documents/", true, func(txn []byte) error {
			r := &pb.GetDocumentRequest{Name: docs + "/counters/a"}
			if txn != nil {
				r.ConsistencySelector = &pb.GetDocumentRequest_Transaction{Transaction: txn}
			}
			_, err := g.GetDocument(ctx, r)
			return err
		}},
		"BatchGetDocuments": {"/v1/documents/", true, func(txn []byte) error {
			r := &pb.BatchGetDocumentsRequest{Database: db, Documents: []string{docs + "/counters/a"}}
			if txn != nil {
				r.ConsistencySelector = &pb.BatchGetDocumentsRequest_Transaction{Transaction: txn}
			}
			st, err := g.BatchGetDocuments(ctx, r)
			if err == nil {
				_, err = st.Recv()
			}
			return err
		}},
		"RunQuery": {"/v1/query", true, func(txn []byte) error {
			r := &pb.RunQueryRequest{Parent: docs, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: all}}
			if txn != nil {
				r.ConsistencySelector = &pb.RunQueryRequest_Transaction{Transaction: txn}
			}
			st, err := g.RunQuery(ctx, r)
			if err == nil {
				_, err = st.Recv()
			}
			return err
		}},
		"ListDocuments": {"/v1/query", true, func(txn []byte) error {
			r := &pb.ListDocumentsRequest{Parent: docs, CollectionId: "counters"}
			if txn != nil {
				r.ConsistencySelector = &pb.ListDocumentsRequest_Transaction{Transaction: txn}
			}
			_, err := g.ListDocuments(ctx, r)
			return err
		}},
		"Commit": {"/v1/", false, func(txn []byte) error {
			_, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Transaction: txn, Writes: []*pb.Write{set}})
			return err
		}},
	}
	for name, c := range calls {
		t.Run(name, func(t *testing.T) {
			b, err := g.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db})
			if err != nil {
				t.Fatal(err)
			}
			u.prefix.Store(c.prefix)
			defer u.prefix.Store("")
			u.calls.Store(0)
			if err := c.call(nil); grpcstatus.Code(err) != codes.Unavailable {
				t.Errorf("outside a transaction: %v, want UNAVAILABLE", err)
			}
			if n := u.calls.Load(); (n > 1) != c.repeat {
				t.Errorf("%d attempts, want repeats: %v", n, c.repeat)
			}
			if err := c.call(b.GetTransaction()); grpcstatus.Code(err) != codes.Aborted {
				t.Errorf("in a transaction: %v, want ABORTED", err)
			}
		})
	}
}

// Once an attempt at a commit may have committed, a 503 to a repeat does
// not make the outcome known.
func TestSettleKeepsUnknownThrough503(t *testing.T) {
	was := settleWait
	settleWait = time.Millisecond
	t.Cleanup(func() { settleWait = was })
	c := &fbClient{}
	unavailable := grpcstatus.Error(codes.Unavailable, "not caught up")
	answers := []error{outcomeUnknown{grpcstatus.New(codes.Unavailable, "reset")}, unavailable, nil}
	n := 0
	err := c.settle(context.Background(), func() error { n++; return answers[n-1] })
	if err != nil || n != 3 {
		t.Errorf("unknown, 503, success: %v after %d attempts; want success after 3", err, n)
	}
	n = 0
	err = c.settle(context.Background(), func() error { n++; return unavailable })
	if grpcstatus.Code(err) != codes.Unavailable || n != 1 {
		t.Errorf("503 first: %v after %d attempts; want UNAVAILABLE after 1", err, n)
	}
}
