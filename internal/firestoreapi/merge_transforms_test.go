package firestoreapi

import (
	"context"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// A field may be in the mask and be transformed, as in
// setDoc(ref, {n: increment(1)}, {mergeFields: ["n"]}). The mask applies
// first, then the transform, so what the document held doesn't count. The
// wants are what Google's emulator (v1.23.0) answers.
func TestMergeFieldsWithTransforms(t *testing.T) {
	s := start(t)
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"

	integer := func(n int64) *pb.Value { return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: n}} }
	double := func(f float64) *pb.Value { return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}} }
	list := func(ns ...int64) *pb.ArrayValue {
		a := &pb.ArrayValue{}
		for _, n := range ns {
			a.Values = append(a.Values, integer(n))
		}
		return a
	}
	array := func(ns ...int64) *pb.Value {
		return &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: list(ns...)}}
	}
	null := &pb.Value{ValueType: &pb.Value_NullValue{}}
	type fields = map[string]*pb.Value
	inc := func(v *pb.Value) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{FieldPath: "n", TransformType: &pb.DocumentTransform_FieldTransform_Increment{Increment: v}}
	}
	for i, c := range []struct {
		name   string
		data   fields
		mask   []string
		tr     *pb.DocumentTransform_FieldTransform
		want   fields // the fields that end up other than stored
		result *pb.Value
	}{
		{"increment", nil, []string{"n"}, inc(integer(1)), fields{"n": integer(1)}, integer(1)},
		{"increment of a value", fields{"n": integer(10)}, []string{"n"}, inc(integer(1)), fields{"n": integer(11)}, integer(11)},
		{"increment by a double", nil, []string{"n"}, inc(double(2)), fields{"n": double(2)}, double(2)},
		{"increment beside another field", fields{"m": integer(9)}, []string{"n", "m"}, inc(integer(1)),
			fields{"n": integer(1), "m": integer(9)}, integer(1)},
		{"maximum", nil, []string{"n"}, &pb.DocumentTransform_FieldTransform{FieldPath: "n",
			TransformType: &pb.DocumentTransform_FieldTransform_Maximum{Maximum: integer(3)}}, fields{"n": integer(3)}, integer(3)},
		{"minimum", nil, []string{"n"}, &pb.DocumentTransform_FieldTransform{FieldPath: "n",
			TransformType: &pb.DocumentTransform_FieldTransform_Minimum{Minimum: integer(8)}}, fields{"n": integer(8)}, integer(8)},
		{"array union", nil, []string{"a"}, &pb.DocumentTransform_FieldTransform{FieldPath: "a",
			TransformType: &pb.DocumentTransform_FieldTransform_AppendMissingElements{AppendMissingElements: list(2)}}, fields{"a": array(2)}, null},
		{"array removal", nil, []string{"a"}, &pb.DocumentTransform_FieldTransform{FieldPath: "a",
			TransformType: &pb.DocumentTransform_FieldTransform_RemoveAllFromArray{RemoveAllFromArray: list(1)}}, fields{"a": array()}, null},
	} {
		for _, stored := range []bool{true, false} {
			t.Run(c.name+map[bool]string{true: ", stored", false: ", missing"}[stored], func(t *testing.T) {
				name := root + "/notes/mt" + string(rune('a'+i)) + map[bool]string{true: "1", false: "0"}[stored]
				want := fields{}
				if stored {
					want = fields{"n": integer(5), "a": array(1), "k": integer(7)}
					if _, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{
						{Operation: &pb.Write_Update{Update: &pb.Document{Name: name, Fields: want}}}}}); err != nil {
						t.Fatal(err)
					}
				}
				for k, v := range c.want {
					want[k] = v
				}
				r, err := g.Commit(ctx, &pb.CommitRequest{Database: db, Writes: []*pb.Write{{
					Operation:        &pb.Write_Update{Update: &pb.Document{Name: name, Fields: c.data}},
					UpdateMask:       &pb.DocumentMask{FieldPaths: c.mask},
					UpdateTransforms: []*pb.DocumentTransform_FieldTransform{c.tr},
				}}})
				if err != nil {
					t.Fatal(err)
				}
				if tr := r.GetWriteResults()[0].GetTransformResults(); len(tr) != 1 || !proto.Equal(tr[0], c.result) {
					t.Errorf("transform results %v, want %v", tr, c.result)
				}
				d, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name})
				if err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(&pb.Document{Fields: d.GetFields()}, &pb.Document{Fields: want}) {
					t.Errorf("fields %v, want %v", d.GetFields(), want)
				}
			})
		}
	}
}
