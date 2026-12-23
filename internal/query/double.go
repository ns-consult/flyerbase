package query

import (
	"math"
	"slices"
	"strconv"
)

// JSON has no NaN or infinities. A document spells them as strings, typed
// double in its type map (ADR-0016), and so do results.

// SpellDouble is f as JSON holds it: a number, or "NaN", "Infinity" or
// "-Infinity".
func SpellDouble(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return f
}

// typeDouble is the type map's name for a double (dataapi.TypeDouble).
const typeDouble = "double"

// special is v as a NaN or an infinity, which Go code holds as a float64.
func special(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok && (math.IsNaN(f) || math.IsInf(f, 0))
}

// isNaN reports whether v is NaN. As in Firestore, NaN orders before every
// other number, == and != compare it with itself, and in ranges and in lists
// it matches nothing.
func isNaN(v any) bool {
	f, ok := v.(float64)
	return ok && math.IsNaN(f)
}

// withoutNaN is a list's values but for NaN.
func withoutNaN(vs []any) []any {
	return slices.DeleteFunc(slices.Clone(vs), isNaN)
}

// spelled is v as JSON holds it, and its type if v is a NaN or an infinity.
func spelled(v any) (any, string) {
	if f, ok := special(v); ok {
		return SpellDouble(f), typeDouble
	}
	return v, ""
}

// typed is the value that JSON holds as v with type t.
func typed(v any, t string) any {
	if t == typeDouble {
		if f, ok := ParseDouble(v); ok {
			return f
		}
	}
	return v
}

// valueKey is the key of a filter's value in Filter.Types; the i-th value of
// a list is under valueKey.i.
const valueKey = "value"

func listKey(i int) string { return valueKey + "." + strconv.Itoa(i) }

// typedValue is a filter's value with the NaN and infinities that f.Types
// names as float64s: the value, or each value of an in, not-in or
// array-contains-any list. A list or map compares as JSON holds it.
func (f Filter) typedValue() any {
	v, types := f.Value, f.Types
	if len(types) == 0 {
		return v
	}
	l, ok := v.([]any)
	if !ok {
		return typed(v, types[valueKey])
	}
	if f.Op != OpIn && f.Op != OpNotIn && f.Op != OpArrayContainsAny {
		return v
	}
	out := make([]any, len(l))
	for i, e := range l {
		out[i] = typed(e, types[listKey(i)])
	}
	return out
}

// spelledValue undoes typedValue, for JSON.
func spelledValue(v any) (any, map[string]string) {
	l, ok := v.([]any)
	if !ok {
		s, t := spelled(v)
		if t == "" {
			return v, nil
		}
		return s, map[string]string{valueKey: t}
	}
	var types map[string]string
	out := make([]any, len(l))
	for i, e := range l {
		var t string
		if out[i], t = spelled(e); t != "" {
			if types == nil {
				types = map[string]string{}
			}
			types[listKey(i)] = t
		}
	}
	return out, types
}

// ParseDouble reads what SpellDouble writes for NaN and the infinities.
func ParseDouble(v any) (float64, bool) {
	switch v {
	case "NaN":
		return math.NaN(), true
	case "Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	return 0, false
}
