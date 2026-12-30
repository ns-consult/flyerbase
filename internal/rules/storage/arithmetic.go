package storage

import (
	"encoding/json"
	"math"
	"strconv"
)

// arithmetic is x op y as Firebase does it: two texts join with +, whole numbers
// stay whole and overflow is an error, a fraction makes a fraction, and anything
// else is an error. Modulo by zero is an error too, including 0.0 and -0.0.
func arithmetic(op string, x, y any) (any, error) {
	if op == "+" {
		if a, aText := x.(string); aText {
			b, bText := y.(string)
			if !bText {
				return nil, errNoValue
			}
			return a + b, nil
		}
		if _, bText := y.(string); bText {
			return nil, errNoValue
		}
	}
	i, f, wholeX := number(x)
	j, g, wholeY := number(y)
	if wholeX && wholeY {
		n, ok := wholeArith(op, i, j)
		if !ok {
			return nil, errNoValue
		}
		return json.Number(strconv.FormatInt(n, 10)), nil
	}
	if !isNumber(f, wholeX) || !isNumber(g, wholeY) {
		return nil, errNoValue
	}
	if wholeX {
		f = float64(i)
	}
	if wholeY {
		g = float64(j)
	}
	n, ok := fracArith(op, f, g)
	if !ok {
		return nil, errNoValue
	}
	return double(n), nil
}

func negate(v any) (any, error) {
	i, f, whole := number(v)
	if whole {
		if i == math.MinInt64 {
			return nil, errNoValue
		}
		return json.Number(strconv.FormatInt(-i, 10)), nil
	}
	if !isNumber(f, whole) {
		return nil, errNoValue
	}
	return double(-f), nil
}

func isNumber(f float64, whole bool) bool {
	return whole || !math.IsNaN(f)
}

func wholeArith(op string, a, b int64) (int64, bool) {
	switch op {
	case "+":
		c := a + b
		return c, (c > a) == (b > 0)
	case "-":
		c := a - b
		return c, (c < a) == (b > 0)
	case "*":
		if a == 0 || b == 0 {
			return 0, true
		}
		if a == -1 && b == math.MinInt64 || b == -1 && a == math.MinInt64 {
			return 0, false
		}
		c := a * b
		return c, c/b == a
	case "%":
		if b == 0 {
			return 0, false
		}
		return a % b, true
	}
	return 0, false
}

func fracArith(op string, a, b float64) (float64, bool) {
	switch op {
	case "+":
		return a + b, true
	case "-":
		return a - b, true
	case "*":
		return a * b, true
	case "%":
		if b == 0 {
			return 0, false
		}
		n := math.Mod(a, b)
		return n, !math.IsNaN(n)
	}
	return 0, false
}
