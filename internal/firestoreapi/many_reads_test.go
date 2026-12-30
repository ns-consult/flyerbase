package firestoreapi

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A transaction of the unchanged Go SDK reads 2,000 documents with one query
// and writes one, on two replicas, and runs again when any of them changed
// (issue #1165).
func TestTransactionReadsManyDocuments(t *testing.T) {
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, replica2: true, natsTxns: true})
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const lines = 2000
	line := func(i int) *firestore.DocumentRef { return c.Doc(fmt.Sprintf("notes/line%04d", i)) }
	for i := 0; i < lines; i += 500 {
		b := c.Batch() //nolint:staticcheck // one commit
		for j := i; j < i+500; j++ {
			b.Set(line(j), map[string]any{"order": "o1", "n": 1})
		}
		if _, err := b.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	q := c.Collection("notes").Where("order", "==", "o1")
	want := lines
	for _, changed := range []int{-1, 0, 777, lines - 1} {
		var sums []int
		err := c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
			docs, err := tx.Documents(q).GetAll()
			if err != nil {
				return err
			}
			sum := 0
			for _, d := range docs {
				n, _ := d.Data()["n"].(int64)
				sum += int(n)
			}
			if sums = append(sums, sum); len(sums) == 1 && changed >= 0 {
				if _, err := line(changed).Set(ctx, map[string]any{"order": "o1", "n": 2}); err != nil {
					return err
				}
			}
			return tx.Set(c.Doc("counters/o1"), map[string]any{"sum": sum})
		})
		if err != nil {
			t.Fatal(err)
		}
		runs := 1
		if changed >= 0 {
			runs, want = 2, want+1
		}
		if len(sums) != runs || sums[runs-1] != want {
			t.Errorf("line %d changed: the function's runs found %v, want %d runs up to %d", changed, sums, runs, want)
		}
	}

	// The same by name, read on one replica and committed on the other.
	a, b := grpcClient(t, s), grpcClient(t, stack{grpcAddr: s.grpcAddr2})
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	var names []string
	for i := range lines {
		names = append(names, fmt.Sprintf("%s/notes/line%04d", root, i))
	}
	for _, change := range []bool{false, true} {
		st, err := a.BatchGetDocuments(ctx, &pb.BatchGetDocumentsRequest{Database: db, Documents: names,
			ConsistencySelector: &pb.BatchGetDocumentsRequest_NewTransaction{NewTransaction: &pb.TransactionOptions{}}})
		if err != nil {
			t.Fatal(err)
		}
		var txn []byte
		for i := range lines {
			m, err := st.Recv()
			if err != nil {
				t.Fatal(i, err)
			}
			if m.GetFound() == nil {
				t.Fatal("missing:", m)
			}
			if i == 0 {
				txn = m.GetTransaction()
			}
		}
		if change {
			if _, err := line(1500).Set(ctx, map[string]any{"order": "o1", "n": 3}); err != nil {
				t.Fatal(err)
			}
		}
		_, err = b.Commit(ctx, &pb.CommitRequest{Database: db, Transaction: txn, Writes: []*pb.Write{
			{Operation: &pb.Write_Update{Update: &pb.Document{Name: root + "/counters/o1"}}}}})
		want := codes.OK
		if change {
			want = codes.Aborted
		}
		if status.Code(err) != want {
			t.Errorf("changed=%v: %v, want %v", change, err, want)
		}
	}
}

// The read that goes over the limit fails and names it.
func TestTooManyReads(t *testing.T) {
	if maxTxnReads != dataapi.MaxReads {
		t.Errorf("the endpoint lets a transaction read %d documents, and the Data API %d", maxTxnReads, dataapi.MaxReads)
	}
	x := &txn{}
	for i := range maxTxnReads {
		if err := x.saw(fmt.Sprintf("notes/%d", i), 1); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := x.saw("notes/7", 1); err != nil {
		t.Error("one that it has read before:", err)
	}
	err := x.saw("notes/more", 1)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "at most 10000 documents") {
		t.Error(err)
	}
}
