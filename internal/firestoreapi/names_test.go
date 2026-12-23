package firestoreapi

import (
	"context"
	"slices"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Every call refuses another database, whose documents this endpoint does
// not have, and reserved ids anywhere in a path.
func TestDatabaseAndReservedIDs(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	other := "projects/" + testProject + "/databases/db2"

	doc := func(db, path string) string { return db + "/documents/" + path }
	from := []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}}
	sq := &pb.StructuredQuery{From: from}
	parent := func(db, path string) string {
		if path == "" {
			return db + "/documents"
		}
		return doc(db, path)
	}
	commit := func(db string, w ...*pb.Write) error {
		_, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: w})
		return err
	}
	set := func(name string) *pb.Write {
		return &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: name}}}
	}
	// under calls everything that takes a parent.
	under := func(p string) map[string]error {
		out := map[string]error{}
		q, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: p, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: sq}})
		if err == nil {
			_, err = q.Recv()
		}
		out["RunQuery"] = err
		a, err := g.RunAggregationQuery(ctx, &pb.RunAggregationQueryRequest{Parent: p, QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{
			StructuredAggregationQuery: &pb.StructuredAggregationQuery{QueryType: &pb.StructuredAggregationQuery_StructuredQuery{StructuredQuery: sq},
				Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{Alias: "n", Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}}}}}}})
		if err == nil {
			_, err = a.Recv()
		}
		out["RunAggregationQuery"] = err
		_, out["ListDocuments"] = g.ListDocuments(ctx, &pb.ListDocumentsRequest{Parent: p, CollectionId: "notes"})
		_, out["ListCollectionIds"] = g.ListCollectionIds(ctx, &pb.ListCollectionIdsRequest{Parent: p})
		return out
	}
	named := func(db, name string) map[string]error {
		out := map[string]error{"Commit": commit(db, set(name)),
			"Commit delete": commit(db, &pb.Write{Operation: &pb.Write_Delete{Delete: name}})}
		_, out["GetDocument"] = g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name})
		b, err := g.BatchGetDocuments(ctx, &pb.BatchGetDocumentsRequest{Database: db, Documents: []string{name}})
		if err == nil {
			_, err = b.Recv()
		}
		out["BatchGetDocuments"] = err
		return out
	}
	want := func(what string, errs map[string]error, code codes.Code) {
		t.Helper()
		for call, err := range errs {
			if status.Code(err) != code {
				t.Errorf("%s: %s: %v, want %s", what, call, err, code)
			}
		}
	}

	want("another database", under(parent(other, "")), codes.NotFound)
	want("another database", named(other, doc(other, "notes/a")), codes.NotFound)
	_, err := g.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: other})
	want("another database", map[string]error{"BeginTransaction": err}, codes.NotFound)
	ws, err := g.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Send(&pb.WriteRequest{Database: other}); err != nil {
		t.Fatal(err)
	}
	_, err = ws.Recv()
	want("another database", map[string]error{"Write": err}, codes.NotFound)
	want("a document of another database", map[string]error{"Commit": commit(db, set(doc(other, "notes/a")))}, codes.InvalidArgument)

	want("a reserved document id", under(parent(db, "notes/__bad__")), codes.InvalidArgument)
	want("a reserved collection id", under(parent(db, "__id7__/a")), codes.InvalidArgument)
	want("a reserved document id", named(db, doc(db, "notes/__bad__")), codes.InvalidArgument)

	// Numeric ids, and ids that only look reserved, are ordinary.
	for _, id := range []string{"__id7__", "__id-2__", "__id", "_a__", "___"} {
		want("document "+id, map[string]error{"Commit": commit(db, set(doc(db, "notes/"+id)))}, codes.OK)
	}

	ls, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listen := func(db string, tg *pb.Target) {
		t.Helper()
		if err := ls.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: tg}}); err != nil {
			t.Fatal(err)
		}
	}
	query := func(id int32, parent string) *pb.Target {
		return &pb.Target{TargetId: id, TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{Parent: parent,
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: sq}}}}
	}
	listen(other, query(2, parent(other, "")))
	listen(db, query(4, parent(db, "notes/__bad__")))
	listen(db, &pb.Target{TargetId: 6, TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{doc(db, "notes/__bad__")}}}})
	listen(db, query(8, parent(db, "")))
	got, current := map[int32]codes.Code{}, false
	for len(got) < 3 || !current {
		r, err := ls.Recv()
		if err != nil {
			t.Fatalf("the stream ended: %v (%v)", err, got)
		}
		tc := r.GetTargetChange()
		switch tc.GetTargetChangeType() {
		case pb.TargetChange_REMOVE:
			got[tc.GetTargetIds()[0]] = codes.Code(tc.GetCause().GetCode())
		case pb.TargetChange_CURRENT:
			current = current || slices.Contains(tc.GetTargetIds(), 8)
		}
	}
	if got[2] != codes.NotFound || got[4] != codes.InvalidArgument || got[6] != codes.InvalidArgument {
		t.Errorf("listen: %v", got)
	}
}
