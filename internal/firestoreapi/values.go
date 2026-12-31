package firestoreapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/genproto/googleapis/type/latlng"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ns-consult/flyerbase/internal/query"
)

// The Firestore type of every value JSON cannot carry (timestamps, bytes,
// references, geopoints and whole-valued doubles) travels in the Data API's
// type map beside the document (ADR-0016), keyed by field path with array
// positions as bare numbers. The values themselves are stored in a form
// Flyerbase can query and order (a timestamp is a fixed width RFC 3339
// string).

// sep joins the segments of a value's position while types are collected.
const sep = "\x1f"

// tsLayout keeps Firestore's microseconds in a fixed width, as the Data
// API writes server timestamps (ADR-0016), so timestamps order as strings.
const tsLayout = "2006-01-02T15:04:05.000000Z"

// docToJSON turns Firestore fields into a Flyerbase document and its type
// map.
func docToJSON(fields map[string]*pb.Value, db string) (map[string]any, map[string]string, error) {
	types := map[string]string{}
	out := map[string]any{}
	for k, v := range fields {
		j, err := valueToJSON(v, k, types, db)
		if err != nil {
			return nil, nil, err
		}
		out[k] = j
	}
	return out, typeMap(types), nil
}

// typeMap turns collected types, keyed by sep-joined positions, into the
// Data API's type map.
func typeMap(types map[string]string) map[string]string {
	if len(types) == 0 {
		return nil
	}
	out := make(map[string]string, len(types))
	for k, v := range types {
		out[query.FormatTypePath(strings.Split(k, sep))] = v
	}
	return out
}

// positions reads a Data API type map back into sep-joined positions.
func positions(types map[string]string) map[string]string {
	out := make(map[string]string, len(types))
	for k, v := range types {
		if segs, err := query.TypePath(k); err == nil {
			out[strings.Join(segs, sep)] = v
		}
	}
	return out
}

func valueToJSON(v *pb.Value, at string, types map[string]string, db string) (any, error) {
	switch x := v.GetValueType().(type) {
	case nil, *pb.Value_NullValue:
		return nil, nil
	case *pb.Value_BooleanValue:
		return x.BooleanValue, nil
	case *pb.Value_IntegerValue:
		return x.IntegerValue, nil
	case *pb.Value_DoubleValue:
		f := x.DoubleValue
		if math.IsNaN(f) || math.IsInf(f, 0) {
			// JSON has no NaN or Infinity: they are stored as the strings
			// "NaN", "Infinity" and "-Infinity", typed double (ADR-0016).
			types[at] = "double"
			return query.SpellDouble(f), nil
		}
		if f == math.Trunc(f) {
			types[at] = "double"
		}
		return f, nil
	case *pb.Value_StringValue:
		return x.StringValue, nil
	case *pb.Value_TimestampValue:
		types[at] = "timestamp"
		return x.TimestampValue.AsTime().UTC().Format(tsLayout), nil
	case *pb.Value_BytesValue:
		types[at] = "bytes"
		return base64.StdEncoding.EncodeToString(x.BytesValue), nil
	case *pb.Value_ReferenceValue:
		types[at] = "reference"
		return relPath(x.ReferenceValue), nil
	case *pb.Value_GeoPointValue:
		types[at] = "geopoint"
		return map[string]any{"latitude": x.GeoPointValue.GetLatitude(), "longitude": x.GeoPointValue.GetLongitude()}, nil
	case *pb.Value_ArrayValue:
		out := make([]any, len(x.ArrayValue.GetValues()))
		for i, e := range x.ArrayValue.GetValues() {
			j, err := valueToJSON(e, at+sep+strconv.Itoa(i), types, db)
			if err != nil {
				return nil, err
			}
			out[i] = j
		}
		return out, nil
	case *pb.Value_MapValue:
		out := map[string]any{}
		for k, e := range x.MapValue.GetFields() {
			j, err := valueToJSON(e, at+sep+k, types, db)
			if err != nil {
				return nil, err
			}
			out[k] = j
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s: unsupported value type %T", at, x)
	}
}

// jsonToDoc turns a Flyerbase document and its type map into Firestore
// fields.
func jsonToDoc(data map[string]any, typeMap map[string]string, db string) map[string]*pb.Value {
	types := positions(typeMap)
	out := map[string]*pb.Value{}
	for k, v := range data {
		out[k] = jsonToValue(v, k, types, db)
	}
	return out
}

func jsonToValue(v any, at string, types map[string]string, db string) *pb.Value {
	switch types[at] {
	case "timestamp":
		if s, ok := v.(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return &pb.Value{ValueType: &pb.Value_TimestampValue{TimestampValue: timestamppb.New(t)}}
			}
		}
	case "bytes":
		if s, ok := v.(string); ok {
			if b, err := base64.StdEncoding.DecodeString(s); err == nil {
				return &pb.Value{ValueType: &pb.Value_BytesValue{BytesValue: b}}
			}
		}
	case "reference":
		if s, ok := v.(string); ok {
			return &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: db + "/documents/" + s}}
		}
	case "geopoint":
		if m, ok := v.(map[string]any); ok {
			lat, _ := num(m["latitude"])
			lng, _ := num(m["longitude"])
			return &pb.Value{ValueType: &pb.Value_GeoPointValue{GeoPointValue: &latlng.LatLng{Latitude: lat, Longitude: lng}}}
		}
	case "double":
		if f, ok := num(v); ok {
			return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
		}
		if f, ok := query.ParseDouble(v); ok {
			return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
		}
	}
	switch x := v.(type) {
	case nil:
		return &pb.Value{ValueType: &pb.Value_NullValue{NullValue: structpb.NullValue_NULL_VALUE}}
	case bool:
		return &pb.Value{ValueType: &pb.Value_BooleanValue{BooleanValue: x}}
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: i}}
		}
		f, _ := x.Float64()
		return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
	case int64:
		return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: x}}
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(x)}}
		}
		return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: x}}
	case string:
		return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: x}}
	case []any:
		vals := make([]*pb.Value, len(x))
		for i, e := range x {
			vals[i] = jsonToValue(e, at+sep+strconv.Itoa(i), types, db)
		}
		return &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: vals}}}
	case map[string]any:
		f := map[string]*pb.Value{}
		for k, e := range x {
			f[k] = jsonToValue(e, at+sep+k, types, db)
		}
		if x["__type__"] == "__vector__" {
			// The SDKs read a vector's numbers as doubles only. Written with another
			// SDK, a whole one has no type that says so.
			for _, e := range f["value"].GetArrayValue().GetValues() {
				if n, ok := e.GetValueType().(*pb.Value_IntegerValue); ok {
					e.ValueType = &pb.Value_DoubleValue{DoubleValue: float64(n.IntegerValue)}
				}
			}
		}
		return &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: f}}}
	}
	return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: fmt.Sprint(v)}}
}

// plainJSON is a value as Flyerbase compares it in a filter or cursor.
func plainJSON(v *pb.Value, db string) (any, error) {
	return valueToJSON(v, "", map[string]string{}, db)
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

// relPath turns projects/p/databases/d/documents/a/b into a/b.
func relPath(name string) string {
	if _, after, ok := strings.Cut(name, "/documents/"); ok {
		return after
	}
	if strings.HasSuffix(name, "/documents") {
		return ""
	}
	return name
}

// The browser and mobile SDKs order their cache by the times in a Listen
// stream and in a Write stream's answers, and never show them to the app. Real
// times can be in another order than the log: the clocks of two replicas
// differ, and so do the moments at which two writes at once took theirs. An SDK
// would then keep an older document. So these two get times that are made from
// log sequences, as epoch + version microseconds, and everybody else gets the
// real ones.
var epoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

func versionTime(v uint64) *timestamppb.Timestamp {
	return timestamppb.New(epoch.Add(time.Duration(v) * time.Microsecond))
}

func timeVersion(t *timestamppb.Timestamp) uint64 {
	d := t.AsTime().Sub(epoch)
	if d < 0 {
		return 0
	}
	return uint64(d / time.Microsecond)
}

// realTimes is where real times begin. This service is younger, and no log
// has so many writes that a version's time would be as late.
var realTimes = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

// updateTime is the time of d's last change.
func (d fbDoc) updateTime() *timestamppb.Timestamp {
	if d.UpdateTime == nil {
		return versionTime(d.Version) // of a projection from before it kept times
	}
	return timestamppb.New(d.UpdateTime.Truncate(time.Microsecond))
}

// updatedAt reports whether t, from a write's precondition, is the time of d's
// last change: a real one, or one made from its version.
func (d fbDoc) updatedAt(t *timestamppb.Timestamp) bool {
	if t.AsTime().Before(realTimes) {
		return timeVersion(t) == d.Version
	}
	return d.updateTime().AsTime().Equal(t.AsTime().Truncate(time.Microsecond))
}

// readNow is the read time of an answer with documents that changed last at
// these times. None of them is later, whatever the clocks say.
func readNow(updated ...*timestamppb.Timestamp) *timestamppb.Timestamp {
	return latest(append(updated, timestamppb.New(time.Now().Truncate(time.Microsecond)))...)
}

// latest is the latest of times, nil if there are none.
func latest(times ...*timestamppb.Timestamp) *timestamppb.Timestamp {
	var out *timestamppb.Timestamp
	for _, t := range times {
		if out == nil || t.AsTime().After(out.AsTime()) {
			out = t
		}
	}
	return out
}

// fieldPath is a Firestore field path as the Data API takes it.
func fieldPath(p string) string {
	// Firestore's field path syntax is the Data API's (backticks quote a
	// segment that is not an identifier), so paths pass through as they are.
	return p
}

// fieldSegs splits a field path into its segments.
func fieldSegs(p string) []string {
	segs, err := query.FieldPath(p)
	if err != nil {
		return strings.Split(p, ".")
	}
	return segs
}
