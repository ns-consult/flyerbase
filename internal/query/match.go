package query

import (
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Document is a document as Match and Compare read it.
type Document struct {
	Path string
	Data map[string]any
	// Types is the document's type map (ADR-0016).
	Types map[string]string
}

// value is the value at a field path, a NaN or infinity as a float64, and
// whether it is present.
func (d Document) value(field string) (any, bool) {
	v, ok := Lookup(d.Data, field)
	if _, special := ParseDouble(v); special {
		v = typed(v, d.Types[typeKey(field)])
	}
	return v, ok
}

// Match reports whether a document satisfies a query's filters and has
// every field the query orders by, with the same semantics as the SQL that
// Compile produces. The realtime gateway uses it to decide whether a change
// belongs to a listener's query without asking the database. q is normalized.
func Match(q Query, d Document) bool {
	if d.Data == nil || q.Nearest != nil && !q.Nearest.has(d) {
		return false
	}
	for _, o := range q.FieldOrders() {
		if _, ok := Lookup(d.Data, o.Field); !ok {
			return false
		}
	}
	for _, f := range q.Where {
		if !matchFilter(q, f, d) {
			return false
		}
	}
	return true
}

// Lookup returns the value at a field path (FieldPath syntax) in data, and
// whether it is present.
func Lookup(data map[string]any, field string) (any, bool) {
	segs, err := FieldPath(field)
	if err != nil {
		return nil, false
	}
	var cur any = data
	for _, seg := range segs {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func matchFilter(q Query, f Filter, d Document) bool {
	switch {
	case f.Or != nil:
		return slices.ContainsFunc(f.Or, func(g Filter) bool { return matchFilter(q, g, d) })
	case f.And != nil:
		return !slices.ContainsFunc(f.And, func(g Filter) bool { return !matchFilter(q, g, d) })
	}
	var v any = strings.Trim(d.Path, "/")
	ok := true
	if f.Field != DocumentID {
		v, ok = d.value(f.Field)
	}
	present := ok && v != nil
	switch f.Op {
	case OpEq:
		return ok && jsonEqual(v, f.Value)
	case OpNe:
		return present && !jsonEqual(v, f.Value)
	case OpLt, OpLe, OpGt, OpGe:
		if !ok || valueRank(v) != valueRank(f.Value) || isNaN(v) || isNaN(f.Value) {
			return false
		}
		var c int
		if f.Field == DocumentID {
			c = q.ComparePaths(v.(string), f.Value.(string))
		} else {
			c = compareScalar(v, f.Value)
		}
		switch f.Op {
		case OpLt:
			return c < 0
		case OpLe:
			return c <= 0
		case OpGt:
			return c > 0
		}
		return c >= 0
	case OpIn:
		return ok && !isNaN(v) && containsEqual(f.comparedValue(), v)
	case OpNotIn:
		// As in Firestore, a null in the list matches nothing.
		return present && !slices.Contains(asList(f.Value), nil) && (isNaN(v) || !containsEqual(f.Value, v))
	case OpArrayContains:
		arr, isArr := v.([]any)
		want, _ := spelled(f.Value) // an array's values compare without types
		return isArr && !isNaN(f.Value) && containsEqual(arr, want)
	case OpArrayContainsAny:
		arr, isArr := v.([]any)
		if !isArr {
			return false
		}
		for _, want := range withoutNaN(asList(f.comparedValue())) {
			want, _ = spelled(want)
			if containsEqual(arr, want) {
				return true
			}
		}
	}
	return false
}

// comparedValue is what a filter compares with: its value, but for the nulls
// in the list of an in or array-contains-any, which match nothing, as in
// Firestore. They stay in the filter itself, where they count towards its
// limits.
func (f Filter) comparedValue() any {
	l, ok := f.Value.([]any)
	if !ok || (f.Op != OpIn && f.Op != OpArrayContainsAny) {
		return f.Value
	}
	return slices.DeleteFunc(slices.Clone(l), func(v any) bool { return v == nil })
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func containsEqual(list any, v any) bool {
	for _, x := range asList(list) {
		if jsonEqual(x, v) {
			return true
		}
	}
	return false
}

// valueRank is fb_rank for a decoded JSON value.
func valueRank(v any) int {
	r, err := rank(v)
	if err != nil {
		return -1
	}
	return r
}

// compareScalar orders two values of the same rank (null, boolean, number
// or string). NaN equals itself and comes before every other number; strings
// compare by bytes, which is code point order.
func compareScalar(a, b any) int {
	switch x := a.(type) {
	case bool:
		y, _ := b.(bool)
		switch {
		case x == y:
			return 0
		case !x:
			return -1
		}
		return 1
	case string:
		return strings.Compare(x, b.(string))
	case nil:
		return 0
	}
	c, _ := event.CompareNumbers(a, b)
	return c
}

// jsonEqual is jsonb equality: numbers compare by value, objects by keys.
func jsonEqual(a, b any) bool {
	if valueRank(a) != valueRank(b) {
		return false
	}
	switch x := a.(type) {
	case []any:
		y := b.([]any)
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y := b.(map[string]any)
		if len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !jsonEqual(v, w) {
				return false
			}
		}
		return true
	}
	return compareScalar(a, b) == 0
}

// Compare orders two documents that match q the way the SQL that Compile
// produces does: by each order field (type rank first, then value), then
// by path in the last order field's direction. ok is false when an order
// value is an array or object, whose order only the database knows; the
// caller must then ask the database.
func Compare(q Query, a, b Document) (c int, ok bool) {
	return compareKeys(q, a.orderKeys(q), b.orderKeys(q), a.Path, b.Path)
}

// orderKeys are the values that d is ordered by in q.
func (d Document) orderKeys(q Query) []any {
	fields := q.FieldOrders()
	out := make([]any, len(fields))
	for i, o := range fields {
		out[i], _ = d.value(o.Field)
	}
	return out
}

// compareKeys is Compare for the two documents' order values and paths.
func compareKeys(q Query, a, b []any, pathA, pathB string) (c int, ok bool) {
	for i, o := range q.FieldOrders() {
		va, vb := a[i], b[i]
		ra, rb := valueRank(va), valueRank(vb)
		if ra < 0 || rb < 0 || ra > 3 || rb > 3 {
			return 0, false
		}
		c = ra - rb
		if c == 0 {
			c = compareScalar(orderKey(va), orderKey(vb))
		}
		if c != 0 {
			if o.Desc() {
				c = -c
			}
			return sign(c), true
		}
	}
	c = q.ComparePaths(pathA, pathB)
	if q.PathDesc() {
		c = -c
	}
	return c, true
}

// orderKey is what a value orders by: a string's OrderPrefix.
func orderKey(v any) any {
	if s, ok := v.(string); ok {
		return OrderPrefix(s)
	}
	return v
}

func sign(c int) int {
	switch {
	case c < 0:
		return -1
	case c > 0:
		return 1
	}
	return 0
}
