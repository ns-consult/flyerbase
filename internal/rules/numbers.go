package rules

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Cedar has whole numbers only. A ruleset imported from Firestore holds a
// number that can have a fraction as
//
//	{"__number__"?: {"__whole__": Long, "__part__": Long}, "__double__": Bool}
//
// and one in a list as the inner record. __whole__ is the number without its
// fraction, and __part__ orders the fractions beside it: numbers are equal if
// both are, and the smaller one has the smaller __whole__ or, beside the same
// one, the smaller __part__. Nothing is rounded. NaN, which equals nothing, has
// no __number__.
const (
	NumberAttr = "__number__"
	DoubleAttr = "__double__"
	WholeAttr  = "__whole__"
	PartAttr   = "__part__"
)

// Double is a number that is saved as a double, also if it has no fraction. In
// JSON it is {"__double__": "5"}.
type Double float64

// MarshalJSON implements json.Marshaler.
func (d Double) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{DoubleAttr: strconv.FormatFloat(float64(d), 'g', -1, 64)})
}

// restoreDoubles undoes Double.MarshalJSON in what came as JSON, in place.
func restoreDoubles(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if s, ok := x[DoubleAttr].(string); ok && len(x) == 1 {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return Double(f)
			}
		}
		for k, e := range x {
			x[k] = restoreDoubles(e)
		}
	case []any:
		for i, e := range x {
			x[i] = restoreDoubles(e)
		}
	}
	return v
}

func (r Ref) restoreDoubles() {
	restoreDoubles(r.Properties)
	for _, p := range r.Parents {
		p.restoreDoubles()
	}
}

func (r Request) restoreDoubles() Request {
	r.Subject.restoreDoubles()
	r.Resource.restoreDoubles()
	restoreDoubles(r.Context)
	for _, e := range r.Entities {
		e.restoreDoubles()
	}
	return r
}

// NumberOf is a number as Firestore has it, an int64 or a Double, and false for
// what is none. A number with a fraction is a double, whatever says so.
func NumberOf(v any) (any, bool) {
	switch n := v.(type) {
	case Double, int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float32:
		return NumberOf(float64(n))
	case json.Number:
		x, err := event.Number(n)
		if err != nil {
			return nil, false
		}
		return NumberOf(x)
	case float64:
		if n == math.Trunc(n) && n >= math.MinInt64 && n < 1<<63 {
			return int64(n), true
		}
		return Double(n), true
	}
	return nil, false
}

// SplitNumber is the __whole__ and the __part__ of a number. It is false for
// NaN and for what is no number.
func SplitNumber(v any) (whole, part int64, ok bool) {
	n, ok := NumberOf(v)
	if !ok {
		return 0, 0, false
	}
	if i, isInt := n.(int64); isInt {
		return i, 0, true
	}
	f := float64(n.(Double))
	switch {
	case math.IsNaN(f):
		return 0, 0, false
	case f >= 1<<63:
		return math.MaxInt64, int64(math.Float64bits(f)), true
	case f < math.MinInt64:
		return math.MinInt64, -int64(math.Float64bits(-f)), true
	}
	w := math.Trunc(f)
	// The bits of two positive floats are ordered as the floats are.
	part = int64(math.Float64bits(math.Abs(f - w)))
	if f < w {
		part = -part
	}
	return int64(w), part, true
}

// joinNumber undoes SplitNumber: an int64, or a float64 if it has a fraction or
// is too large.
func joinNumber(whole, part int64) any {
	if part == 0 {
		return whole
	}
	sign := 1.0
	if part < 0 {
		sign, part = -1, -part
	}
	f := math.Float64frombits(uint64(part))
	if f >= 1 {
		return sign * f
	}
	return float64(whole) + sign*f
}

// isNumber tells the type of a number from other records.
func isNumber(t resolved.IsType) bool {
	r, ok := t.(resolved.RecordType)
	return ok && len(r) == 2 && isParts(r[NumberAttr].Type) && r[DoubleAttr].Type != nil
}

func isParts(t resolved.IsType) bool {
	r, ok := t.(resolved.RecordType)
	return ok && len(r) == 2 && r[WholeAttr].Type != nil && r[PartAttr].Type != nil
}

func numberValue(v any) (types.Value, error) {
	n, ok := NumberOf(v)
	if !ok {
		return nil, fmt.Errorf("want number, got %T", v)
	}
	_, double := n.(Double)
	out := types.RecordMap{DoubleAttr: types.Boolean(double)}
	if p, err := partsValue(n); err == nil {
		out[NumberAttr] = p
	}
	return types.NewRecord(out), nil
}

func partsValue(v any) (types.Value, error) {
	w, p, ok := SplitNumber(v)
	if !ok {
		return nil, fmt.Errorf("want number, got %T", v)
	}
	return types.NewRecord(types.RecordMap{WholeAttr: types.Long(w), PartAttr: types.Long(p)}), nil
}

// numberFrom is the number that a policy's constant stands for.
func numberFrom(r types.Record) (any, bool) {
	w, ok1 := r.Get(WholeAttr)
	p, ok2 := r.Get(PartAttr)
	wl, ok3 := w.(types.Long)
	pl, ok4 := p.(types.Long)
	if !ok1 || !ok2 || !ok3 || !ok4 || r.Len() != 2 {
		return nil, false
	}
	return joinNumber(int64(wl), int64(pl)), true
}

// WithDoubles is doc with the numbers that its type map (ADR-0016) says are
// doubles as such. doc itself stays as it is.
func WithDoubles(doc map[string]any, typs map[string]string) map[string]any {
	if doc == nil {
		return nil
	}
	copied := false
	for k, t := range typs {
		if t != "double" {
			continue
		}
		segs, err := query.TypePath(k)
		if err != nil || len(segs) == 0 {
			continue
		}
		v, ok := doc[segs[0]]
		if !ok {
			continue
		}
		if !copied {
			doc, copied = maps.Clone(doc), true
		}
		doc[segs[0]] = markDouble(v, segs[1:])
	}
	return doc
}

func markDouble(v any, segs []string) any {
	if len(segs) == 0 {
		if f, ok := query.ParseDouble(v); ok {
			return Double(f)
		}
		n, _ := NumberOf(v)
		if i, ok := n.(int64); ok {
			return Double(i)
		}
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		if e, ok := x[segs[0]]; ok {
			x = maps.Clone(x)
			x[segs[0]] = markDouble(e, segs[1:])
		}
		return x
	case []any:
		if i, err := strconv.Atoi(segs[0]); err == nil && i >= 0 && i < len(x) {
			x = slices.Clone(x)
			x[i] = markDouble(x[i], segs[1:])
			return x
		}
	}
	return v
}
