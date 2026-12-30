package firestoreapi

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// TestListenOddTargets: a target that names nothing we can listen to is
// refused, and the stream goes on with its other targets.
func TestListenOddTargets(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.Doc("notes/a").Set(ctx, map[string]any{"n": 1}); err != nil {
		t.Fatal(err)
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer owner")
	db := "projects/" + testProject + "/databases/(default)"
	st, err := grpcClient(t, s).Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	send := func(id int32, tgt *pb.Target) watch {
		t.Helper()
		tgt.TargetId = id
		if err := st.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: tgt}}); err != nil {
			t.Fatal(err)
		}
		return watch{t, st}
	}
	docs := func(names ...string) *pb.Target {
		return &pb.Target{TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: names}}}
	}
	query := func(q *pb.Target_QueryTarget) *pb.Target { return &pb.Target{TargetType: &pb.Target_Query{Query: q}} }
	for i, tc := range []struct {
		name   string
		target *pb.Target
		want   codes.Code
	}{
		{"no kind", &pb.Target{}, codes.Unimplemented},
		{"the root", docs(db + "/documents"), codes.InvalidArgument},
		{"no name", docs(""), codes.InvalidArgument},
		{"no query", query(nil), codes.InvalidArgument},
		{"an empty query", query(&pb.Target_QueryTarget{Parent: db + "/documents"}), codes.InvalidArgument},
		{"a query of nothing", query(&pb.Target_QueryTarget{Parent: db + "/documents", QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: &pb.StructuredQuery{}}}), codes.InvalidArgument},
	} {
		id := int32(2 * (i + 1))
		got := send(id, tc.target).until(func(r *pb.ListenResponse) bool {
			return r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_REMOVE
		})
		cause := got[len(got)-1].GetTargetChange().GetCause()
		if codes.Code(cause.GetCode()) != tc.want { //nolint:gosec // a status code
			t.Errorf("%s: %v, want %v", tc.name, cause, tc.want)
		}
	}
	send(99, docs(db+"/documents/notes/a")).until(func(r *pb.ListenResponse) bool { return r.GetDocumentChange() != nil })
}

// TestHollowRequests: a request with nothing in it gets an answer, and the
// server goes on.
func TestHollowRequests(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := "projects/" + testProject + "/databases/(default)"
	drain := func(recv func() error) error {
		for {
			if err := recv(); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
	}
	for _, d := range []string{"", db} {
		parent := d
		if d != "" {
			parent += "/documents"
		}
		for name, call := range map[string]func() error{
			"get":    func() error { _, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: parent}); return err },
			"list":   func() error { _, err := g.ListDocuments(ctx, &pb.ListDocumentsRequest{Parent: parent}); return err },
			"create": func() error { _, err := g.CreateDocument(ctx, &pb.CreateDocumentRequest{Parent: parent}); return err },
			"update": func() error { _, err := g.UpdateDocument(ctx, &pb.UpdateDocumentRequest{}); return err },
			"delete": func() error { _, err := g.DeleteDocument(ctx, &pb.DeleteDocumentRequest{Name: parent}); return err },
			"begin":  func() error { _, err := g.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: d}); return err },
			"commit": func() error {
				_, err := g.Commit(ctx, &pb.CommitRequest{Database: d, Writes: []*pb.Write{{}}})
				return err
			},
			"commit an empty transform": func() error {
				_, err := g.Commit(ctx, &pb.CommitRequest{Database: d, Writes: []*pb.Write{{Operation: &pb.Write_Transform{Transform: &pb.DocumentTransform{
					FieldTransforms: []*pb.DocumentTransform_FieldTransform{{}}}}}}})
				return err
			},
			"commit an update of nothing": func() error {
				_, err := g.Commit(ctx, &pb.CommitRequest{Database: d, Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
					Name: parent + "/notes/b", Fields: map[string]*pb.Value{"x": {}}}}, UpdateTransforms: []*pb.DocumentTransform_FieldTransform{{}}}}})
				return err
			},
			"rollback": func() error { _, err := g.Rollback(ctx, &pb.RollbackRequest{Database: d}); return err },
			"batchWrite": func() error {
				_, err := g.BatchWrite(ctx, &pb.BatchWriteRequest{Database: d, Writes: []*pb.Write{{}}})
				return err
			},
			"collections": func() error {
				_, err := g.ListCollectionIds(ctx, &pb.ListCollectionIdsRequest{Parent: parent})
				return err
			},
			"partition": func() error { _, err := g.PartitionQuery(ctx, &pb.PartitionQueryRequest{Parent: parent}); return err },
			"batchGet": func() error {
				st, err := g.BatchGetDocuments(ctx, &pb.BatchGetDocumentsRequest{Database: d, Documents: []string{"", parent}})
				if err != nil {
					return err
				}
				return drain(func() error { _, err := st.Recv(); return err })
			},
			"runQuery": func() error {
				st, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: parent})
				if err != nil {
					return err
				}
				return drain(func() error { _, err := st.Recv(); return err })
			},
			"runQuery with an empty filter": func() error {
				st, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: parent, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
					From:    []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}},
					Where:   &pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_CompositeFilter{CompositeFilter: &pb.StructuredQuery_CompositeFilter{Filters: []*pb.StructuredQuery_Filter{{}}}}},
					OrderBy: []*pb.StructuredQuery_Order{{}}, StartAt: &pb.Cursor{Values: []*pb.Value{{}}}, FindNearest: &pb.StructuredQuery_FindNearest{}}}})
				if err != nil {
					return err
				}
				return drain(func() error { _, err := st.Recv(); return err })
			},
			"runAggregationQuery": func() error {
				st, err := g.RunAggregationQuery(ctx, &pb.RunAggregationQueryRequest{Parent: parent, QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{
					StructuredAggregationQuery: &pb.StructuredAggregationQuery{Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{}}}}})
				if err != nil {
					return err
				}
				return drain(func() error { _, err := st.Recv(); return err })
			},
			"write": func() error {
				st, err := g.Write(ctx)
				if err != nil {
					return err
				}
				_ = st.Send(&pb.WriteRequest{Database: d})
				_ = st.Send(&pb.WriteRequest{Writes: []*pb.Write{{}}})
				_ = st.CloseSend()
				return drain(func() error { _, err := st.Recv(); return err })
			},
			"listen": func() error {
				st, err := g.Listen(ctx)
				if err != nil {
					return err
				}
				_ = st.Send(&pb.ListenRequest{Database: d})
				_ = st.Send(&pb.ListenRequest{Database: d, TargetChange: &pb.ListenRequest_AddTarget{}})
				_ = st.CloseSend()
				return drain(func() error { _, err := st.Recv(); return err })
			},
		} {
			err := call()
			if c := status.Code(err); c == codes.Unavailable || c == codes.DeadlineExceeded || c == codes.Internal {
				t.Errorf("%q %s: %v", d, name, err)
			}
		}
	}
}
