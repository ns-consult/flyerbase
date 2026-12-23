package firestoreapi

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Requests Firestore refuses get its code, and its words where apps and the
// SDKs' tests match on them.
func TestErrorsAsFirestore(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	want := func(what string, err error, code codes.Code, msg string) {
		t.Helper()
		if status.Code(err) != code || !strings.Contains(status.Convert(err).Message(), msg) {
			t.Errorf("%s: %v, want %s %q", what, err, code, msg)
		}
	}
	str := func(v string) *pb.Value { return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: v}} }
	set := func(name string) *pb.Write {
		return &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: name, Fields: map[string]*pb.Value{"v": str("a")}}}}
	}
	update := func(name string) *pb.Write {
		w := set(name)
		w.UpdateMask = &pb.DocumentMask{FieldPaths: []string{"v"}}
		w.CurrentDocument = &pb.Precondition{ConditionType: &pb.Precondition_Exists{Exists: true}}
		return w
	}
	del := func(name string) *pb.Write { return &pb.Write{Operation: &pb.Write_Delete{Delete: name}} }
	commit := func(ws ...*pb.Write) error {
		_, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: ws})
		return err
	}

	// An update after a delete in the same commit is a bad commit; an
	// update of a document that isn't there is a missing document.
	there, missing := root+"/notes/there", root+"/notes/missing"
	if err := commit(set(there)); err != nil {
		t.Fatal(err)
	}
	want("delete then update", commit(del(there), update(there)), codes.InvalidArgument, "")
	want("delete then update of a missing document", commit(del(missing), update(missing)), codes.InvalidArgument, "")
	want("update of a missing document", commit(update(missing)), codes.NotFound, "")
	want("update then delete of a missing document", commit(update(missing), del(missing)), codes.NotFound, "")

	// An empty document takes updates like any other.
	empty := root + "/notes/empty"
	if err := commit(&pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: empty}}}); err != nil {
		t.Fatal(err)
	}
	if err := commit(update(empty)); err != nil {
		t.Errorf("updating an empty document: %v", err)
	}

	field := func(f string) *pb.StructuredQuery_FieldReference {
		return &pb.StructuredQuery_FieldReference{FieldPath: f}
	}
	order := func(f string) *pb.StructuredQuery_Order { return &pb.StructuredQuery_Order{Field: field(f)} }
	filter := func(f string, op pb.StructuredQuery_FieldFilter_Operator, v *pb.Value) *pb.StructuredQuery_Filter {
		return &pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_FieldFilter{
			FieldFilter: &pb.StructuredQuery_FieldFilter{Field: field(f), Op: op, Value: v}}}
	}
	and := func(fs ...*pb.StructuredQuery_Filter) *pb.StructuredQuery_Filter {
		return &pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_CompositeFilter{
			CompositeFilter: &pb.StructuredQuery_CompositeFilter{Op: pb.StructuredQuery_CompositeFilter_AND, Filters: fs}}}
	}
	from := func(id string, all bool) []*pb.StructuredQuery_CollectionSelector {
		return []*pb.StructuredQuery_CollectionSelector{{CollectionId: id, AllDescendants: all}}
	}
	query := func(q *pb.StructuredQuery) ([]string, error) {
		st, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: root, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: q}})
		if err != nil {
			return nil, err
		}
		var ids []string
		for {
			r, err := st.Recv()
			if errors.Is(err, io.EOF) {
				return ids, nil
			}
			if err != nil {
				return nil, err
			}
			if d := r.GetDocument(); d != nil {
				ids = append(ids, relPath(d.GetName()))
			}
		}
	}
	name := &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: there}}
	ne, eq := pb.StructuredQuery_FieldFilter_NOT_EQUAL, pb.StructuredQuery_FieldFilter_EQUAL

	_, err := query(&pb.StructuredQuery{From: from("notes", false), Where: filter("v", ne, str("z")),
		OrderBy: []*pb.StructuredQuery_Order{order("__name__"), order("v")}})
	want("an order after the key", err, codes.InvalidArgument, "order by clause cannot contain more fields after the key")
	const keyMsg = "Equality on key is not allowed if there are other inequality fields and key does not appear in inequalities."
	_, err = query(&pb.StructuredQuery{From: from("notes", false), Where: and(filter("v", ne, str("z")), filter("__name__", eq, name))})
	want("key equality beside an inequality", err, codes.InvalidArgument, keyMsg)
	for what, w := range map[string]*pb.StructuredQuery_Filter{
		"key equality beside an equality":      and(filter("v", eq, str("a")), filter("__name__", eq, name)),
		"key equality beside a key inequality": and(filter("v", ne, str("z")), filter("__name__", eq, name), filter("__name__", ne, &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: missing}})),
	} {
		if ids, err := query(&pb.StructuredQuery{From: from("notes", false), Where: w}); err != nil || !slices.Equal(ids, []string{"notes/there"}) {
			t.Errorf("%s: %v %v", what, ids, err)
		}
	}
	_, err = query(&pb.StructuredQuery{From: from("__badpath__", false)})
	want("a reserved collection id", err, codes.InvalidArgument, "reserved")
	aggregate := func(coll string, n int) error {
		aq := &pb.StructuredAggregationQuery{QueryType: &pb.StructuredAggregationQuery_StructuredQuery{
			StructuredQuery: &pb.StructuredQuery{From: from(coll, false)}}}
		for i := range n {
			aq.Aggregations = append(aq.Aggregations, &pb.StructuredAggregationQuery_Aggregation{Alias: string(rune('a' + i)),
				Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}}})
		}
		st, err := g.RunAggregationQuery(ctx, &pb.RunAggregationQueryRequest{Parent: root,
			QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{StructuredAggregationQuery: aq}})
		if err != nil {
			return err
		}
		_, err = st.Recv()
		return err
	}
	want("a count over a reserved collection id", aggregate("__badpath__", 1), codes.InvalidArgument, "reserved")
	want("six aggregations", aggregate("notes", 6), codes.InvalidArgument, "maximum number of aggregations")
	if err := aggregate("notes", 5); err != nil {
		t.Errorf("five aggregations: %v", err)
	}

	// A collection group may have any collection id, such as an auto id that
	// starts with a digit; only its own documents match.
	for _, p := range []string{"notes/there/9-x y/1", "notes/there/other/2"} {
		if err := commit(set(root + "/" + p)); err != nil {
			t.Fatal(err)
		}
	}
	if ids, err := query(&pb.StructuredQuery{From: from("9-x y", true)}); err != nil || !slices.Equal(ids, []string{"notes/there/9-x y/1"}) {
		t.Errorf("collection group 9-x y: %v %v", ids, err)
	}

	// A query Listen can't serve fails its own target, with the reason; the
	// stream and its other targets go on.
	ls, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id int32, coll string) {
		t.Helper()
		if err := ls.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{TargetId: id,
			TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{Parent: root, QueryType: &pb.Target_QueryTarget_StructuredQuery{
				StructuredQuery: &pb.StructuredQuery{From: from(coll, false)}}}}}}}); err != nil {
			t.Fatal(err)
		}
	}
	add(2, "__badpath__")
	add(4, "notes")
	rejected, current := false, false
	for !rejected || !current {
		r, err := ls.Recv()
		if err != nil {
			t.Fatalf("the stream ended: %v (rejected %v, current %v)", err, rejected, current)
		}
		tc := r.GetTargetChange()
		switch {
		case tc.GetTargetChangeType() == pb.TargetChange_REMOVE && slices.Contains(tc.GetTargetIds(), 2):
			rejected = true
			want("a listen on a reserved collection id", status.ErrorProto(tc.GetCause()), codes.InvalidArgument, "reserved")
		case tc.GetTargetChangeType() == pb.TargetChange_CURRENT && slices.Contains(tc.GetTargetIds(), 4):
			current = true
		}
	}

	// Server timestamps in one commit are one time.
	stamp := func(id string) *pb.Write {
		w := set(root + "/notes/" + id)
		w.UpdateTransforms = []*pb.DocumentTransform_FieldTransform{{FieldPath: "at",
			TransformType: &pb.DocumentTransform_FieldTransform_SetToServerValue{SetToServerValue: pb.DocumentTransform_FieldTransform_REQUEST_TIME}}}
		return w
	}
	res, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{stamp("t1"), stamp("t2"), stamp("t3")}})
	if err != nil {
		t.Fatal(err)
	}
	first := res.GetWriteResults()[0].GetTransformResults()[0].GetTimestampValue().AsTime()
	for i, r := range res.GetWriteResults() {
		if at := r.GetTransformResults()[0].GetTimestampValue().AsTime(); first.IsZero() || !at.Equal(first) {
			t.Errorf("write %d's server timestamp is %v, the first's %v", i, at, first)
		}
	}
}
