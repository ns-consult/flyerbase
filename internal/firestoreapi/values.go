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

// typesField is a sidecar field in each stored document that records the
// Firestore type of every value JSON cannot carry: timestamps, bytes,
// references, geopoints and whole-valued doubles. The values themselves are
// stored in a form Flyerbase can query and order (a timestamp is a fixed
// width RFC 3339 string), and the sidecar restores their types on read.
// The sidecar mirrors the document's shape: {"a": {"b": "timestamp"}} types
// field a.b, and an array element's key is its index. So an update mask
// path p carries its types with the mask path _fstypes.p.
const typesField = "_fstypes"

// sep joins the segments of a value's position while types are collected.
const sep = "\x1f"

// tsLayout keeps Firestore's microseconds in a fixed width, as the Data
// API writes server timestamps (ADR-0016), so timestamps order as strings.
const tsLayout = "2006-01-02T15:04:05.000000Z"

// docToJSON turns Firestore fields into a Flyerbase document.
func docToJSON(fields map[string]*pb.Value, db string) (map[string]any, error) {
	types := map[string]string{}
	out := map[string]any{}
	for k, v := range fields {
		j, err := valueToJSON(v, k, types, db)
		if err != nil {
			return nil, err
		}
		out[k] = j
	}
	if len(types) > 0 {
		out[typesField] = nestTypes(types)
	}
	return out, nil
}

// nestTypes turns collected types, keyed by sep-joined positions, into the
// sidecar's nested form.
func nestTypes(types map[string]string) map[string]any {
	t := map[string]any{}
	for k, v := range types {
		segs := strings.Split(k, sep)
		m := t
		for _, s := range segs[:len(segs)-1] {
			child, ok := m[s].(map[string]any)
			if !ok {
				child = map[string]any{}
				m[s] = child
			}
			m = child
		}
		m[segs[len(segs)-1]] = v
	}
	return t
}

// flatTypes reads a sidecar back into sep-joined positions.
func flatTypes(t map[string]any) map[string]string {
	out := map[string]string{}
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			switch x := v.(type) {
			case string:
				out[prefix+k] = x
			case map[string]any:
				walk(prefix+k+sep, x)
			}
		}
	}
	walk("", t)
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
			return nil, fmt.Errorf("%s: NaN and Infinity do not fit in JSON", at)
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

// jsonToDoc turns a Flyerbase document into Firestore fields.
func jsonToDoc(data map[string]any, db string) map[string]*pb.Value {
	types := map[string]string{}
	if t, ok := data[typesField].(map[string]any); ok {
		types = flatTypes(t)
	}
	out := map[string]*pb.Value{}
	for k, v := range data {
		if k == typesField {
			continue
		}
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

// Versions are Flyerbase log sequences, which order every write in a
// database. Firestore SDKs want timestamps for update and read times, so a
// version is shown as epoch + version microseconds; the mapping is
// monotonic and reversible.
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
