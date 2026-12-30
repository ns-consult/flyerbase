package dataapi

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Transform ops, as Firestore's field transforms (issue #316).
const (
	// TransformServerTimestamp sets the field to the write's commit time,
	// the event's time as a UTC RFC 3339 string with six fraction digits
	// (ADR-0016), so that timestamps order as strings.
	TransformServerTimestamp = "serverTimestamp"
	// TransformIncrement adds value to the field (0 when it is not a number).
	TransformIncrement = "increment"
	// TransformMaximum sets the field to the larger of it and value.
	TransformMaximum = "maximum"
	// TransformMinimum sets the field to the smaller of it and value.
	TransformMinimum = "minimum"
	// TransformArrayUnion appends the elements of value the array lacks.
	TransformArrayUnion = "arrayUnion"
	// TransformArrayRemove removes every element equal to one in value.
	TransformArrayRemove = "arrayRemove"
)

// Transform changes one field from its value at commit, so concurrent
// writers don't need a transaction for counters, timestamps or sets.
type Transform struct {
	// Field is a field path into the document, in Firestore's syntax:
	// dotted segments, backtick-quoted where not identifiers.
	Field string `json:"field"`
	Op    string `json:"op"`
	// Value is the operand: a number for increment, maximum and minimum,
	// an array for arrayUnion and arrayRemove, absent for serverTimestamp.
	Value any `json:"value,omitempty"`
}

// timestampLayout is how server timestamps are written (ADR-0016).
const timestampLayout = "2006-01-02T15:04:05.000000Z"

// fieldSegs splits a field path that checkTransforms has accepted.
func fieldSegs(f string) []string {
	s, err := query.FieldPath(f)
	if err != nil {
		return []string{f}
	}
	return s
}

// checkTransforms checks the mask's paths and the transforms. A field may be
// in both: the mask writes or removes it, then the transform applies to that,
// as in Firestore, whose SDKs send an increment with mergeFields so.
func checkTransforms(ts []Transform, mask []string) error {
	for _, m := range mask {
		if _, err := query.FieldPath(m); err != nil {
			return fmt.Errorf("%w: update mask: %w", ErrBadInput, err)
		}
	}
	seen := map[string]bool{}
	for _, t := range ts {
		s, err := query.FieldPath(t.Field)
		if err != nil {
			return fmt.Errorf("%w: transform: %w", ErrBadInput, err)
		}
		f := query.FormatFieldPath(s)
		if seen[f] {
			return fmt.Errorf("%w: %s is transformed twice", ErrBadInput, t.Field)
		}
		seen[f] = true
		switch t.Op {
		case TransformServerTimestamp:
		case TransformIncrement, TransformMaximum, TransformMinimum:
			if _, ok := event.CompareNumbers(t.Value, t.Value); !ok {
				return fmt.Errorf("%w: %s of %s needs a number", ErrBadInput, t.Op, t.Field)
			}
		case TransformArrayUnion, TransformArrayRemove:
			if _, ok := t.Value.([]any); !ok {
				return fmt.Errorf("%w: %s of %s needs an array", ErrBadInput, t.Op, t.Field)
			}
		default:
			return fmt.Errorf("%w: transform op %q", ErrBadInput, t.Op)
		}
	}
	return nil
}

// applyTransforms changes doc in place and returns each transform's
// result: the new value, or nil for the array transforms, as Firestore.
//
// typeOf is a field's type before the transforms: a value of type double may
// be a NaN or an infinity (ADR-0016). A numeric result that is one is
// spelled as documents spell them; doubles lists those fields' type map keys.
// Whole numbers stay exact, but for a result of type double.
func applyTransforms(doc map[string]any, typeOf func(segs []string) string, ts []Transform, now time.Time) (results []any, doubles []string) {
	return applyTypedTransforms(doc, typeOf, nil, ts, now)
}

// applyTypedTransforms is applyTransforms for a write that gives types, which
// may say that a result is a double.
func applyTypedTransforms(doc map[string]any, typeOf func(segs []string) string, given map[string]string, ts []Transform, now time.Time) (results []any, doubles []string) {
	out := make([]any, len(ts))
	for i, t := range ts {
		segs := fieldSegs(t.Field)
		cur, _ := lookupPath(doc, segs)
		if f, ok := query.ParseDouble(cur); ok && typeOf(segs) == TypeDouble {
			cur = f
		}
		var next any
		var num float64
		numeric := false
		switch t.Op {
		case TransformServerTimestamp:
			next = now.UTC().Format(timestampLayout)
		case TransformIncrement:
			double := typeOf(segs) == TypeDouble || givesDouble(given, segs)
			if n, ok := addWhole(cur, t.Value); ok && !double {
				next = n
				break
			}
			c, _ := float(cur)
			v, _ := float(t.Value)
			num, numeric = c+v, true
		case TransformMaximum, TransformMinimum:
			double := typeOf(segs) == TypeDouble || givesDouble(given, segs)
			if n, ok := pickWhole(t.Op, cur, t.Value); ok && !double {
				next = n
				break
			}
			num, _ = float(t.Value)
			numeric = true
			if c, ok := float(cur); ok {
				// With a NaN on either side both give NaN, as Firestore does.
				if t.Op == TransformMaximum {
					num = max(c, num)
				} else {
					num = min(c, num)
				}
			}
		case TransformArrayUnion:
			arr, _ := cur.([]any)
			arr = slices.Clone(arr)
			for _, e := range t.Value.([]any) {
				if !slices.ContainsFunc(arr, func(x any) bool { return jsonEqual(x, e) }) {
					arr = append(arr, e)
				}
			}
			next = nonNil(arr)
		case TransformArrayRemove:
			arr, _ := cur.([]any)
			var kept []any
			for _, x := range arr {
				if !slices.ContainsFunc(t.Value.([]any), func(e any) bool { return jsonEqual(x, e) }) {
					kept = append(kept, x)
				}
			}
			next = nonNil(kept)
		}
		if numeric {
			if next = query.SpellDouble(num); next != any(num) {
				doubles = append(doubles, query.FormatTypePath(segs))
			}
		}
		setPath(doc, segs, next)
		if t.Op != TransformArrayUnion && t.Op != TransformArrayRemove {
			out[i] = next
		}
	}
	return out, doubles
}

// float is a number as a float64, rounded if it has to be.
func float(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// addWhole is cur + by if both are whole numbers, or by if cur is no number.
// A sum past the largest or smallest int64 is that one, as in Firestore.
func addWhole(cur, by any) (any, bool) {
	b, ok := event.Whole(by)
	if !ok {
		return nil, false
	}
	var c int64
	if _, isNumber := float(cur); isNumber {
		if c, ok = event.Whole(cur); !ok {
			return nil, false
		}
	}
	return event.FromWhole(event.AddWhole(c, b)), true
}

// pickWhole is the larger or smaller of cur and v if both are whole numbers,
// or v if cur is no number.
func pickWhole(op string, cur, v any) (any, bool) {
	n, ok := event.Whole(v)
	if !ok {
		return nil, false
	}
	if _, isNumber := float(cur); isNumber {
		c, ok := event.Whole(cur)
		if !ok {
			return nil, false
		}
		if op == TransformMaximum {
			n = max(c, n)
		} else {
			n = min(c, n)
		}
	}
	return event.FromWhole(n), true
}

func nonNil(a []any) []any {
	if a == nil {
		return []any{}
	}
	return a
}

// applyMask copies the fields in mask, field paths into nested maps, from
// data into doc; a path absent from data is removed from doc.
func applyMask(doc, data map[string]any, mask []string) {
	for _, f := range mask {
		segs := fieldSegs(f)
		if v, ok := lookupPath(data, segs); ok {
			setPath(doc, segs, v)
		} else {
			deletePath(doc, segs)
		}
	}
}

func lookupPath(doc map[string]any, segs []string) (any, bool) {
	v, ok := doc[segs[0]]
	if !ok || len(segs) == 1 {
		return v, ok
	}
	m, isMap := v.(map[string]any)
	if !isMap {
		return nil, false
	}
	return lookupPath(m, segs[1:])
}

// setPath sets a nested field, copying the maps on its way so that the
// document it was cloned from keeps its values.
func setPath(doc map[string]any, segs []string, v any) {
	if len(segs) == 1 {
		doc[segs[0]] = v
		return
	}
	child, _ := doc[segs[0]].(map[string]any)
	child = maps.Clone(child)
	if child == nil {
		child = map[string]any{}
	}
	setPath(child, segs[1:], v)
	doc[segs[0]] = child
}

func deletePath(doc map[string]any, segs []string) {
	if len(segs) == 1 {
		delete(doc, segs[0])
		return
	}
	child, ok := doc[segs[0]].(map[string]any)
	if !ok {
		return
	}
	child = maps.Clone(child)
	deletePath(child, segs[1:])
	doc[segs[0]] = child
}

// leafPaths lists the field paths of data's leaves: what a merge writes
// when it names no mask. An empty map is a leaf.
func leafPaths(data map[string]any) []string {
	var out []string
	var walk func(prefix []string, m map[string]any)
	walk = func(prefix []string, m map[string]any) {
		for k, v := range m {
			p := append(slices.Clone(prefix), k)
			if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
				walk(p, sub)
				continue
			}
			out = append(out, query.FormatFieldPath(p))
		}
	}
	walk(nil, data)
	slices.Sort(out)
	return out
}

// topLevel is the sorted set of top-level fields that a mask and
// transforms touch: the update mask the rules and the event see, as
// Firestore's affectedKeys().
func topLevel(mask []string, ts []Transform) []string {
	set := map[string]bool{}
	for _, f := range mask {
		set[fieldSegs(f)[0]] = true
	}
	for _, t := range ts {
		set[fieldSegs(t.Field)[0]] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// topFields is the field path of each of data's top-level fields, sorted:
// the default mask of an update.
func topFields(data map[string]any) []string {
	out := make([]string, 0, len(data))
	for k := range data {
		out = append(out, query.FormatFieldPath([]string{k}))
	}
	slices.Sort(out)
	return out
}
