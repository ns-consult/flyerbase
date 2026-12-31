package firestore

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// map.get() with a default that is null or {}, with a list of names, or on what
// another such get() gives has no form in Cedar. The enforcement point works it
// out on the document, the claims or the document that get() finds as they are,
// and says what the rules ask of the outcome: an Operand of kind "get".

// GetOp is one get() on the map that the step before it gave. With Down, Keys is
// a list of names in the rules, which goes down one name at a time. With Entry,
// it is an entry of a list instead: the one at At, or the Last one. With Field, it
// is a field that has to be there.
type GetOp struct {
	Keys    []string `json:"keys,omitempty"`
	Down    bool     `json:"down,omitempty"`
	Default Operand  `json:"default"`
	Entry   bool     `json:"entry,omitempty"`
	At      int64    `json:"at,omitempty"`
	Last    bool     `json:"last,omitempty"`
	Field   string   `json:"field,omitempty"`
}

// tokenPart is all of the caller's claims.
const tokenPart = "token"

// mapGet is recv.get(key, default) where Cedar has no form for it, nil elsewhere.
func (t *translator) mapGet(recv *val, args []*val) *val {
	if len(args) != 2 || isPick(recv) || recv.k == kChoice || recv.dyn != nil {
		return nil
	}
	key, def := args[0], args[1]
	op := GetOp{}
	switch o := key.operand; {
	case key.str != nil:
		op.Keys = []string{*key.str}
	case o != nil && o.Kind == "list" && len(o.Items) > 0:
		op.Down = true
		for _, e := range o.Items {
			if e.Kind != "text" {
				fail("map.get() with a computed key")
			}
			op.Keys = append(op.Keys, e.Text)
		}
	default:
		return nil
	}
	d := t.sideOf(def)
	emptyMap := d != nil && d.Kind == "map" && len(d.Items) == 0
	if recv.k != kGetVal && !op.Down && def.k != kNull && !emptyMap {
		return nil
	}
	if d == nil || d.Kind == "map" && !emptyMap {
		fail("get() default is %s", def.describe())
	}
	op.Default = *d
	var o Operand
	if recv.k == kGetVal {
		o = *recv.operand
	} else {
		p, ok := t.getPart(recv)
		if !ok {
			fail("get() of %s", recv.describe())
		}
		o = Operand{Kind: "get", Part: &p}
	}
	o.Get = append(slices.Clone(o.Get), op)
	return &val{k: kGetVal, operand: &o, needsDoc: recv.needsDoc || o.Part.Doc == "resource", t: &Type{}}
}

// getPart is where the enforcement point finds the map v: a document, the
// claims, or a field of one of them.
func (t *translator) getPart(v *val) (LookupPart, bool) {
	if v.k != kExpr || v.look != nil && v.look.After {
		return LookupPart{}, false
	}
	if v.cedar == "principal.token" {
		return LookupPart{Auth: tokenPart}, true
	}
	o := t.operandOf(v)
	if o == nil || o.Kind != "part" || o.Default != nil || o.Part.Param != "" || o.Part.Auth != "" {
		return LookupPart{}, false
	}
	// A field that nothing else reads stays out of the schema, so that a value
	// of another form is no error.
	if o.Part.Doc != "" && o.Part.Field != "" {
		t.cur.counted[o.Part.Field] = true
	}
	return *o.Part, true
}

// gets tells whether x or y is a get(), and neither has to be picked first.
func gets(x, y *val) bool {
	picks := func(v *val) bool { return isPick(v) || v.k == kChoice }
	return (x.k == kGetVal || y.k == kGetVal) && !picks(x) && !picks(y)
}

// sideOf is v beside a get(), nil if the enforcement point can't work it out.
func (t *translator) sideOf(v *val) *Operand {
	if v.dyn != nil {
		return nil
	}
	if o := t.operandOf(v); o != nil {
		return o
	}
	if emptyList(v) {
		return &Operand{Kind: "list"}
	}
	return nil
}

// ask is what the rules want to know of sides. It is no answer if one is missing.
func (t *translator) ask(kind string, sides ...*val) *val {
	vi := ValueInfo{Kind: kind}
	for _, s := range sides {
		o := t.sideOf(s)
		if o == nil {
			what := "get() with a default"
			if slices.ContainsFunc(sides, isEntry) {
				what = "an entry of a list"
			}
			fail("%s beside %s", what, s.describe())
		}
		vi.Sides = append(vi.Sides, *o)
	}
	return t.value(vi)
}

// askBool is a yes or no about sides: neither if one of them is missing.
func (t *translator) askBool(kind string, sides ...*val) *val {
	v := t.ask(kind, sides...)
	g := and(v.guards...)
	return withNeeds(boolPair(and(g, v.cedar), and(g, "!"+v.cedar)), sides...)
}

func (t *translator) compareGet(x, y *val, op string) *val {
	v := t.askBool("equal", x, y)
	if op == "!=" {
		return withNeeds(boolPair(v.neg, v.cedar), x, y)
	}
	return v
}

func (t *translator) isGet(x *val, name string) *val {
	names := []string{name}
	switch name {
	case "number":
		names = []string{"int", "float"}
	case "null", "string", "int", "float", "bool", "list", "map", "timestamp", "duration", "bytes", "path", "latlng":
	default:
		fail("type %s is not translated", name)
	}
	v := t.ask("type", x)
	g := and(v.guards...)
	var is []string
	for _, n := range names {
		is = append(is, v.cedar+" == "+cedarString(n))
	}
	one := paren(strings.Join(is, " || "))
	return withNeeds(boolPair(and(g, one), and(g, "!"+one)), x)
}

// getNum is x, or if x is a get() the number that it gives.
func (t *translator) getNum(x *val) *val {
	if x.k != kGetVal {
		return x
	}
	return withNeeds(t.value(ValueInfo{Kind: "calc", Calc: []CalcStep{{Op: "get", Get: x.operand}}}), x)
}

// getCall is a method on what a get() gives.
func (t *translator) getCall(recv *val, name string, args []*val) *val {
	switch {
	case name == "hasAny" || name == "hasAll" || name == "hasOnly":
		noSetOfList(name, recv, args[0])
		if len(args) == 1 {
			return t.askBool(name, recv, args[0])
		}
	case name == "keys" && len(args) == 0 && isEntry(recv):
		v := withNeeds(t.ask("keysOf", recv), recv)
		v.computed, v.keySet = false, true
		return v
	case name == "size" && len(args) == 0:
		return withNeeds(t.value(ValueInfo{Kind: "calc", Calc: []CalcStep{{Op: "getSize", Get: recv.operand}}}), recv)
	}
	if isEntry(recv) {
		fail("%s() of %s", name, recv.describe())
	}
	fail("%s() of a get() with a default", name)
	return nil
}

// got is what the get()s of o give, and where in the document or the claims it
// is, nil if it is a default. An error in Firestore is false.
func (o *Operand) got(params map[string]any, op Op, looks lookedUp) (v any, at []string, ok bool) {
	p := *o.Part
	if p.Auth == tokenPart {
		if op.UID == "" {
			return nil, nil, false
		}
		v = op.Token
	} else {
		var found bool
		if v, found, _ = valueAt(p, params, op, looks.docs); !found {
			return nil, nil, false
		}
		if p.Field != "" {
			at = append(at, p.Field)
		}
		at = append(at, p.Sub...)
	}
	stored, types := true, typesAt(p, op, looks)
	// A geographical point is a map in JSON, but not in Firestore.
	asMap := func(v any) (map[string]any, bool) {
		m, ok := v.(map[string]any)
		return m, ok && (!stored || types[valuePath(at...)] == "")
	}
	for _, g := range o.Get {
		if g.Entry {
			i := g.At
			if v, i, ok = entryOf(v, i, g.Last, !stored || types[valuePath(at...)] == ""); !ok {
				return nil, nil, false
			}
			at = append(at, strconv.FormatInt(i, 10))
			continue
		}
		m, isMap := asMap(v)
		if g.Field != "" {
			if v, ok = m[g.Field]; !isMap || !ok {
				return nil, nil, false
			}
			at = append(at, g.Field)
			continue
		}
		def, ok := g.Default.value(params, op, looks)
		if !isMap || !ok {
			return nil, nil, false
		}
		for i, k := range g.Keys {
			var found bool
			if v, found = m[k]; found {
				at = append(at, k)
			}
			if found && i < len(g.Keys)-1 {
				m, found = asMap(v)
			}
			if !found {
				v, stored = def, false
				break
			}
		}
	}
	if !stored {
		at = nil
	}
	return v, at, true
}

// typeOf is the name that `is` has for v.
func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "bool"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	case []byte:
		return "bytes"
	case typedText:
		if x.kind == "reference" {
			return "path"
		}
		return "latlng"
	}
	if n, ok := rules.NumberOf(v); ok {
		if _, double := n.(rules.Double); double {
			return "float"
		}
		return "int"
	}
	return "timestamp"
}

// sameElement tells whether Firestore finds a in a list by b. Unlike ==, this
// tells 5 from 5.0.
func sameElement(a, b any) bool {
	x, ok1 := rules.NumberOf(a)
	y, ok2 := rules.NumberOf(b)
	if ok1 && ok2 {
		_, double1 := x.(rules.Double)
		_, double2 := y.(rules.Double)
		return double1 == double2 && x == y
	}
	return sameValue(a, b, false)
}

// wholeNumbers is what a claim holds, with 5.0 as 5: a token doesn't tell them apart.
func wholeNumbers(v any) any {
	if list, ok := v.([]any); ok {
		out := make([]any, len(list))
		for i, e := range list {
			out[i] = wholeNumbers(e)
		}
		return out
	}
	if n, ok := rules.NumberOf(v); ok {
		if f, double := n.(rules.Double); double && float64(f) == math.Trunc(float64(f)) && math.Abs(float64(f)) < 1<<63 {
			return int64(f)
		}
	}
	return v
}

// listAnswer is Firestore's answer to x in y ("within"), or to x.hasAny(y),
// hasAll and hasOnly. It is false if there is none.
func listAnswer(kind string, x, y any) (yes, ok bool) {
	holds := func(list []any, v any) bool {
		return slices.ContainsFunc(list, func(e any) bool { return sameElement(e, v) })
	}
	if kind == "within" {
		if m, isMap := y.(map[string]any); isMap {
			name, isText := x.(string)
			_, there := m[name]
			return isText && there, isText
		}
		list, isList := y.([]any)
		return isList && holds(list, x), isList
	}
	a, ok1 := x.([]any)
	b, ok2 := y.([]any)
	if !ok1 || !ok2 {
		return false, false
	}
	inA := func(v any) bool { return holds(a, v) }
	notInA := func(v any) bool { return !holds(a, v) }
	switch kind {
	case "hasAny":
		return slices.ContainsFunc(b, inA), true
	case "hasAll":
		return !slices.ContainsFunc(b, notInA), true
	case "hasOnly":
		return !slices.ContainsFunc(a, func(v any) bool { return !holds(b, v) }), true
	}
	return false, false
}
