package firestoreapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// vectorValue is a vector as the SDKs send it.
func vectorValue(fs ...float64) *pb.Value {
	a := &pb.ArrayValue{}
	for _, f := range fs {
		a.Values = append(a.Values, &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}})
	}
	return &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{
		"__type__": {ValueType: &pb.Value_StringValue{StringValue: "__vector__"}},
		"value":    {ValueType: &pb.Value_ArrayValue{ArrayValue: a}},
	}}}}
}

// The answers and the refusals are those of Firestore's emulator.
func TestFindNearest(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer owner"), 30*time.Second)
	defer cancel()
	db := "projects/" + testProject + "/databases/(default)"
	parent := db + "/documents"
	num := func(n int64) *pb.Value { return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: n}} }
	var writes []*pb.Write
	docs := map[string]map[string]*pb.Value{
		"notes/a":        {"v": vectorValue(1, 0), "k": num(1)},
		"notes/b":        {"v": vectorValue(0, 1), "k": num(1)},
		"notes/c":        {"v": vectorValue(3, 3), "k": num(2)},
		"notes/d":        {"v": vectorValue(1, 2, 3), "k": num(1)},
		"notes/f":        {"k": num(1)},
		"notes/g":        {"v": vectorValue(0, 0), "k": num(1)},
		"notes/a/sub/s1": {"v": vectorValue(1, 1)},
	}
	for p, f := range docs {
		writes = append(writes, &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: parent + "/" + p, Fields: f}}})
	}
	if _, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: writes}); err != nil {
		t.Fatal(err)
	}
	read, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: parent + "/notes/a"})
	if err != nil || !proto.Equal(read.Fields["v"], vectorValue(1, 0)) {
		t.Fatalf("a vector reads back as %v %v", read, err)
	}

	plain := jsonToValue(map[string]any{"__type__": "__vector__", "value": []any{json.Number("1"), json.Number("0")}}, "v", nil, db)
	if !proto.Equal(plain, vectorValue(1, 0)) {
		t.Errorf("a vector written without types reads back as %v", plain)
	}

	field := func(p string) *pb.StructuredQuery_FieldReference {
		return &pb.StructuredQuery_FieldReference{FieldPath: p}
	}
	type change = func(*pb.StructuredQuery, *pb.StructuredQuery_FindNearest)
	build := func(f change) *pb.StructuredQuery {
		n := &pb.StructuredQuery_FindNearest{VectorField: field("v"), QueryVector: vectorValue(1, 0), Limit: wrapperspb.Int32(10),
			DistanceMeasure: pb.StructuredQuery_FindNearest_EUCLIDEAN, DistanceResultField: "dist"}
		q := &pb.StructuredQuery{From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}}, FindNearest: n}
		if f != nil {
			f(q, n)
		}
		return q
	}
	run := func(under string, q *pb.StructuredQuery) (string, error) {
		st, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: parent + under, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: q}})
		if err != nil {
			return "", err
		}
		var out []string
		for {
			r, err := st.Recv()
			if err != nil {
				return "", err
			}
			if d := r.GetDocument(); d != nil {
				one := d.Name[strings.LastIndex(d.Name, "/")+1:]
				if v, ok := d.Fields[q.GetFindNearest().GetDistanceResultField()]; ok {
					one += fmt.Sprintf("=%.4g", v.GetDoubleValue())
				}
				if len(q.GetSelect().GetFields()) > 0 {
					one += fmt.Sprintf("(%d)", len(d.Fields))
				}
				out = append(out, one)
			}
			if r.GetDone() {
				return strings.Join(out, " "), nil
			}
		}
	}
	pick := func(fs ...string) change {
		return func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) {
			q.Select = &pb.StructuredQuery_Projection{}
			for _, f := range fs {
				q.Select.Fields = append(q.Select.Fields, field(f))
			}
		}
	}
	for _, c := range []struct {
		name, under string
		f           change
		want        string
	}{
		{"euclidean", "", nil, "a=0 g=1 b=1.414 c=3.606"},
		{"cosine", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.DistanceMeasure = pb.StructuredQuery_FindNearest_COSINE
		}, "a=0 c=0.2929 b=1 g=NaN"},
		{"dot product, threshold", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.DistanceMeasure, n.DistanceThreshold = pb.StructuredQuery_FindNearest_DOT_PRODUCT, wrapperspb.Double(1)
		}, "c=3 a=1"},
		{"threshold", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.DistanceThreshold = wrapperspb.Double(1)
		}, "a=0 g=1"},
		{"limit", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.Limit = wrapperspb.Int32(2) }, "a=0 g=1"},
		{"filter", "", func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) {
			q.Where = &pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_FieldFilter{FieldFilter: &pb.StructuredQuery_FieldFilter{
				Field: field("k"), Op: pb.StructuredQuery_FieldFilter_EQUAL, Value: num(2)}}}
		}, "c=3.606"},
		{"no result field", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.DistanceResultField = "" }, "a g b c"},
		{"over a field", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.DistanceResultField = "k" }, "a=0 g=1 b=1.414 c=3.606"},
		{"a dot in its name", "", func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.DistanceResultField = "m.d" }, "a=0 g=1 b=1.414 c=3.606"},
		{"fields without it", "", pick("k"), "a(1) g(1) b(1) c(1)"},
		{"fields with it", "", pick("k", "dist"), "a=0(2) g=1(2) b=1.414(2) c=3.606(2)"},
		{"subcollection", "/notes/a", func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) { q.From[0].CollectionId = "sub" }, "s1=1"},
		{"group", "", func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) {
			q.From[0].CollectionId, q.From[0].AllDescendants = "sub", true
		}, "s1=1"},
	} {
		if got, err := run(c.under, build(c.f)); err != nil || got != c.want {
			t.Errorf("%s: got %q %v, want %q", c.name, got, err, c.want)
		}
	}

	for want, f := range map[string]change{
		"A cursor cannot be used with FindNearest": func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) {
			q.OrderBy = []*pb.StructuredQuery_Order{{Field: field("k")}}
			q.EndAt = &pb.Cursor{Values: []*pb.Value{num(1)}}
		},
		"A query limit cannot be used with FindNearest": func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) {
			q.Limit = wrapperspb.Int32(1)
		},
		"A query offset cannot be used with FindNearest": func(q *pb.StructuredQuery, _ *pb.StructuredQuery_FindNearest) { q.Offset = 1 },
		"FindNearest.limit must be a positive integer of no more than 1000": func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.Limit = wrapperspb.Int32(1001)
		},
		"Unknown Distance Measure.": func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.DistanceMeasure = 0 },
		"Query Value must be of type vector.": func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.QueryVector = n.QueryVector.GetMapValue().Fields["value"]
		},
		"Cannot have a zero length vector.": func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.QueryVector = vectorValue() },
		"Vectors must be at most 2048 dimensions.": func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
			n.QueryVector = vectorValue(make([]float64, 2049)...)
		},
		`property.name "__x__" is reserved.`: func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) { n.DistanceResultField = "__x__" },
	} {
		if _, err := run("", build(f)); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %s", err, want)
		}
	}

	st, err := g.RunAggregationQuery(ctx, &pb.RunAggregationQueryRequest{Parent: parent, QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{
		StructuredAggregationQuery: &pb.StructuredAggregationQuery{
			QueryType: &pb.StructuredAggregationQuery_StructuredQuery{StructuredQuery: build(func(_ *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) {
				n.Limit = wrapperspb.Int32(2)
			})},
			Aggregations: []*pb.StructuredAggregationQuery_Aggregation{{Alias: "n",
				Operator: &pb.StructuredAggregationQuery_Aggregation_Count_{Count: &pb.StructuredAggregationQuery_Aggregation_Count{}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := st.Recv(); err != nil || r.GetResult().GetAggregateFields()["n"].GetIntegerValue() != 2 {
		t.Errorf("count: %v %v", r, err)
	}

	// A listener's query is refused, and the stream goes on.
	l, err := g.Listen(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Send(&pb.ListenRequest{Database: db, TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{TargetId: 1,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{Parent: parent, QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: build(nil)}}}}}}); err != nil {
		t.Fatal(err)
	}
	if r, err := l.Recv(); err != nil || r.GetTargetChange().GetCause().GetCode() != int32(codes.Unimplemented) {
		t.Errorf("listen: %v %v", r, err)
	}
}
