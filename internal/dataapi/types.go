package dataapi

import (
	"encoding/base64"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Firestore value types (ADR-0016). Data stays plain JSON in canonical
// encodings; a document's type map names, by field path, the values that
// are not plain JSON. Array elements are numeric path segments.
const (
	TypeTimestamp = "timestamp" // RFC 3339 UTC, six fraction digits
	TypeBytes     = "bytes"     // standard base64
	TypeReference = "reference" // a document path
	TypeGeoPoint  = "geopoint"  // {"latitude": n, "longitude": n}
	TypeDouble    = "double"    // a number that is a double even when whole
)

// pathsMeet reports whether one path is the other or lies under it.
func pathsMeet(a, b []string) bool {
	n := min(len(a), len(b))
	return slices.Equal(a[:n], b[:n])
}

// typeSegs parses a type map key: a field path in Firestore's syntax,
// where an array position may also be written as a bare number (log.1).
func typeSegs(k string) ([]string, error) {
	s, err := query.TypePath(k)
	if err != nil {
		return nil, fmt.Errorf("%w: types: %w", ErrBadInput, err)
	}
	return s, nil
}

// nextTypes is the type map after a write. A create or set takes the
// write's map. An update or merge keeps the old entries its mask doesn't
// touch (a path, anything under it, or a value it sits in) and takes the
// write's entries for what it does touch; an entry outside the mask is a
// bad request. A server timestamp types its field; other transforms keep
// a double's entry and drop the rest at or under their field: what is in an
// array afterwards is for applyTypedTransforms to say.
func nextTypes(kind string, old, given map[string]string, mask []string, ts []Transform) (map[string]string, error) {
	var out map[string]string
	switch kind {
	case "create", "set":
		out = map[string]string{}
		for k, t := range given {
			s, err := typeSegs(k)
			if err != nil {
				return nil, err
			}
			out[query.FormatTypePath(s)] = t
		}
	case "update":
		masks := make([][]string, len(mask))
		for i, m := range mask {
			masks[i] = fieldSegs(m)
		}
		touched := func(segs []string) bool {
			return slices.ContainsFunc(masks, func(m []string) bool { return pathsMeet(segs, m) })
		}
		// A transformed field is written too, so the write may type it
		// (an increment by a double makes a double).
		transformed := func(segs []string) bool {
			return slices.ContainsFunc(ts, func(tr Transform) bool { return pathsMeet(segs, fieldSegs(tr.Field)) })
		}
		out = map[string]string{}
		for k, t := range old {
			s, err := typeSegs(k)
			if err != nil || !touched(s) {
				out[k] = t
			}
		}
		for k, t := range given {
			s, err := typeSegs(k)
			if err != nil {
				return nil, err
			}
			if !touched(s) && !transformed(s) {
				return nil, fmt.Errorf("%w: types: %s is outside the update mask", ErrBadInput, k)
			}
			out[query.FormatTypePath(s)] = t
		}
	default:
		return nil, nil
	}
	for _, tr := range ts {
		f := fieldSegs(tr.Field)
		keepDouble := tr.Op == TransformIncrement || tr.Op == TransformMaximum || tr.Op == TransformMinimum
		for k, t := range out {
			s, err := typeSegs(k)
			if err != nil {
				continue
			}
			if slices.Equal(s, f) && keepDouble && t == TypeDouble {
				continue
			}
			if pathsMeet(s, f) {
				delete(out, k)
			}
		}
		if tr.Op == TransformServerTimestamp {
			out[query.FormatTypePath(f)] = TypeTimestamp
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// typesBefore is the type map that describes a field in a write's document
// before its transforms: the write's own, or the stored one for a field a
// masked write leaves alone. An entry the write gives for a field it only transforms is about
// the result, so it doesn't count.
func typesBefore(segs []string, masked bool, old, given map[string]string, mask []string) map[string]string {
	if masked && !slices.ContainsFunc(mask, func(m string) bool { return pathsMeet(segs, fieldSegs(m)) }) {
		return old
	}
	return given
}

// checkTypes reports an entry that names a missing value or one of the
// wrong shape.
func checkTypes(doc map[string]any, types map[string]string) error {
	for k, t := range types {
		segs, err := typeSegs(k)
		if err != nil {
			return err
		}
		v, ok := valueAt(doc, segs)
		if !ok {
			return fmt.Errorf("%w: types: no value at %s", ErrBadInput, k)
		}
		if err := checkShape(t, v); err != nil {
			return fmt.Errorf("%w: types: %s: %w", ErrBadInput, k, err)
		}
	}
	return nil
}

// givesDouble reports whether types names the value at segs a double.
func givesDouble(types map[string]string, segs []string) bool {
	for k, t := range types {
		if t != TypeDouble {
			continue
		}
		if s, err := typeSegs(k); err == nil && slices.Equal(s, segs) {
			return true
		}
	}
	return false
}

// roundDoubles is doc with its values of type double as float64s: a whole
// number that isn't one is rounded. It doesn't change doc.
func roundDoubles(doc map[string]any, types map[string]string) map[string]any {
	for k, t := range types {
		if t != TypeDouble {
			continue
		}
		segs, err := typeSegs(k)
		if err != nil {
			continue
		}
		v, _ := valueAt(doc, segs)
		if n, ok := v.(int64); ok && len(segs) > 0 {
			doc = withValue(doc, segs, float64(n)).(map[string]any)
		}
	}
	return doc
}

// withValue is v with the value at segs, which exists, replaced by n. It
// copies the maps and lists on the way.
func withValue(v any, segs []string, n any) any {
	if len(segs) == 0 {
		return n
	}
	switch x := v.(type) {
	case map[string]any:
		x = maps.Clone(x)
		x[segs[0]] = withValue(x[segs[0]], segs[1:], n)
		return x
	case []any:
		i, _ := strconv.Atoi(segs[0])
		x = slices.Clone(x)
		x[i] = withValue(x[i], segs[1:], n)
		return x
	}
	return v
}

func valueAt(v any, segs []string) (any, bool) {
	for _, s := range segs {
		switch x := v.(type) {
		case map[string]any:
			var ok bool
			if v, ok = x[s]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(x) {
				return nil, false
			}
			v = x[i]
		default:
			return nil, false
		}
	}
	return v, true
}

func checkShape(t string, v any) error {
	switch t {
	case TypeTimestamp:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("a timestamp is a string")
		}
		if _, err := time.Parse(timestampLayout, s); err != nil || len(s) != len(timestampLayout) {
			return fmt.Errorf("a timestamp is UTC RFC 3339 with six fraction digits, like 2026-12-23T01:02:03.456789Z")
		}
	case TypeBytes:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("bytes are a base64 string")
		}
		if _, err := base64.StdEncoding.DecodeString(s); err != nil {
			return fmt.Errorf("bytes are standard base64")
		}
	case TypeReference:
		s, ok := v.(string)
		if !ok || checkDocPath(s) != nil || strings.HasPrefix(s, "/") {
			return fmt.Errorf("a reference is a document path")
		}
	case TypeGeoPoint:
		m, ok := v.(map[string]any)
		lat, ok1 := m["latitude"].(float64)
		lng, ok2 := m["longitude"].(float64)
		if !ok || !ok1 || !ok2 || len(m) != 2 || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
			return fmt.Errorf("a geopoint is {latitude, longitude} in range")
		}
	case TypeDouble:
		switch v {
		case "NaN", "Infinity", "-Infinity":
			// JSON has no NaN or infinities: a double spells them.
			return nil
		}
		if _, ok := event.CompareNumbers(v, v); !ok {
			return fmt.Errorf("a double is a number, \"NaN\", \"Infinity\" or \"-Infinity\"")
		}
	default:
		return fmt.Errorf("unknown type %q", t)
	}
	return nil
}

// typeChanges lists the top-level fields whose type entries differ.
func typeChanges(old, next map[string]string) []string {
	var out []string
	add := func(k string) {
		s, err := typeSegs(k)
		if err != nil || len(s) == 0 {
			return
		}
		f := query.FormatFieldPath(s[:1])
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for k, t := range old {
		if next[k] != t {
			add(k)
		}
	}
	for k, t := range next {
		if old[k] != t {
			add(k)
		}
	}
	slices.Sort(out)
	return out
}

// AfterSet is the types of a document's values after a set that names these.
func AfterSet(types map[string]string) (map[string]string, error) {
	return nextTypes("set", nil, types, nil, nil)
}

// AfterUpdate is a document and the types of its values after an update, for a
// tool that works out what a write leaves. It doesn't change doc.
func AfterUpdate(doc map[string]any, old map[string]string, data map[string]any, types map[string]string, mask []string) (map[string]any, map[string]string, error) {
	if len(mask) == 0 {
		mask = topFields(data)
	}
	next := maps.Clone(doc)
	if next == nil {
		next = map[string]any{}
	}
	applyMask(next, nestFields(data, mask), mask)
	after, err := nextTypes("update", old, types, mask, nil)
	return next, after, err
}
