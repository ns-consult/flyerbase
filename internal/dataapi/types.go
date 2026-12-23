package dataapi

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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
	s, err := query.FieldPath(quoteNumbers(k))
	if err != nil {
		return nil, fmt.Errorf("%w: types: %w", ErrBadInput, err)
	}
	return s, nil
}

// quoteNumbers backtick-quotes bare numeric segments outside backticks.
func quoteNumbers(k string) string {
	var b strings.Builder
	seg := strings.Builder{}
	quoted, inTick := false, false
	flush := func() {
		x := seg.String()
		if !quoted && x != "" && strings.Trim(x, "0123456789") == "" {
			x = "`" + x + "`"
		}
		b.WriteString(x)
		seg.Reset()
		quoted = false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case inTick && c == '\\' && i+1 < len(k):
			seg.WriteByte(c)
			i++
			seg.WriteByte(k[i])
			continue
		case c == '`':
			inTick = !inTick
			quoted = true
		case c == '.' && !inTick:
			flush()
			b.WriteByte('.')
			continue
		}
		seg.WriteByte(c)
	}
	flush()
	return b.String()
}

// typeKey is the canonical key for segments: Firestore's syntax, with
// array positions as bare numbers.
func typeKey(segs []string) string {
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s != "" && strings.Trim(s, "0123456789") == "" {
			parts[i] = s
		} else {
			parts[i] = query.FormatFieldPath([]string{s})
		}
	}
	return strings.Join(parts, ".")
}

// nextTypes is the type map after a write. A create or set takes the
// write's map. An update or merge keeps the old entries its mask doesn't
// touch (a path, anything under it, or a value it sits in) and takes the
// write's entries for what it does touch; an entry outside the mask is a
// bad request. A server timestamp types its field; other transforms keep
// a double's entry and drop the rest at or under their field.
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
			out[typeKey(s)] = t
		}
	case "update":
		masks := make([][]string, len(mask))
		for i, m := range mask {
			masks[i] = fieldSegs(m)
		}
		touched := func(segs []string) bool {
			return slices.ContainsFunc(masks, func(m []string) bool { return pathsMeet(segs, m) })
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
			if !touched(s) {
				return nil, fmt.Errorf("%w: types: %s is outside the update mask", ErrBadInput, k)
			}
			out[typeKey(s)] = t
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
			out[typeKey(f)] = TypeTimestamp
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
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
		if _, ok := v.(float64); !ok {
			return fmt.Errorf("a double is a number")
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
