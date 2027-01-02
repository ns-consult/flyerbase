package flyerbase

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GeoPoint is a place on the globe, in degrees.
type GeoPoint struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

// MarshalJSON writes the document's path, as documents hold a reference.
func (d DocumentRef) MarshalJSON() ([]byte, error) { return json.Marshal(d.Path) }

// The types of values that JSON has none for (docs/data-api.md, "Value types").
const (
	typeTimestamp = "timestamp"
	typeBytes     = "bytes"
	typeReference = "reference"
	typeGeoPoint  = "geopoint"
	typeDouble    = "double"
)

// timestampLayout is how documents hold a time: in UTC and to the microsecond, so
// that the order of the texts is that of the times.
const timestampLayout = "2006-01-02T15:04:05.000000Z"

var plainSegment = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_-]*|[0-9]+)$`)

// typeKey is a field's name as a part of a path in a type map.
func typeKey(name string) string {
	if plainSegment.MatchString(name) {
		return name
	}
	return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(name) + "`"
}

// encode returns v as the Data API takes it and adds to types, by their path
// from at, the values in it that are not plain JSON.
func encode(v any, at string, types map[string]string) any {
	switch x := v.(type) {
	case nil, string, bool, int, int64, json.Number:
		return v
	case time.Time:
		types[at] = typeTimestamp
		return x.UTC().Format(timestampLayout)
	case []byte:
		if x == nil {
			return nil
		}
		types[at] = typeBytes
		return base64.StdEncoding.EncodeToString(x)
	case DocumentRef:
		types[at] = typeReference
		return x.Path
	case GeoPoint:
		types[at] = typeGeoPoint
		return x
	case float64:
		switch {
		case math.IsNaN(x):
			types[at] = typeDouble
			return "NaN"
		case math.IsInf(x, 0):
			types[at] = typeDouble
			if x < 0 {
				return "-Infinity"
			}
			return "Infinity"
		}
		return v
	case json.Marshaler:
		if r := reflect.ValueOf(v); r.Kind() != reflect.Pointer || r.IsNil() {
			return v
		}
	}
	join := func(name string) string {
		if at == "" {
			return name
		}
		return at + "." + name
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Pointer:
		if r.IsNil() {
			return nil
		}
		switch r.Interface().(type) {
		case *time.Time, *DocumentRef, *GeoPoint:
			return encode(r.Elem().Interface(), at, types)
		}
	case reflect.Map:
		if r.IsNil() || r.Type().Key().Kind() != reflect.String {
			return v
		}
		out := make(map[string]any, r.Len())
		for it := r.MapRange(); it.Next(); {
			k := it.Key().String()
			out[k] = encode(it.Value().Interface(), join(typeKey(k)), types)
		}
		return out
	case reflect.Slice, reflect.Array:
		if r.Kind() == reflect.Slice && (r.IsNil() || r.Type().Elem().Kind() == reflect.Uint8) {
			return v
		}
		out := make([]any, r.Len())
		for i := range out {
			out[i] = encode(r.Index(i).Interface(), join(strconv.Itoa(i)), types)
		}
		return out
	}
	return v
}

// encodeData is encode for a document's fields. With paths, the names in data are
// field paths, as Update takes them, and go into the type map as they are.
func encodeData(data Data, paths bool) (Data, map[string]string) {
	if data == nil {
		return nil, nil
	}
	types := map[string]string{}
	out := make(Data, len(data))
	for k, v := range data {
		at := k
		if !paths {
			at = typeKey(k)
		}
		out[k] = encode(v, at, types)
	}
	if len(types) == 0 {
		return out, nil
	}
	return out, types
}

// encodeValue is encode for one value, whose path is "value". only, if given, is the
// one type that its reader takes.
func encodeValue(v any, only string) (any, map[string]string) {
	types := map[string]string{}
	out := encode(v, "value", types)
	maps.DeleteFunc(types, func(_, t string) bool { return only != "" && t != only })
	if len(types) == 0 {
		return out, nil
	}
	return out, types
}

// decodeData puts the values that types names into data, which it changes.
func (c *Client) decodeData(data Data, types map[string]string) error {
	for path, t := range types {
		if err := c.decodeAt(data, typePath(path), t); err != nil {
			return fmt.Errorf("flyerbase: the field %s: %w", path, err)
		}
	}
	return nil
}

// decodeAt decodes the value at path in v, a map or a list. What isn't there is left out.
func (c *Client) decodeAt(v any, path []string, t string) error {
	for i, seg := range path {
		last := i == len(path)-1
		switch x := v.(type) {
		case map[string]any:
			if !last {
				v = x[seg]
				continue
			}
			if old, ok := x[seg]; ok {
				d, err := c.decode(old, t)
				if err != nil {
					return err
				}
				x[seg] = d
			}
		case []any:
			n, err := strconv.Atoi(seg)
			if err != nil || n < 0 || n >= len(x) {
				return nil
			}
			if !last {
				v = x[n]
				continue
			}
			d, err := c.decode(x[n], t)
			if err != nil {
				return err
			}
			x[n] = d
		default:
			return nil
		}
	}
	return nil
}

// decode is the Go value of a value of type t. One of a type that this client
// doesn't know stays as it is.
func (c *Client) decode(v any, t string) (any, error) {
	s, isText := v.(string)
	switch {
	case t == typeTimestamp && isText:
		at, err := time.Parse(time.RFC3339Nano, s)
		return at.UTC(), err
	case t == typeBytes && isText:
		return base64.StdEncoding.DecodeString(s)
	case t == typeReference && isText:
		return DocumentRef{c: c, Path: s}, nil
	case t == typeDouble && isText:
		return strconv.ParseFloat(s, 64)
	case t == typeGeoPoint:
		if m, ok := v.(map[string]any); ok {
			lat, _ := m["latitude"].(float64)
			lng, _ := m["longitude"].(float64)
			return GeoPoint{Latitude: lat, Longitude: lng}, nil
		}
	}
	return v, nil
}

// typePath is the segments of a path in a type map.
func typePath(k string) []string {
	var segs []string
	var b strings.Builder
	quoted := false
	for i := 0; i < len(k); i++ {
		switch {
		case k[i] == '`':
			quoted = !quoted
		case quoted && k[i] == '\\' && i+1 < len(k):
			i++
			b.WriteByte(k[i])
		case k[i] == '.' && !quoted:
			segs = append(segs, b.String())
			b.Reset()
		default:
			b.WriteByte(k[i])
		}
	}
	return append(segs, b.String())
}
