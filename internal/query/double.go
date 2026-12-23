package query

import "math"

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
