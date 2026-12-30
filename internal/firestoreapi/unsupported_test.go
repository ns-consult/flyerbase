package firestoreapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// TestUnsupportedReads: what this service can't answer is refused. Ignored,
// findNearest returned the whole collection and a past read the current data.
func TestUnsupportedReads(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer owner"), 30*time.Second)
	defer cancel()
	db := "projects/" + testProject + "/databases/(default)"
	parent := db + "/documents"
	name := parent + "/notes/a"
	if _, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{Name: name}}}}}); err != nil {
		t.Fatal(err)
	}
	past := timestamppb.New(time.Now().Add(-time.Minute))
	notes := func() *pb.StructuredQuery {
		return &pb.StructuredQuery{From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}}}
	}
	nearest := notes()
	nearest.FindNearest = &pb.StructuredQuery_FindNearest{
		VectorField: &pb.StructuredQuery_FieldReference{FieldPath: "v"}, DistanceMeasure: pb.StructuredQuery_FindNearest_COSINE,
		QueryVector: &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{{ValueType: &pb.Value_DoubleValue{DoubleValue: 1}}}}}},
		Limit:       wrapperspb.Int32(3),
	}
	atPast := &pb.TransactionOptions{Mode: &pb.TransactionOptions_ReadOnly_{ReadOnly: &pb.TransactionOptions_ReadOnly{
		ConsistencySelector: &pb.TransactionOptions_ReadOnly_ReadTime{ReadTime: past}}}}
	run := func(r *pb.RunQueryRequest) error {
		r.Parent = parent
		st, err := g.RunQuery(ctx, r)
		if err == nil {
			_, err = st.Recv()
		}
		return err
	}
	count := func(r *pb.RunAggregationQueryRequest, q *pb.StructuredQuery) error {
		r.Parent = parent
		r.QueryType = &pb.RunAggregationQueryRequest_StructuredAggregationQuery{StructuredAggregationQuery: &pb.StructuredAggregationQuery{
			QueryType: &pb.StructuredAggregationQuery_StructuredQuery{StructuredQuery: q},
			Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{Alias: "n",
				Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}}}}}}
		st, err := g.RunAggregationQuery(ctx, r)
		if err == nil {
			_, err = st.Recv()
		}
		return err
	}
	batchGet := func(r *pb.BatchGetDocumentsRequest) error {
		r.Database, r.Documents = db, []string{name}
		st, err := g.BatchGetDocuments(ctx, r)
		if err == nil {
			_, err = st.Recv()
		}
		return err
	}
	q := func(sq *pb.StructuredQuery) *pb.RunQueryRequest_StructuredQuery {
		return &pb.RunQueryRequest_StructuredQuery{StructuredQuery: sq}
	}
	for what, err := range map[string]error{
		"findNearest":          run(&pb.RunQueryRequest{QueryType: q(nearest)}),
		"count of findNearest": count(&pb.RunAggregationQueryRequest{}, nearest),
		"query in the past":    run(&pb.RunQueryRequest{QueryType: q(notes()), ConsistencySelector: &pb.RunQueryRequest_ReadTime{ReadTime: past}}),
		"query in a transaction in the past": run(&pb.RunQueryRequest{QueryType: q(notes()),
			ConsistencySelector: &pb.RunQueryRequest_NewTransaction{NewTransaction: atPast}}),
		"explained query":   run(&pb.RunQueryRequest{QueryType: q(notes()), ExplainOptions: &pb.ExplainOptions{}}),
		"count in the past": count(&pb.RunAggregationQueryRequest{ConsistencySelector: &pb.RunAggregationQueryRequest_ReadTime{ReadTime: past}}, notes()),
		"explained count":   count(&pb.RunAggregationQueryRequest{ExplainOptions: &pb.ExplainOptions{Analyze: true}}, notes()),
		"batchGet in the past": batchGet(&pb.BatchGetDocumentsRequest{
			ConsistencySelector: &pb.BatchGetDocumentsRequest_ReadTime{ReadTime: past}}),
		"get in the past": func() error {
			_, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name, ConsistencySelector: &pb.GetDocumentRequest_ReadTime{ReadTime: past}})
			return err
		}(),
		"list in the past": func() error {
			_, err := g.ListDocuments(ctx, &pb.ListDocumentsRequest{Parent: parent, CollectionId: "notes",
				ConsistencySelector: &pb.ListDocumentsRequest_ReadTime{ReadTime: past}})
			return err
		}(),
		"collections in the past": func() error {
			_, err := g.ListCollectionIds(ctx, &pb.ListCollectionIdsRequest{Parent: parent,
				ConsistencySelector: &pb.ListCollectionIdsRequest_ReadTime{ReadTime: past}})
			return err
		}(),
		"transaction in the past": func() error {
			_, err := g.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db, Options: atPast})
			return err
		}(),
	} {
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("%s: %v, want unimplemented", what, err)
		}
	}
	// The same requests without it still work.
	if err := run(&pb.RunQueryRequest{QueryType: q(notes())}); err != nil {
		t.Error(err)
	}
	if err := batchGet(&pb.BatchGetDocumentsRequest{}); err != nil {
		t.Error(err)
	}

	for what, body := range map[string]string{
		"findNearest": `{"structuredQuery":{"from":[{"collectionId":"notes"}],"findNearest":{"vectorField":{"fieldPath":"v"},
			"queryVector":{"arrayValue":{"values":[{"doubleValue":1}]}},"distanceMeasure":"COSINE","limit":3}}}`,
		"in the past": `{"structuredQuery":{"from":[{"collectionId":"notes"}]},"readTime":"2026-01-01T00:00:00Z"}`,
		"explained":   `{"structuredQuery":{"from":[{"collectionId":"notes"}]},"explainOptions":{}}`,
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.http.URL+"/v1/"+parent+":runQuery", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNotImplemented || !strings.Contains(string(b), "UNIMPLEMENTED") {
			t.Errorf("REST %s: %d %s", what, res.StatusCode, b)
		}
	}
}
