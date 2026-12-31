package firestoreapi

import (
	"math"
	"strings"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/query"
)

// maxNearest is the most documents that findNearest returns, as in Firestore.
const maxNearest = 1000

var measures = map[pb.StructuredQuery_FindNearest_DistanceMeasure]string{
	pb.StructuredQuery_FindNearest_EUCLIDEAN:   query.Euclidean,
	pb.StructuredQuery_FindNearest_COSINE:      query.Cosine,
	pb.StructuredQuery_FindNearest_DOT_PRODUCT: query.DotProduct,
}

// nearest adds a query's findNearest to its plan. What it refuses, Firestore does too,
// in the same words.
func (p *plan) nearest(sq *pb.StructuredQuery, n *pb.StructuredQuery_FindNearest) error {
	bad := func(msg string) error { return status.Error(codes.InvalidArgument, msg) }
	switch {
	case sq.GetStartAt() != nil || sq.GetEndAt() != nil:
		return bad("A cursor cannot be used with FindNearest")
	case sq.GetLimit() != nil:
		return bad("A query limit cannot be used with FindNearest")
	case p.offset != 0:
		return bad("A query offset cannot be used with FindNearest")
	case n.GetLimit().GetValue() < 1 || n.GetLimit().GetValue() > maxNearest:
		return bad("FindNearest.limit must be a positive integer of no more than 1000")
	}
	measure, ok := measures[n.GetDistanceMeasure()]
	if !ok {
		return bad("Unknown Distance Measure.")
	}
	v, err := vector(n.GetQueryVector())
	if err != nil {
		return err
	}
	if f := n.GetDistanceResultField(); f != "" {
		// A field of the document itself, whatever its name: m.d isn't d in m.
		if segs := fieldSegs(f); len(segs) == 1 {
			f = segs[0]
		}
		if reservedID(f) {
			return status.Errorf(codes.InvalidArgument, "The distanceResultField.property.name %q is reserved.", f)
		}
		p.distance = f
	}
	p.limit = int(n.GetLimit().GetValue())
	p.q.Nearest = &query.Nearest{Field: fieldPath(n.GetVectorField().GetFieldPath()), Vector: v, Measure: measure}
	if t := n.GetDistanceThreshold(); t != nil {
		p.q.Nearest.Threshold = &t.Value
	}
	return nil
}

// vector is a query vector, which the SDKs send as they store one.
func vector(v *pb.Value) ([]float64, error) {
	bad := func(msg string) ([]float64, error) { return nil, status.Error(codes.InvalidArgument, msg) }
	f := v.GetMapValue().GetFields()
	if f["__type__"].GetStringValue() != "__vector__" || f["value"].GetArrayValue() == nil {
		return bad("Query Value must be of type vector.")
	}
	vs := f["value"].GetArrayValue().GetValues()
	switch {
	case len(vs) == 0:
		return bad("Cannot have a zero length vector.")
	case len(vs) > query.MaxDimensions:
		return bad("Vectors must be at most 2048 dimensions.")
	}
	out := make([]float64, len(vs))
	for i, e := range vs {
		d, ok := e.GetValueType().(*pb.Value_DoubleValue)
		if !ok {
			return bad("Vector must only contain values of type 'double'")
		}
		if unspellable(e) {
			return bad("a query vector can't contain NaN or an infinity")
		}
		out[i] = d.DoubleValue
	}
	return out, nil
}

// distanceValue is a result's distance: NaN where there is none, as by the angle of a
// vector of zeros.
func distanceValue(d any) *pb.Value {
	f := math.NaN()
	switch d := d.(type) {
	case float64:
		f = d
	case interface{ Float64() (float64, error) }: // json.Number
		f, _ = d.Float64()
	case string:
		if strings.HasSuffix(d, "Infinity") {
			f, _ = query.ParseDouble(d)
		}
	}
	return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
}
