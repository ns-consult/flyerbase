package firestoreapi

import (
	"context"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

// Commits Firestore takes that the Data API alone would refuse: no writes,
// a delete of a missing document, a new document of transforms only, and the JS
// SDK's verify writes for documents a transaction read and didn't write.
func TestCommitEdgeCases(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	name := func(id string) string { return root + "/notes/" + id }
	set := func(id string, n int64) *pb.Write {
		return &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: name(id), Fields: map[string]*pb.Value{
			"n": {ValueType: &pb.Value_IntegerValue{IntegerValue: n}}}}}}
	}
	commit := func(tx []byte, ws ...*pb.Write) (*pb.CommitResponse, error) {
		return g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: ws, Transaction: tx})
	}
	get := func(id string, tx []byte) *pb.Document {
		t.Helper()
		r := &pb.GetDocumentRequest{Name: name(id)}
		if tx != nil {
			r.ConsistencySelector = &pb.GetDocumentRequest_Transaction{Transaction: tx}
		}
		d, err := g.GetDocument(ctx, r)
		if err != nil && status.Code(err) != codes.NotFound {
			t.Fatal(err)
		}
		return d
	}
	begin := func() []byte {
		t.Helper()
		bt, err := g.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		return bt.GetTransaction()
	}
	verify := func(id string, d *pb.Document) *pb.Write {
		w := &pb.Write{CurrentDocument: &pb.Precondition{ConditionType: &pb.Precondition_UpdateTime{UpdateTime: d.GetUpdateTime()}}}
		w.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 5, protowire.BytesType), name(id)))
		return w
	}

	if r, err := commit(nil); err != nil || r.GetCommitTime() == nil {
		t.Fatalf("empty commit: %v %v", r, err)
	}
	if _, err := commit(nil, &pb.Write{Operation: &pb.Write_Delete{Delete: name("nothing")}}, set("a", 1)); err != nil {
		t.Fatalf("delete of a missing document: %v", err)
	}
	if n := get("a", nil).GetFields()["n"].GetIntegerValue(); n != 1 {
		t.Fatalf("the batch's other write: n = %d", n)
	}
	// set(doc, {tags: arrayUnion("x")}) on a new document: no fields, one
	// transform.
	onlyTransforms := &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: name("c")}},
		UpdateTransforms: []*pb.DocumentTransform_FieldTransform{{FieldPath: "tags",
			TransformType: &pb.DocumentTransform_FieldTransform_AppendMissingElements{AppendMissingElements: &pb.ArrayValue{
				Values: []*pb.Value{{ValueType: &pb.Value_StringValue{StringValue: "x"}}}}}}}}
	if _, err := commit(nil, onlyTransforms); err != nil {
		t.Fatalf("a new document of transforms only: %v", err)
	}
	if tags := get("c", nil).GetFields()["tags"].GetArrayValue().GetValues(); len(tags) != 1 || tags[0].GetStringValue() != "x" {
		t.Fatalf("a new document of transforms only: tags %v", tags)
	}

	// A verify of an unchanged read lets the commit through; of a changed
	// one, it fails the commit, writes and all.
	tx := begin()
	if _, err := commit(tx, verify("a", get("a", tx)), set("b", 1)); err != nil {
		t.Fatalf("verify, unchanged: %v", err)
	}
	tx = begin()
	read := get("a", tx)
	if _, err := commit(nil, set("a", 2)); err != nil {
		t.Fatal(err)
	}
	_, err := commit(tx, verify("a", read), set("b", 2))
	if c := status.Code(err); c != codes.Aborted && c != codes.FailedPrecondition {
		t.Fatalf("verify, changed: %v, want aborted or failed precondition", err)
	}
	if n := get("b", nil).GetFields()["n"].GetIntegerValue(); n != 1 {
		t.Fatalf("a failed verify wrote b: n = %d", n)
	}

	// A transaction that only reads commits with no writes, if its reads hold.
	tx = begin()
	get("a", tx)
	if _, err := commit(tx); err != nil {
		t.Fatalf("read-only transaction: %v", err)
	}
	tx = begin()
	get("a", tx)
	if _, err := commit(nil, set("a", 3)); err != nil {
		t.Fatal(err)
	}
	if _, err := commit(tx); status.Code(err) != codes.Aborted {
		t.Fatalf("read-only transaction after a change: %v, want aborted", err)
	}
}
