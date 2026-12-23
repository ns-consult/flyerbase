package firestoreapi

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/metadata"
)

// NaN and the infinities are Firestore doubles JSON can't hold: they round
// trip as doubles (in arrays and maps too), and IS_NAN / IS_NOT_NAN find
// them.
func TestNonFiniteDoubles(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	dbl := func(f float64) *pb.Value { return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}} }
	docs := map[string]float64{"nan": math.NaN(), "inf": math.Inf(1), "ninf": math.Inf(-1), "one": 1.5}
	var ws []*pb.Write
	for id, f := range docs {
		ws = append(ws, &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: root + "/notes/" + id, Fields: map[string]*pb.Value{
			"x":    dbl(f),
			"list": {ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: []*pb.Value{dbl(f)}}}},
			"m":    {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: map[string]*pb.Value{"y": dbl(f)}}}},
		}}}})
	}
	if _, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: ws}); err != nil {
		t.Fatal(err)
	}
	same := func(a, b float64) bool { return a == b || (math.IsNaN(a) && math.IsNaN(b)) }
	for id, f := range docs {
		d, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: root + "/notes/" + id})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []*pb.Value{d.Fields["x"], d.Fields["list"].GetArrayValue().GetValues()[0], d.Fields["m"].GetMapValue().GetFields()["y"]} {
			if _, ok := v.GetValueType().(*pb.Value_DoubleValue); !ok || !same(v.GetDoubleValue(), f) {
				t.Errorf("%s: got %v, want double %v", id, v, f)
			}
		}
	}
	run := func(op pb.StructuredQuery_UnaryFilter_Operator) []string {
		t.Helper()
		st, err := g.RunQuery(ctx, &pb.RunQueryRequest{Parent: root, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
			From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}},
			Where: &pb.StructuredQuery_Filter{FilterType: &pb.StructuredQuery_Filter_UnaryFilter{UnaryFilter: &pb.StructuredQuery_UnaryFilter{
				Op: op, OperandType: &pb.StructuredQuery_UnaryFilter_Field{Field: &pb.StructuredQuery_FieldReference{FieldPath: "x"}}}}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for {
			r, err := st.Recv()
			if errors.Is(err, io.EOF) {
				return ids
			}
			if err != nil {
				t.Fatal(err)
			}
			if d := r.GetDocument(); d != nil {
				ids = append(ids, d.GetName()[len(root+"/notes/"):])
			}
		}
	}
	if got := run(pb.StructuredQuery_UnaryFilter_IS_NAN); len(got) != 1 || got[0] != "nan" {
		t.Errorf("IS_NAN: %v", got)
	}
	if got := run(pb.StructuredQuery_UnaryFilter_IS_NOT_NAN); len(got) != 3 {
		t.Errorf("IS_NOT_NAN: %v", got)
	}

	// Sums, averages and numeric transforms take them as numbers.
	x := &pb.StructuredQuery_FieldReference{FieldPath: "x"}
	ast, err := g.RunAggregationQuery(ctx, &pb.RunAggregationQueryRequest{Parent: root,
		QueryType: &pb.RunAggregationQueryRequest_StructuredAggregationQuery{StructuredAggregationQuery: &pb.StructuredAggregationQuery{
			QueryType: &pb.StructuredAggregationQuery_StructuredQuery{StructuredQuery: &pb.StructuredQuery{
				From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "notes"}}}},
			Aggregations: []*pb.StructuredAggregationQuery_Aggregation{
				{Alias: "sum", Operator: &pb.StructuredAggregationQuery_Aggregation_Sum_{Sum: &pb.StructuredAggregationQuery_Aggregation_Sum{Field: x}}},
				{Alias: "avg", Operator: &pb.StructuredAggregationQuery_Aggregation_Avg_{Avg: &pb.StructuredAggregationQuery_Aggregation_Avg{Field: x}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	ar, err := ast.Recv()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"sum", "avg"} {
		if v := ar.GetResult().GetAggregateFields()[a]; !math.IsNaN(v.GetDoubleValue()) {
			t.Errorf("%s: %v, want NaN", a, v)
		}
	}
	res, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{{
		Operation:  &pb.Write_Update{Update: &pb.Document{Name: root + "/notes/nan"}},
		UpdateMask: &pb.DocumentMask{},
		UpdateTransforms: []*pb.DocumentTransform_FieldTransform{{FieldPath: "x",
			TransformType: &pb.DocumentTransform_FieldTransform_Minimum{Minimum: &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: 5}}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if v := res.GetWriteResults()[0].GetTransformResults()[0]; !math.IsNaN(v.GetDoubleValue()) {
		t.Errorf("minimum with NaN: %v", v)
	}
}
