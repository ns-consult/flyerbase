package firestore

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// partsType and numberType are the Cedar types of a number that can have a
// fraction, in a list and elsewhere; see rules.NumberAttr.
const (
	partsType  = `{"` + rules.WholeAttr + `": Long, "` + rules.PartAttr + `": Long}`
	numberType = `{"` + rules.NumberAttr + `"?: ` + partsType + `, "` + rules.DoubleAttr + `": Bool}`
)

// numLit is a number in the rules file, an int64 or a rules.Double.
func numLit(n any) *val {
	whole, part, ok := rules.SplitNumber(n)
	if !ok {
		fail("a number that is none")
	}
	v := expr(strconv.FormatInt(whole, 10), tLong())
	if part != 0 {
		v = expr(partsText(strconv.FormatInt(whole, 10), strconv.FormatInt(part, 10)), tNumber())
	}
	v.num = n
	return v
}

func partsText(whole, part string) string {
	return `{"` + rules.WholeAttr + `": ` + whole + `, "` + rules.PartAttr + `": ` + part + `}`
}

// numberForm is Cedar text for a number: its __whole__ and __part__, both in a
// record, and whether it is a double. The first three need the guards too.
type numberForm struct {
	whole, part, parts, double string
	guards                     []string
}

func formOf(v *val) numberForm {
	switch {
	case v.form != nil:
		f := *v.form
		f.guards = appendGuards(v.guards, f.guards...)
		return f
	case v.num != nil:
		w, p, _ := rules.SplitNumber(v.num)
		_, double := v.num.(rules.Double)
		whole, part := strconv.FormatInt(w, 10), strconv.FormatInt(p, 10)
		return numberForm{whole: whole, part: part, parts: partsText(whole, part), double: strconv.FormatBool(double)}
	case v.t.Kind == "Long":
		return numberForm{whole: v.cedar, part: "0", parts: partsText(v.cedar, "0"), double: "false", guards: v.guards}
	}
	n := v.cedar + "." + rules.NumberAttr
	return numberForm{whole: n + "." + rules.WholeAttr, part: n + "." + rules.PartAttr, parts: n, double: v.cedar + "." + rules.DoubleAttr,
		guards: appendGuards(v.guards, v.cedar+" has "+rules.NumberAttr)}
}

// either is the number x if there holds, which says that x is there, and else y.
func either(there string, x, y *val) *numberForm {
	a, b := formOf(x), formOf(y)
	number := x.cedar + " has " + rules.NumberAttr
	pick := func(x, y string) string {
		return "(if " + there + " && " + number + " then " + x + " else " + y + ")"
	}
	return &numberForm{whole: pick(a.whole, b.whole), part: pick(a.part, b.part), parts: pick(a.parts, b.parts),
		double: "(if " + there + " then " + a.double + " else " + b.double + ")",
		// NaN is there and has no parts: it isn't the other number.
		guards: appendGuards(b.guards, "(if "+there+" then "+number+" else true)")}
}

// fractional tells whether x and y are numbers of which one can have a fraction.
func fractional(x, y *val) bool {
	return x.t.numeric() && y.t.numeric() && (x.t.Kind == "Number" || y.t.Kind == "Number")
}

// compareNumbers compares two numbers exactly. rules.numberOrder reads the text
// of <, <=, > and >= to make a filter of a query from it.
func compareNumbers(x, y *val, op string) *val {
	a, b := formOf(x), formOf(y)
	switch op {
	case "==", "!=":
		return expr("("+a.parts+" "+op+" "+b.parts+")", tBool(), a.guards, b.guards)
	case ">", ">=":
		a, b, op = b, a, strings.Replace(op, ">", "<", 1)
	}
	return expr(fmt.Sprintf("(%s < %s || (%s == %s && %s %s %s))", a.whole, b.whole, a.whole, b.whole, a.part, op, b.part),
		tBool(), a.guards, b.guards)
}

// isNumeric is x is number, x is int or x is float.
func (t *translator) isNumeric(x *val, name string) *val {
	if t.infer {
		unify(x.t, tNumber(), true)
	}
	switch {
	case !x.t.numeric():
		return boolPair("false", and(x.guards...)) // it may be a number, and left out
	case name == "number":
		return expr("true", tBool(), x.guards)
	case x.num != nil:
		_, double := x.num.(rules.Double)
		return expr(strconv.FormatBool(double == (name == "float")), tBool())
	case x.t.Kind == "Long":
		return expr(strconv.FormatBool(name == "int"), tBool(), x.guards)
	}
	double := formOf(x).double
	if name == "int" {
		double = "!" + double
	}
	return expr(double, tBool(), x.guards)
}

// CalcStep is a step of a calculation that the enforcement point does for the
// rules, since Cedar has no fractions. The steps work on a stack: "number" puts
// Num on it, "value" the number in Part (or what Default works out, if Part
// isn't there), "size" and "distinct" the size() and toSet().size() of Part, and
// "+", "-", "*" and "neg" replace the last two numbers, or the last one. "int"
// puts int() of the text in Part on it, or of the part At that split(Sep) of it
// gives, and "whole" replaces a number with int() of it. "date" makes the time
// of a year, a month and a day, and "duration" a duration of the Unit. "get" puts
// the number that Get gives on it, and "getSize" the size() of what it gives.
type CalcStep struct {
	Op      string      `json:"op"`
	Num     string      `json:"num,omitempty"`
	Double  bool        `json:"double,omitempty"`
	Part    *LookupPart `json:"part,omitempty"`
	Default []CalcStep  `json:"default,omitempty"`
	Sep     *string     `json:"sep,omitempty"`
	At      int64       `json:"at,omitempty"`
	Unit    string      `json:"unit,omitempty"`
	Get     *Operand    `json:"get,omitempty"`
}

func calcKey(steps []CalcStep) string {
	if steps == nil {
		return ""
	}
	b, _ := json.Marshal(steps)
	return string(b)
}

// maxCalc is how many steps a calculation may have.
const maxCalc = 50

// stepsOf are the steps that work v out, nil if the enforcement point can't.
func stepsOf(v *val) []CalcStep {
	switch n := v.num.(type) {
	case int64:
		return []CalcStep{{Op: "number", Num: strconv.FormatInt(n, 10)}}
	case rules.Double:
		return []CalcStep{{Op: "number", Num: strconv.FormatFloat(float64(n), 'g', -1, 64), Double: true}}
	}
	if v.calc != nil {
		return v.calc
	}
	if v.lookField != nil {
		p := *v.lookField
		return []CalcStep{{Op: "value", Part: &p}}
	}
	if p, ok := fieldPart(v); ok {
		return []CalcStep{{Op: "value", Part: &p}}
	}
	return nil
}

func steps(op string, vs ...*val) []CalcStep {
	var out []CalcStep
	for _, v := range vs {
		s := stepsOf(v)
		if s == nil {
			return nil
		}
		out = append(out, s...)
	}
	return append(out, CalcStep{Op: op})
}

// calculate has the enforcement point do a calculation with a number that can
// have a fraction.
func (t *translator) calculate(op string, vs ...*val) *val {
	s := steps(op, vs...)
	if s == nil {
		fail("a calculation with a number that can have a fraction and with something other than fields, claims, sizes and numbers")
	}
	if len(s) > maxCalc {
		fail("a calculation of more than %d steps with a number that can have a fraction", maxCalc)
	}
	return t.value(ValueInfo{Kind: "calc", Calc: s})
}

// countSteps are the steps for the count of v that countOf reads.
func countSteps(v *val, record string) []CalcStep {
	op := "size"
	if record == distinctAttr {
		op = "distinct"
	}
	p := LookupPart{Doc: "resource"}
	switch {
	case v.inLook != "" && op == "distinct":
		return nil
	case v.inLook != "":
		p = *v.lookField
	case v.docField != nil:
		p = *v.docField
	case v.docRoot == "next":
		p.Doc = "request"
	case v.count != nil && len(v.count.calc) > 0:
		return v.count.calc
	default:
		if mp, ok := measurePart(v); ok {
			p = mp
		}
	}
	return []CalcStep{{Op: op, Part: &p}}
}

// calculated is the outcome of steps: an int64 or a rules.Double, a time.Time or
// a duration (millis). It is false for what is an error in Firestore.
func calculated(steps []CalcStep, params map[string]any, op Op, looks lookedUp) (any, bool) {
	var stack []any
	for _, s := range steps {
		var n any
		ok := true
		switch s.Op {
		case "number":
			if s.Double {
				f, err := strconv.ParseFloat(s.Num, 64)
				n, ok = rules.Double(f), err == nil
			} else {
				i, err := strconv.ParseInt(s.Num, 10, 64)
				n, ok = i, err == nil
			}
		case "value":
			v, found, inside := valueAt(*s.Part, params, op, looks.docs)
			if !found && inside && s.Default != nil {
				n, ok = calculated(s.Default, params, op, looks)
			} else if n, ok = rules.NumberOf(v); !found {
				ok = false
			}
		case "size", "distinct":
			v, found, _ := valueAt(*s.Part, params, op, looks.docs)
			if typed, ok := typedAt(*s.Part, params, op, looks); ok {
				v = typed
			}
			size, sized := sizeOfValue(v)
			if s.Op == "distinct" {
				types := op.OldTypes
				if s.Part.Doc == "request" {
					types = op.NextTypes
				} else if s.Part.Lookup != "" {
					types = looks.types[s.Part.Lookup]
				}
				raw, _, _ := valueAt(*s.Part, params, op, looks.docs)
				size, sized = distinctValues(s.Part.Field, raw, typesByField(types))
			}
			n, ok = int64(size), found && sized
			if s.Op == "size" && s.Part.Field == "" && len(s.Part.Sub) == 0 && (s.Part.Doc != "" || s.Part.Lookup != "" || s.Part.Auth == "token") {
				// size() of a whole document or of request.auth.token is
				// the number of keys, as of a map.
				m, isMap := v.(map[string]any)
				n, ok = int64(len(m)), found && isMap
			}
		case "get", "getSize":
			v, there := s.Get.value(params, op, looks)
			if n, ok = rules.NumberOf(v); s.Op == "getSize" {
				size, sized := sizeOfValue(v)
				switch x := v.(type) {
				case []byte:
					size, sized = len(x), true
				case string:
					size = len(utf16.Encode([]rune(x)))
				}
				n, ok = int64(size), sized
			}
			ok = ok && there
		case "neg":
			if len(stack) == 0 {
				return nil, false
			}
			last := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if d, double := last.(rules.Double); double {
				n = -d
			} else if d, isTime := last.(millis); isTime {
				n = -d
			} else {
				n, ok = arithmetic("-", int64(0), last)
			}
		case "int":
			n, ok = intOfText(s, params, op, looks)
		case "whole", "duration":
			if len(stack) == 0 {
				return nil, false
			}
			last := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if s.Op == "whole" {
				n, ok = wholeOf(last)
			} else {
				n, ok = durationOf(last, s.Unit)
			}
		case "date":
			if len(stack) < 3 {
				return nil, false
			}
			last := stack[len(stack)-3:]
			y, ok1 := last[0].(int64)
			m, ok2 := last[1].(int64)
			d, ok3 := last[2].(int64)
			stack = stack[:len(stack)-3]
			n, ok = dateOf(y, m, d)
			ok = ok && ok1 && ok2 && ok3
		default:
			if len(stack) < 2 {
				return nil, false
			}
			x, y := stack[len(stack)-2], stack[len(stack)-1]
			stack = stack[:len(stack)-2]
			n, ok = arithmetic(s.Op, x, y)
		}
		if !ok {
			return nil, false
		}
		stack = append(stack, n)
	}
	if len(stack) != 1 {
		return nil, false
	}
	return stack[0], true
}

// arithmetic is x op y as in Firestore: whole numbers stay whole, and are an
// error if they no longer fit, and a double makes a double.
func arithmetic(op string, x, y any) (any, bool) {
	a, ok1 := x.(int64)
	b, ok2 := y.(int64)
	if !ok1 || !ok2 {
		f, _ := number(x)
		g, _ := number(y)
		switch op {
		case "+":
			return rules.Double(f + g), true
		case "-":
			return rules.Double(f - g), true
		case "*":
			return rules.Double(f * g), true
		}
		return nil, false
	}
	switch op {
	case "+":
		c := a + b
		return c, (c > a) == (b > 0)
	case "-":
		c := a - b
		return c, (c < a) == (b > 0)
	case "*":
		if a == 0 || b == 0 {
			return int64(0), true
		}
		if a == -1 && b == math.MinInt64 || b == -1 && a == math.MinInt64 {
			return nil, false
		}
		c := a * b
		return c, c/b == a
	}
	return nil, false
}

// valueAt is the value in p. inside tells whether what would hold it is there.
func valueAt(p LookupPart, params map[string]any, op Op, looks map[string]map[string]any) (v any, found, inside bool) {
	var in map[string]any
	name := p.Field
	switch {
	case p.Param != "":
		in, name = params, p.Param
	case p.Claim != "":
		in, name = op.Token, p.Claim
	case p.Auth == "token":
		in, name = op.Token, ""
	case p.Lookup != "":
		in = looks[p.Lookup]
	case p.Doc == "resource":
		in = op.Old
	case p.Doc == "request":
		in = op.Next
	}
	if in == nil {
		return nil, false, false
	}
	if name == "" { // the document itself
		return in, true, true
	}
	v, found = in[name]
	for _, k := range p.Sub {
		if in, inside = v.(map[string]any); !found || !inside {
			return nil, false, false
		}
		v, found = in[k]
	}
	return v, found, true
}
