package firestoreapi

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// A transaction of the unchanged Go SDK runs again when what one of its queries
// returned has changed by its commit (issue #1164).
func TestTransactionRunsAgainAfterAQueryChanged(t *testing.T) {
	c := client(t, start(t))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	count := func(tx *firestore.Transaction, q firestore.Query) (int, error) {
		docs, err := tx.Documents(q).GetAll()
		return len(docs), err
	}
	sum := func(tx *firestore.Transaction, q firestore.Query) (int, error) {
		res, err := q.NewAggregationQuery().WithCount("n").Transaction(tx).Get(ctx)
		if err != nil {
			return 0, err
		}
		return int(res["n"].(*pb.Value).GetIntegerValue()), nil
	}
	for _, x := range []struct {
		name  string
		read  func(*firestore.Transaction, firestore.Query) (int, error)
		query func(firestore.Query) firestore.Query
		other string // the document that is written meanwhile
		data  map[string]any
		want  []int // what each run of the function finds
	}{
		{"a match", count, nil, "notes/h", map[string]any{"order": "o1"}, []int{0, 1}},
		{"no match", count, nil, "notes/h", map[string]any{"order": "o2"}, []int{0}},
		{"another collection", count, nil, "cities/h", map[string]any{"order": "o1"}, []int{0}},
		{"a count", sum, nil, "notes/h", map[string]any{"order": "o1"}, []int{0, 1}},
		{"a count with an offset", sum, func(q firestore.Query) firestore.Query { return q.Offset(1) }, "notes/h", map[string]any{"order": "o1"}, []int{0, 0}},
		{"a number that a float64 doesn't hold", count, func(q firestore.Query) firestore.Query {
			return q.Where("n", "==", int64(9007199254740993))
		}, "notes/h", map[string]any{"order": "o1", "n": int64(9007199254740992)}, []int{0}},
	} {
		t.Run(x.name, func(t *testing.T) {
			for _, p := range []string{"notes/h", "cities/h"} {
				if _, err := c.Doc(p).Delete(ctx); err != nil {
					t.Fatal(err)
				}
			}
			q := c.Collection("notes").Where("order", "==", "o1")
			if x.query != nil {
				q = x.query(q)
			}
			var found []int
			err := c.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
				n, err := x.read(tx, q)
				if err != nil {
					return err
				}
				if found = append(found, n); len(found) == 1 {
					if _, err := c.Doc(x.other).Set(ctx, x.data); err != nil {
						return err
					}
				}
				return tx.Set(c.Doc("counters/o1"), map[string]any{"holds": n})
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(found) != len(x.want) || found[len(found)-1] != x.want[len(x.want)-1] {
				t.Fatalf("the function's runs found %v, want %v", found, x.want)
			}
			o, err := c.Doc("counters/o1").Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := o.Data()["holds"]; got != int64(x.want[len(x.want)-1]) {
				t.Errorf("the order was written with %v holds, want %d", got, x.want[len(x.want)-1])
			}
		})
	}
}

// What a transaction queried counts at its commit however it was begun, on
// whichever replica, and with or without writes. A read-only transaction, which
// no SDK runs again, isn't refused for it.
func TestQueriesOfATransaction(t *testing.T) {
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, replica2: true, natsTxns: true})
	a, b := grpcClient(t, s), grpcClient(t, stack{grpcAddr: s.grpcAddr2})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	write := func(path string) *pb.Write {
		return &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: root + "/" + path}}}
	}
	commit := func(txn []byte, ws ...*pb.Write) error {
		_, err := a.Commit(ctx, &pb.CommitRequest{Database: db, Transaction: txn, Writes: ws})
		return err
	}
	holds := func() *pb.StructuredQuery {
		return &pb.StructuredQuery{From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}}}
	}
	// query and aggregate return the transaction that their request began, if any.
	query := func(r *pb.RunQueryRequest) (txn []byte) {
		t.Helper()
		r.Parent = root
		r.QueryType = &pb.RunQueryRequest_StructuredQuery{StructuredQuery: holds()}
		st, err := b.RunQuery(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		for {
			m, err := st.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					t.Fatal(err)
				}
				return txn
			}
			if len(m.GetTransaction()) > 0 {
				txn = m.GetTransaction()
			}
		}
	}
	aggregate := func(r *pb.RunAggregationQueryRequest) []byte {
		t.Helper()
		r.Parent = root
		r.QueryType = &pb.RunAggregationQueryRequest_StructuredAggregationQuery{StructuredAggregationQuery: &pb.StructuredAggregationQuery{
			QueryType:    &pb.StructuredAggregationQuery_StructuredQuery{StructuredQuery: holds()},
			Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{Alias: "n", Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}}}},
		}}
		st, err := b.RunAggregationQuery(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		m, err := st.Recv()
		if err != nil {
			t.Fatal(err)
		}
		return m.GetTransaction()
	}
	begin := func(o *pb.TransactionOptions) []byte {
		t.Helper()
		r, err := a.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db, Options: o})
		if err != nil {
			t.Fatal(err)
		}
		return r.GetTransaction()
	}
	readWrite := &pb.TransactionOptions{Mode: &pb.TransactionOptions_ReadWrite_{ReadWrite: &pb.TransactionOptions_ReadWrite{}}}
	readOnly := &pb.TransactionOptions{Mode: &pb.TransactionOptions_ReadOnly_{ReadOnly: &pb.TransactionOptions_ReadOnly{}}}
	n := 0
	for _, x := range []struct {
		name string
		read func() []byte
		want codes.Code
	}{
		{"begun before", func() []byte {
			txn := begin(readWrite)
			query(&pb.RunQueryRequest{ConsistencySelector: &pb.RunQueryRequest_Transaction{Transaction: txn}})
			return txn
		}, codes.Aborted},
		{"begun by the query", func() []byte {
			return query(&pb.RunQueryRequest{ConsistencySelector: &pb.RunQueryRequest_NewTransaction{NewTransaction: readWrite}})
		}, codes.Aborted},
		{"a count, begun before", func() []byte {
			txn := begin(nil)
			aggregate(&pb.RunAggregationQueryRequest{ConsistencySelector: &pb.RunAggregationQueryRequest_Transaction{Transaction: txn}})
			return txn
		}, codes.Aborted},
		{"begun by the count", func() []byte {
			return aggregate(&pb.RunAggregationQueryRequest{ConsistencySelector: &pb.RunAggregationQueryRequest_NewTransaction{NewTransaction: readWrite}})
		}, codes.Aborted},
		{"read-only", func() []byte {
			return query(&pb.RunQueryRequest{ConsistencySelector: &pb.RunQueryRequest_NewTransaction{NewTransaction: readOnly}})
		}, codes.OK},
	} {
		for _, writes := range []bool{true, false} {
			if x.want == codes.OK && writes {
				continue
			}
			for _, changed := range []bool{true, false} {
				txn := x.read()
				if len(txn) == 0 {
					t.Fatalf("%s: no transaction", x.name)
				}
				if changed {
					n++
					if err := commit(nil, write("notes/h"+string(rune('a'+n)))); err != nil {
						t.Fatal(err)
					}
				}
				var ws []*pb.Write
				if writes {
					ws = append(ws, write("counters/o"))
				}
				want := codes.OK
				if changed {
					want = x.want
				}
				if err := commit(txn, ws...); status.Code(err) != want {
					t.Errorf("%s, writes=%v, changed=%v: %v, want %v", x.name, writes, changed, err, want)
				}
			}
		}
	}
}
