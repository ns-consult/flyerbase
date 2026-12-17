package query

import (
	"encoding/json"
	"math"
	"strings"
)

// Match reports whether a document's data satisfies a query's filters and
// has every field the query orders by, with the same semantics as the SQL
// that Compile produces. The realtime gateway uses it to decide whether a
// change belongs to a listener's query without asking the database.
func Match(q Query, data map[string]any) bool {
	if data == nil {
		return false
	}
	for _, o := range q.OrderBy {
		if _, ok := lookup(data, o.Field); !ok {
			return false
		}
	}
	for _, f := range q.Where {
		if !matchFilter(f, data) {
			return false
		}
	}
	return true
}

func lookup(data map[string]any, field string) (any, bool) {
	var cur any = data
	for _, seg := range strings.Split(field, ".") {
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

func matchFilter(f Filter, data map[string]any) bool {
	v, ok := lookup(data, f.Field)
	present := ok && v != nil
	switch f.Op {
	case OpEq:
		return ok && jsonEqual(v, f.Value)
	case OpNe:
		return present && !jsonEqual(v, f.Value)
	case OpLt, OpLe, OpGt, OpGe:
		if !ok || valueRank(v) != valueRank(f.Value) {
			return false
		}
		c := compareScalar(v, f.Value)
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
		return ok && containsEqual(f.Value, v)
	case OpNotIn:
		return present && !containsEqual(f.Value, v)
	case OpArrayContains:
		arr, isArr := v.([]any)
		return isArr && containsEqual(arr, f.Value)
	case OpArrayContainsAny:
		arr, isArr := v.([]any)
		if !isArr {
			return false
		}
		for _, want := range asList(f.Value) {
			if containsEqual(arr, want) {
				return true
			}
		}
	}
	return false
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

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return math.NaN(), false
}

// compareScalar orders two values of the same rank (null, boolean, number
// or string); strings compare by bytes, which is code point order.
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
	fa, _ := number(a)
	fb, _ := number(b)
	switch {
	case fa < fb:
		return -1
	case fa > fb:
		return 1
	}
	return 0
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
