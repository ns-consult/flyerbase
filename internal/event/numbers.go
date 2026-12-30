package event

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
)

// exactFloat is the first whole number after which a float64 skips some.
const exactFloat = 1 << 53

// Unmarshal is json.Unmarshal, but for the numbers in values of type any: a
// whole number that a float64 may not hold is an int64, as long as it fits one.
// All other numbers are float64s, as json.Unmarshal has them.
func Unmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := Decode(dec, v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("unexpected end of JSON input")
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid data after the JSON value")
	}
	return nil
}

// Decode is dec.Decode with numbers as Unmarshal has them.
func Decode(dec *json.Decoder, v any) error {
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	_, err := fixNumbers(reflect.ValueOf(v))
	return err
}

// Number is a number in JSON as Unmarshal has it.
func Number(n json.Number) (any, error) {
	f, err := n.Float64()
	if err != nil {
		return nil, fmt.Errorf("the number %s is out of range", n)
	}
	if math.Abs(f) < exactFloat || math.Abs(f) > 1<<63 {
		return f, nil
	}
	s := n.String()
	if strings.ContainsAny(s, ".eE") {
		// 9.007199254740993e15 is a whole number too.
		r, ok := new(big.Rat).SetString(s)
		if !ok || !r.IsInt() {
			return f, nil
		}
		s = r.Num().String()
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil && (i >= exactFloat || i <= -exactFloat) {
		return i, nil
	}
	return f, nil
}

var numberType = reflect.TypeFor[json.Number]()

// fixNumbers replaces the numbers in the values of type any below v. It returns
// what to put in v's place if v itself is such a value.
func fixNumbers(v reflect.Value) (any, error) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return nil, noValue(fixNumbers(v.Elem()))
		}
	case reflect.Interface:
		if v.IsNil() {
			return nil, nil
		}
		x, err := fixAny(v.Interface())
		if err != nil {
			return nil, err
		}
		if v.CanSet() {
			v.Set(reflect.ValueOf(x))
		}
		return x, nil
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() || v.Type().Field(i).Anonymous {
				if err := noValue(fixNumbers(v.Field(i))); err != nil {
					return nil, err
				}
			}
		}
	case reflect.Slice, reflect.Array:
		if !holdsAny(v.Type().Elem()) {
			return nil, nil
		}
		for i := range v.Len() {
			if err := noValue(fixNumbers(v.Index(i))); err != nil {
				return nil, err
			}
		}
	case reflect.Map:
		if m, ok := v.Interface().(map[string]any); ok {
			_, err := fixAny(m)
			return nil, err
		}
		if !holdsAny(v.Type().Elem()) {
			return nil, nil
		}
		for it := v.MapRange(); it.Next(); {
			// A map's value can't be changed in place.
			e := reflect.New(v.Type().Elem()).Elem()
			e.Set(it.Value())
			if err := noValue(fixNumbers(e)); err != nil {
				return nil, err
			}
			v.SetMapIndex(it.Key(), e)
		}
	}
	return nil, nil
}

func noValue(_ any, err error) error { return err }

// holdsAny is false for types that surely have no values of type any in them.
func holdsAny(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Interface, reflect.Struct, reflect.Map, reflect.Slice, reflect.Array, reflect.Pointer:
		return t != numberType && (t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8)
	}
	return false
}

// fixAny is fixNumbers for what the decoder makes of a value of type any. It
// changes maps and lists in place.
func fixAny(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		return Number(x)
	case map[string]any:
		for k, e := range x {
			switch e.(type) {
			case json.Number, map[string]any, []any:
				f, err := fixAny(e)
				if err != nil {
					return nil, err
				}
				x[k] = f
			}
		}
	case []any:
		for i, e := range x {
			f, err := fixAny(e)
			if err != nil {
				return nil, err
			}
			x[i] = f
		}
	}
	return v, nil
}

// CompareNumbers orders two numbers, as Unmarshal or json.Unmarshal has them,
// by their exact values: no whole number is rounded to compare it with
// another. NaN equals itself and comes before every other number. ok is false
// if one of them isn't a number.
func CompareNumbers(a, b any) (c int, ok bool) {
	ia, fa, wa, oka := number(a)
	ib, fb, wb, okb := number(b)
	switch {
	case !oka || !okb:
		return 0, false
	case wa && wb:
		return cmp.Compare(ia, ib), true
	case wa:
		return compareWhole(ia, fb), true
	case wb:
		return -compareWhole(ib, fa), true
	}
	return cmp.Compare(fa, fb), true
}

// compareWhole orders a whole number and a float64.
func compareWhole(i int64, f float64) int {
	switch {
	case math.IsNaN(f) || f < math.MinInt64:
		return 1
	case f >= math.MaxInt64: // 2^63 as a float64
		return -1
	}
	t := math.Trunc(f)
	if c := cmp.Compare(i, int64(t)); c != 0 {
		return c
	}
	return cmp.Compare(t, f)
}

// number is v as an int64 if whole, or else as a float64.
func number(v any) (i int64, f float64, whole, ok bool) {
	switch n := v.(type) {
	case float64:
		return 0, n, false, true
	case float32:
		return 0, float64(n), false, true
	case int:
		return int64(n), 0, true, true
	case int32:
		return int64(n), 0, true, true
	case int64:
		return n, 0, true, true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, 0, true, true
		}
		x, err := Number(n) // 9007199254740993.0 is whole too
		if i, ok := x.(int64); ok {
			return i, 0, true, true
		}
		f, _ := x.(float64)
		return 0, f, false, err == nil
	}
	return 0, 0, false, false
}

// Whole is v as an int64, if v is a number with no fraction that fits one.
func Whole(v any) (int64, bool) {
	i, f, whole, ok := number(v)
	if !ok || whole {
		return i, ok
	}
	if f != math.Trunc(f) || f < math.MinInt64 || f >= math.MaxInt64 {
		return 0, false
	}
	return int64(f), true
}

// AddWhole is a + b, or the closest int64 to it.
func AddWhole(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}

// FromWhole is a whole number as Unmarshal has it.
func FromWhole(i int64) any {
	if i >= exactFloat || i <= -exactFloat {
		return i
	}
	return float64(i)
}
