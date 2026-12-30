package firestore

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Cedar compares values of one type, and its sets have no order. Firestore
// compares any two values. So where a side can be a list, a map or a value of
// another kind than the other side, the enforcement point compares them, and
// context.values has the answer. A side that is missing leaves it out, so that
// the rules say no to == and to != alike.

// Operand is one side of such a comparison, or a value inside it: a "part" of a
// document, a claim or the like (Default is there for what map.get() falls back
// to), a "calc" (numbers in the rules too), a "text", a "bool", "null", a "list"
// or a "map" with the Items by their Keys, or a "get": what the map.get()s in Get
// give, the first one on the map in Part.
type Operand struct {
	Kind    string      `json:"kind"`
	Part    *LookupPart `json:"part,omitempty"`
	Default *Operand    `json:"default,omitempty"`
	Calc    []CalcStep  `json:"calc,omitempty"`
	Text    string      `json:"text,omitempty"`
	Bool    bool        `json:"bool,omitempty"`
	Keys    []string    `json:"keys,omitempty"`
	Items   []Operand   `json:"items,omitempty"`
	Get     []GetOp     `json:"get,omitempty"`
}

// fixed tells whether nothing in o depends on the request.
func (o *Operand) fixed() bool {
	switch o.Kind {
	case "part", "get":
		return false
	case "calc":
		return len(o.Calc) == 1 && o.Calc[0].Op == "number"
	}
	return !slices.ContainsFunc(o.Items, func(e Operand) bool { return !e.fixed() })
}

// whole tells whether o is a list or map of the rules file, or a whole document.
func (o *Operand) whole() bool {
	p := o.Part
	return o.Kind == "list" || o.Kind == "map" || o.Kind == "part" && (p.Doc != "" || p.Lookup != "") && p.Field == ""
}

// isEmpty tells whether o is [] in the rules.
func (o *Operand) isEmpty() bool { return o.Kind == "list" && len(o.Items) == 0 }

// isList tells whether o is a list, or what map.get() reads with a list as the default.
func (o *Operand) isList() bool {
	return o.Kind == "list" || o.Default != nil && o.Default.Kind == "list"
}

// ofDocument tells whether o reads the stored document, which a query doesn't
// have yet, or something that is found through it.
func (o *Operand) ofDocument(t *translator) bool {
	reads := func(p *LookupPart) bool {
		if p.Lookup != "" {
			return slices.ContainsFunc(t.looked, func(l *lookup) bool {
				return l.Name == p.Lookup && slices.ContainsFunc(l.Parts, func(q LookupPart) bool { return q.Doc == "resource" || t.namesDocument(q.Param) })
			})
		}
		return p.Doc == "resource" || t.namesDocument(p.Param)
	}
	return o.Part != nil && reads(o.Part) || o.Default != nil && o.Default.ofDocument(t) ||
		slices.ContainsFunc(o.Calc, func(s CalcStep) bool { return s.Part != nil && reads(s.Part) }) ||
		slices.ContainsFunc(o.Items, func(e Operand) bool { return e.ofDocument(t) }) ||
		slices.ContainsFunc(o.Get, func(g GetOp) bool { return g.Default.ofDocument(t) })
}

// namesDocument tells whether a wildcard is the document's own ID.
func (t *translator) namesDocument(param string) bool {
	last := t.cur.Tmpl[len(t.cur.Tmpl)-1]
	return param != "" && (param == "__id__" || param == last.Var)
}

// operandOf is v for the enforcement point to compare, nil if it can't work v
// out: ranges, joined texts, sets, durations and request.time.
func (t *translator) operandOf(v *val) *Operand {
	part := func(p LookupPart) *Operand { return &Operand{Kind: "part", Part: &p} }
	switch {
	case v.k == kNull:
		return &Operand{Kind: "null"}
	case v.k == kGetVal:
		return v.operand
	case v.k != kExpr && v.k != kLiteral || v.computed || v.distinct || v.keySet:
		return nil
	case v.operand != nil:
		return v.operand
	case v.str != nil:
		return &Operand{Kind: "text", Text: *v.str}
	case v.num != nil:
		return &Operand{Kind: "calc", Calc: stepsOf(v)}
	case v.docRoot == "lookup":
		return part(LookupPart{Lookup: v.look.Name})
	case v.docRoot == "resource":
		return part(LookupPart{Doc: "resource"})
	case v.docRoot == "next":
		return part(LookupPart{Doc: "request"})
	case v.lookField != nil:
		if v.look != nil {
			v.look.Type.counted[v.lookField.Field] = true
		}
		return part(*v.lookField)
	case v.param != "":
		return part(LookupPart{Param: v.param})
	case v.authUID:
		return part(LookupPart{Auth: "uid"})
	case v.calc != nil && (v.t.numeric() || v.t.Kind == "datetime"):
		return &Operand{Kind: "calc", Calc: v.calc}
	}
	if p, ok := fieldPart(v); ok {
		return part(p)
	}
	return nil
}

// anyKind tells whether v is a value of a document or a claim, which can be of any kind.
func anyKind(v *val) bool {
	_, field := fieldPart(v)
	return field || v.k == kExpr && (v.lookField != nil || withDefault(v))
}

// withDefault tells whether v is what map.get() reads.
func withDefault(v *val) bool { return v.operand != nil && v.operand.Default != nil }

// oneKind tells whether v is a text, a number or a yes or no whatever the request is.
func oneKind(v *val) bool {
	return v.k == kExpr && (v.str != nil || v.num != nil || v.authUID || v.param != "" || v.operand != nil && v.operand.Kind == "bool")
}

// literal is a list or a map of the rules file that Cedar has no form for.
func literal(what string, o *Operand) *val {
	return &val{k: kLiteral, cedar: what, operand: o, t: &Type{}}
}

// mapLit is {'key': value, ...}. As in Firestore, the last value of a key counts.
func (t *translator) mapLit(m *MapLit, en *env) *val {
	o := &Operand{Kind: "map"}
	for i, k := range m.Keys {
		key := t.val(k, en)
		if key.str == nil {
			fail("a map with a computed key")
		}
		v := t.val(m.Vals[i], en)
		e := t.operandOf(v)
		if e == nil {
			fail("a map with %s in it", v.describe())
		}
		if j := slices.Index(o.Keys, *key.str); j >= 0 {
			if !o.Items[j].fixed() {
				fail("a map that has the key %q twice", *key.str)
			}
			o.Items[j] = *e
			continue
		}
		o.Keys, o.Items = append(o.Keys, *key.str), append(o.Items, *e)
	}
	return literal("a map", o)
}

// equalSides compares x and y by op where Cedar can't, or not with Firestore's
// answer for every kind of value. It is nil where the plain comparison does.
func (t *translator) equalSides(x, y *val, op string) *val {
	ox, oy := t.operandOf(x), t.operandOf(y)
	if ox == nil || oy == nil {
		return nil
	}
	if ox.fixed() && oy.fixed() {
		a, ok1 := ox.value(nil, Op{}, lookedUp{})
		b, ok2 := oy.value(nil, Op{}, lookedUp{})
		if !ok1 || !ok2 {
			return nil
		}
		same := strconv.FormatBool(sameValue(a, b, true) == (op == "=="))
		other := strconv.FormatBool(sameValue(a, b, true) != (op == "=="))
		return boolPair(same, other)
	}
	if y.k == kNull && x.docRoot != "" || x.k == kNull && y.docRoot != "" {
		return nil
	}
	wholes := ox.whole() || oy.whole() || x.k == kLiteral || y.k == kLiteral
	switch {
	case wholes:
	case x.k == kNull || y.k == kNull:
		if x.lookField == nil && y.lookField == nil && !withDefault(x) && !withDefault(y) {
			return nil
		}
	case anyKind(x) && anyKind(y):
		if !t.infer && x.t.numeric() && y.t.numeric() && !t.listing && (x.lookField != nil || y.lookField != nil) {
			// The rules take both for numbers, and so does Cedar.
			return nil
		}
		if !t.listing {
			break
		}
		// A query has a filter only for what Cedar compares, and for a field of
		// its documents beside a claim, both as JSON.
		if isClaim(x) || isClaim(y) {
			a, ok1 := t.jsonOf(x)
			b, ok2 := t.jsonOf(y)
			if !ok1 || !ok2 || !ox.ofDocument(t) && !oy.ofDocument(t) {
				break
			}
			return t.equal(ox, oy, op, expr("("+a.cedar+" "+op+" "+b.cedar+")", tBool(), a.guards, b.guards))
		}
		if plain := t.tryPlain(x, y, op); plain != nil {
			return t.equal(ox, oy, op, plain)
		}
	case oneKind(x) && oneKind(y):
		if t.infer || t.sameKind(x, y) {
			return nil
		}
	case (oneKind(x) || oneKind(y)) && (anyKind(x) || anyKind(y)) && !isClaim(x) && !isClaim(y):
		if t.infer {
			return nil
		}
		if t.sameKind(x, y) {
			c := x
			if anyKind(y) {
				c = y
			}
			switch {
			case withDefault(c) && c.operand.Part.Lookup == "":
				// A value of another kind is there, and not the default.
				if t.listing {
					return t.equal(ox, oy, op, t.tryPlain(x, y, op))
				}
			case c.lookField != nil && (op == "!=") != t.negated:
				// The rules needn't read a value whose kind they don't expect.
			default:
				return nil
			}
		}
	default:
		return nil
	}
	if t.infer && !wholes {
		t.unifyPair(x, y)
	}
	typed := func(v *val) bool { return v.t != nil && (v.t.Kind == "Set" || v.t.Kind == "Record") }
	if t.listing && (wholes || typed(x) || typed(y)) && !ox.isEmpty() && !oy.isEmpty() && (ox.ofDocument(t) || oy.ofDocument(t)) {
		t.issue(t.line, SevApprox, "Cedar can't compare these two values of the stored document: a query that needs the answer is refused, since it has no document yet")
	}
	return t.equal(ox, oy, op, nil)
}

// equal has the enforcement point compare two values. Where it couldn't, since a
// query has no document yet, plain is the comparison.
func (t *translator) equal(x, y *Operand, op string, plain *val) *val {
	v := t.value(ValueInfo{Kind: "equal", Sides: []Operand{*x, *y}})
	g := and(v.guards...)
	eq, ne := and(g, v.cedar), and(g, "!"+v.cedar)
	if op == "!=" {
		eq, ne = ne, eq
	}
	if plain != nil {
		pick := func(yes string, neg bool) string {
			return "(if " + g + " then " + yes + " else " + whole(plain, neg) + ")"
		}
		not := "!" + v.cedar
		if op == "==" {
			return boolPair(pick(v.cedar, false), pick(not, true))
		}
		return boolPair(pick(not, false), pick(v.cedar, true))
	}
	return boolPair(eq, ne)
}

// unlike is ne, which says that x and y of one kind differ, or a yes where one
// of them is a value of another kind.
func (t *translator) unlike(x, y *val, ne string) string {
	ox, oy := t.operandOf(x), t.operandOf(y)
	if ox == nil || oy == nil {
		return ne
	}
	return or(ne, whole(t.equal(ox, oy, "!=", nil), false))
}

// markText notes a field of the document that is compared with a text.
func (t *translator) markText(x, y *val) {
	if p, ok := fieldPart(y); ok && p.Doc != "" {
		x, y = y, x
	}
	if p, ok := fieldPart(x); ok && p.Doc != "" && y.t.Kind == "String" {
		path := append([]string{p.Field}, p.Sub...)
		t.cur.texts[valuePath(path...)] = path
	}
}

// noTexts is doc with what isn't text at these fields as something that equals
// no text: JSON has times, bytes and references as texts too.
func noTexts(doc map[string]any, types map[string]string, fields [][]string) map[string]any {
	if len(types) == 0 || len(fields) == 0 || doc == nil {
		return doc
	}
	byPath := typesByPath(types)
	for _, path := range fields {
		switch t := byPath[valuePath(path...)]; t {
		case "timestamp", "bytes", "reference":
			doc = replaceText(doc, path, otherListValue+t+":")
		}
	}
	return doc
}

func replaceText(doc map[string]any, path []string, prefix string) map[string]any {
	doc = maps.Clone(doc)
	switch v := doc[path[0]].(type) {
	case string:
		if len(path) == 1 {
			doc[path[0]] = prefix + v
		}
	case map[string]any:
		if len(path) > 1 {
			doc[path[0]] = replaceText(v, path[1:], prefix)
		}
	}
	return doc
}

// attempt is what f translates, nil if it can't.
func (t *translator) attempt(f func() *val) (v *val) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(bail); !ok {
				panic(r)
			}
			v = nil
		}
	}()
	return f()
}

// tryPlain is the comparison that Cedar does, nil if there is none.
func (t *translator) tryPlain(x, y *val, op string) *val {
	return t.attempt(func() *val {
		t.unifyPair(x, y)
		if x.t.Kind == "Set" || x.t.Kind == "Record" {
			return nil
		}
		if !t.infer {
			x, y = t.found(x), t.found(y)
		}
		if fractional(x, y) {
			return compareNumbers(x, y, op)
		}
		return expr("("+x.cedar+" "+op+" "+y.cedar+")", tBool(), x.guards, y.guards)
	})
}

// cedarPlain is the comparison of the shaped Cedar attributes, without reading
// a lookup's field from context.values.
func (t *translator) cedarPlain(x, y *val, op string) *val {
	return t.attempt(func() *val {
		t.unifyPair(x, y)
		if x.t.Kind == "Set" || x.t.Kind == "Record" {
			return nil
		}
		if fractional(x, y) {
			return compareNumbers(x, y, op)
		}
		return expr("("+x.cedar+" "+op+" "+y.cedar+")", tBool(), x.guards, y.guards)
	})
}

// foundKinds are the kinds of ValueInfo that are what get() finds, if it is of
// a type of Cedar.
var foundKinds = map[string]string{"String": "text", "Bool": "flag", "Number": "number"}

// found is v, or if get() reads it the same from context.values, where a value
// of another type than the rules expect is no error.
func (t *translator) found(v *val) *val {
	o := t.operandOf(v)
	kind := foundKinds[v.t.Kind]
	if o == nil || o.Part == nil || o.Part.Lookup == "" || kind == "" {
		return v
	}
	return t.value(ValueInfo{Kind: kind, Sides: []Operand{*o}})
}

func (t *translator) sameKind(x, y *val) bool {
	return x.t.String() == y.t.String() || x.t.numeric() && y.t.numeric()
}

// compareBools compares two conditions that can be errors: then there is no
// answer to either == or !=.
func compareBools(x, y *val, op string) *val {
	eq := or(paren(and(whole(x, false), whole(y, false))), paren(and(whole(x, true), whole(y, true))))
	ne := or(paren(and(whole(x, false), whole(y, true))), paren(and(whole(x, true), whole(y, false))))
	if op == "==" {
		return boolPair(eq, ne)
	}
	return boolPair(ne, eq)
}

// isWhole is `x is list` or `x is map`, whatever is in it: the types of Cedar
// also say what a list holds.
func (t *translator) isWhole(x *val, name, kind string) *val {
	o := t.operandOf(x)
	if o == nil || x.k != kLiteral && !anyKind(x) {
		return nil
	}
	v := t.value(ValueInfo{Kind: "kind", Sides: []Operand{*o}})
	g := and(v.guards...)
	is, isNot := v.cedar+" == "+cedarString(name), v.cedar+" != "+cedarString(name)
	if !t.listing || !o.ofDocument(t) || o.Default != nil {
		return boolPair(and(g, is), and(g, isNot))
	}
	// A query has no document yet, but a filter can ask for what fits.
	plain := expr("true", tBool(), x.guards)
	if x.t.Kind != kind {
		plain = expr("false", tBool())
	}
	return boolPair("(if "+g+" then "+is+" else "+whole(plain, false)+")", "(if "+g+" then "+isNot+" else "+whole(plain, true)+")")
}

// lookedUp are the documents that get() finds, and their type maps, by the name
// of the lookup.
type lookedUp struct {
	docs  map[string]map[string]any
	types map[string]map[string]string
}

// value is what o stands for, with the values that JSON holds as texts as what
// they are. It is false if something in it is missing.
func (o *Operand) value(params map[string]any, op Op, looks lookedUp) (any, bool) {
	switch o.Kind {
	case "null":
		return nil, true
	case "text":
		return o.Text, true
	case "bool":
		return o.Bool, true
	case "calc":
		return calculated(o.Calc, params, op, looks)
	case "list":
		out := make([]any, len(o.Items))
		for i := range o.Items {
			var ok bool
			if out[i], ok = o.Items[i].value(params, op, looks); !ok {
				return nil, false
			}
		}
		return out, true
	case "map":
		out := make(map[string]any, len(o.Items))
		for i := range o.Items {
			var ok bool
			if out[o.Keys[i]], ok = o.Items[i].value(params, op, looks); !ok {
				return nil, false
			}
		}
		return out, true
	case "get":
		v, at, ok := o.got(params, op, looks)
		if !ok || at == nil {
			return v, ok
		}
		return withTypes(v, valuePath(at...), typesAt(*o.Part, op, looks))
	case "part":
		p := *o.Part
		if p.Auth == "uid" {
			return op.UID, op.UID != ""
		}
		v, found, inside := valueAt(p, params, op, looks.docs)
		if !found {
			in := p
			if len(p.Sub) > 0 {
				in.Sub = p.Sub[:len(p.Sub)-1]
			}
			if inside && o.Default != nil && (len(p.Sub) == 0 || typeAt(in, op, looks) == "") {
				return o.Default.value(params, op, looks)
			}
			return nil, false
		}
		at := p.Sub
		if p.Field != "" {
			at = append([]string{p.Field}, p.Sub...)
		}
		return withTypes(v, valuePath(at...), typesAt(p, op, looks))
	}
	return nil, false
}

// typesAt are the types, by valuePath, of the document that p is in.
func typesAt(p LookupPart, op Op, looks lookedUp) map[string]string {
	switch {
	case p.Lookup != "":
		return typesByPath(looks.types[p.Lookup])
	case p.Doc == "resource":
		return typesByPath(op.OldTypes)
	case p.Doc == "request":
		return typesByPath(op.NextTypes)
	}
	return nil
}

// typeAt is the type of what is at p, "" if JSON tells it.
func typeAt(p LookupPart, op Op, looks lookedUp) string {
	at := p.Sub
	if p.Field != "" {
		at = append([]string{p.Field}, p.Sub...)
	}
	return typesAt(p, op, looks)[valuePath(at...)]
}

// typesByPath are a document's types by valuePath.
func typesByPath(types map[string]string) map[string]string {
	out := make(map[string]string, len(types))
	for field, below := range typesByField(types) {
		for at, t := range below {
			out[valuePath(field)+at] = t
		}
	}
	return out
}

// compared is what the rules asked of the sides: whether two are equal, what
// kind of value one is, or that value if it is of the one type.
func (vi *ValueInfo) compared(params map[string]any, op Op, looks lookedUp) (any, bool) {
	switch vi.Kind {
	case "text", "flag", "number":
		// A filter has the texts that JSON has.
		v, ok := vi.Sides[0].value(params, op, lookedUp{docs: looks.docs})
		if !ok {
			return nil, false
		}
		switch x := v.(type) {
		case string:
			return x, vi.Kind == "text"
		case bool:
			return x, vi.Kind == "flag"
		}
		n, ok := rules.NumberOf(v)
		return n, ok && vi.Kind == "number"
	}
	vals := make([]any, len(vi.Sides))
	for i := range vi.Sides {
		var ok bool
		if vals[i], ok = vi.Sides[i].value(params, op, looks); !ok {
			return nil, false
		}
	}
	if vi.Kind == "match" || vi.Kind == "trim" || vi.Kind == "trimSize" {
		s, isText := vals[0].(string)
		if !isText {
			return nil, false
		}
		if vi.Trim || vi.Kind == "trim" || vi.Kind == "trimSize" {
			s = trimText(s)
		}
		switch vi.Kind {
		case "trim":
			return s, true
		case "trimSize":
			return int64(utf16Size(s)), true
		case "match":
			re, err := compileWhole(vi.Pat)
			if err != nil {
				return nil, false
			}
			return re.MatchString(s), true
		}
	}
	switch {
	case vi.Kind == "listSize" || vi.Kind == "distinct":
		return sizeOf(vi.Kind, vals[0])
	case vi.Kind == "equal" && len(vals) == 2:
		return sameValue(vals[0], vals[1], true), true
	case vi.Kind == "kind" && len(vals) == 1:
		switch vals[0].(type) {
		case []any:
			return "list", true
		case map[string]any:
			return "map", true
		}
		return "other", true
	case vi.Kind == "type" && len(vals) == 1:
		return typeOf(vals[0]), true
	case len(vals) == 2:
		for i, s := range vi.Sides {
			if s.Part != nil && (s.Part.Claim != "" || s.Part.Auth != "") {
				vals[i] = wholeNumbers(vals[i])
			}
		}
		if _, isMap := vals[1].(map[string]any); isMap && vi.Sides[1].isList() {
			// The rules take it for a list.
			return nil, false
		}
		return listAnswer(vi.Kind, vals[0], vals[1])
	}
	return nil, false
}

// sameValue tells whether == holds for two values in Firestore's rules. NaN
// equals nothing. A whole number and a double that aren't inside something are
// compared as doubles.
func sameValue(a, b any, outside bool) bool {
	x, ok1 := rules.NumberOf(a)
	y, ok2 := rules.NumberOf(b)
	if ok1 || ok2 {
		return ok1 && ok2 && sameNumber(x, y, outside)
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case time.Time:
		y, ok := b.(time.Time)
		return ok && x.Equal(y)
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case typedText:
		y, ok := b.(typedText)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, func(a, b any) bool { return sameValue(a, b, false) })
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, there := y[k]; !there || !sameValue(v, w, false) {
				return false
			}
		}
		return true
	}
	return false
}

func sameNumber(x, y any, outside bool) bool {
	i, whole1 := x.(int64)
	j, whole2 := y.(int64)
	if whole1 && whole2 {
		return i == j
	}
	f, _ := number(x)
	g, _ := number(y)
	if whole1 == whole2 || outside {
		return f == g
	}
	// Exactly: 2^53 + 1 is no double.
	if whole1 {
		f = g
	} else {
		i = j
	}
	return f == math.Trunc(f) && f >= math.MinInt64 && f < 1<<63 && int64(f) == i
}

func sidesKey(sides []Operand) string {
	if sides == nil {
		return ""
	}
	b, _ := json.Marshal(sides)
	return string(b)
}

// pruneValues leaves out the values that no policy reads.
func (t *translator) pruneValues(policies string) {
	unread := func(name string) bool {
		return !mentions(policies, "context.values."+name) && !mentions(policies, has("context.values", name))
	}
	t.valued = slices.DeleteFunc(t.valued, func(v *ValueInfo) bool { return unread(v.Name) })
	for _, et := range t.types {
		for name := range et.values {
			if unread(name) {
				delete(et.values, name)
			}
		}
	}
}

// readBy tells whether the policies read field name of a document of type et, be
// it the document that they are about or one that get() finds.
func (t *translator) readBy(policies string, et *entityType, name string) bool {
	for _, l := range t.looked {
		for _, at := range []string{"context.lookups." + l.Name, "context.after." + l.Name + ".data"} {
			if l.Type == et && (mentions(policies, attr(at, name)) || mentions(policies, has(at, name))) {
				return true
			}
		}
	}
	for _, p := range strings.Split(policies, "\n@id(") {
		if strings.Contains(p, "\n  resource is "+et.Name+"\n") && (mentions(p, attr("", name)) || mentions(p, has("", name))) {
			return true
		}
	}
	return false
}
