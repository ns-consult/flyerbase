package firestore

import (
	"github.com/ns-consult/flyerbase/internal/rules"
)

// got tells whether v is a map.get() whose value the enforcement point reads:
// a null default, an empty map default, a list of names as the key, or a get()
// of such a value.
func got(v *val) bool {
	return v != nil && v.operand != nil && v.operand.Kind == "get"
}

// mapGet translates map.get() for a null default, an empty-map default, a list
// of literal names as the key, or a receiver that is itself such a get(). It
// returns nil when the existing translation of a text, number, boolean or list
// default still applies. A map with something in it as the default, and a key
// that is known only when the request comes, stay untranslated.
func (t *translator) mapGet(recv *val, args []*val) *val {
	if len(args) != 2 {
		return nil
	}
	walk, soft, keyOK := getWalk(args[0])
	d := args[1]
	empty := emptyMap(d)
	nullDef := d.k == kNull
	need := got(recv) || soft || nullDef || empty
	if !need {
		return nil
	}
	if recv.dyn != nil || !keyOK {
		// A key known at request time is look-up-somebodys-role's, including
		// roles.get(request.auth.uid, ''). A list of names with such a key
		// stays untranslated later.
		return nil
	}
	if recv.k != kExpr && !got(recv) {
		fail("get() of %s", recv.describe())
	}
	if mapDefault(d) && !empty {
		fail("get() default is a map")
	}
	do := t.operandOf(d)
	if do == nil {
		fail("get() default is %s", d.describe())
	}
	ro := t.recvOperand(recv)
	if ro == nil {
		fail("get() of %s", recv.describe())
	}
	o := &Operand{Kind: "get", Walk: walk, Soft: soft, Default: do}
	if got(recv) {
		inner := *recv.operand
		o.Recv = &inner
	} else {
		o.Part = ro.Part
	}
	v := literal("get()", o)
	if d.t != nil {
		v.t = d.t
	}
	v.needsDoc = recv.needsDoc
	return v
}

// getWalk is the names get() reads: one literal, or a list of literals.
// soft is a list of names, which falls back when a name on the way is missing
// or is not a map.
func getWalk(key *val) (walk []string, soft, ok bool) {
	if key.str != nil {
		return []string{*key.str}, false, true
	}
	if key.operand == nil || key.operand.Kind != "list" || len(key.operand.Items) == 0 {
		return nil, false, false
	}
	for _, it := range key.operand.Items {
		if it.Kind != "text" || !it.fixed() {
			return nil, false, false
		}
		walk = append(walk, it.Text)
	}
	return walk, true, true
}

func emptyMap(v *val) bool {
	return v != nil && v.operand != nil && v.operand.Kind == "map" && len(v.operand.Keys) == 0
}

func mapDefault(v *val) bool {
	return v != nil && v.operand != nil && v.operand.Kind == "map"
}

// recvOperand is the map that get() reads.
func (t *translator) recvOperand(recv *val) *Operand {
	if got(recv) {
		return recv.operand
	}
	if recv.tokenRoot {
		return &Operand{Kind: "part", Part: &LookupPart{Auth: "token"}}
	}
	return t.operandOf(recv)
}

// gotValue is what map.get() reads: the default when a name is missing, and
// for a list of names also when a value on the way is not a map. A missing
// receiver, or a receiver that is not a map, is an error.
func (o *Operand) gotValue(params map[string]any, op Op, looks lookedUp) (any, bool) {
	recv, ok := o.gotRecv(params, op, looks)
	if !ok {
		return nil, false
	}
	cur := recv
	for i, name := range o.Walk {
		m, isMap := cur.(map[string]any)
		if !isMap {
			if o.Soft && i > 0 {
				return o.Default.value(params, op, looks)
			}
			return nil, false
		}
		v, found := m[name]
		last := i == len(o.Walk)-1
		if !found {
			if o.Soft || last {
				return o.Default.value(params, op, looks)
			}
			return nil, false
		}
		if last {
			return v, true
		}
		cur = v
	}
	return cur, true
}

func (o *Operand) gotRecv(params map[string]any, op Op, looks lookedUp) (any, bool) {
	if o.Recv != nil {
		v, ok := o.Recv.value(params, op, looks)
		if !ok {
			return nil, false
		}
		_, isMap := v.(map[string]any)
		return v, isMap
	}
	if o.Part == nil {
		return nil, false
	}
	p := *o.Part
	if p.Auth == "token" && p.Claim == "" && p.Field == "" && len(p.Sub) == 0 {
		if op.UID == "" {
			return nil, false
		}
		if op.Token == nil {
			return map[string]any{}, true
		}
		return op.Token, true
	}
	v, found, _ := valueAt(p, params, op, looks.docs)
	if !found {
		return nil, false
	}
	var types map[string]string
	switch {
	case p.Lookup != "":
		types = looks.types[p.Lookup]
	case p.Doc == "resource":
		types = op.OldTypes
	case p.Doc == "request":
		types = op.NextTypes
	}
	if len(types) > 0 {
		at := p.Sub
		if p.Field != "" {
			at = append([]string{p.Field}, p.Sub...)
		}
		var ok bool
		if v, ok = withTypes(v, valuePath(at...), typesByPath(types)); !ok {
			return nil, false
		}
	}
	_, isMap := v.(map[string]any)
	return v, isMap
}

func firestoreType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case string:
		return "string"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	case rules.Double:
		return "float"
	case int, int32, int64:
		return "int"
	case float64:
		if x == float64(int64(x)) {
			return "int"
		}
		return "float"
	case float32:
		if float64(x) == float64(int64(x)) {
			return "int"
		}
		return "float"
	}
	if _, ok := rules.NumberOf(v); ok {
		if _, isDouble := v.(rules.Double); isDouble {
			return "float"
		}
		return "int"
	}
	return "other"
}

func (t *translator) gotIs(x *val, name string) *val {
	if name != "null" {
		if _, ok := typeNames[name]; !ok {
			fail("type %s is not translated", name)
		}
	}
	tv := t.value(ValueInfo{Kind: "type", Sides: []Operand{*x.operand}})
	g := and(tv.guards...)
	var is string
	switch name {
	case "number":
		is = "(" + tv.cedar + ` == "int" || ` + tv.cedar + ` == "float")`
	default:
		is = tv.cedar + " == " + cedarString(name)
	}
	return boolPair(and(g, is), and(g, "!"+paren(is)))
}

func (t *translator) gotIn(x, y *val) *val {
	ox, oy := t.operandOf(x), t.operandOf(y)
	if ox == nil || oy == nil {
		fail("%s in %s", x.describe(), y.describe())
	}
	v := t.value(ValueInfo{Kind: "in", Sides: []Operand{*ox, *oy}})
	g := and(v.guards...)
	return boolPair(and(g, v.cedar), and(g, "!"+v.cedar))
}

func (t *translator) gotHas(recv *val, name string, arg *val) *val {
	ox, oy := t.operandOf(recv), t.operandOf(arg)
	if ox == nil || oy == nil {
		fail("%s needs a list", name)
	}
	v := t.value(ValueInfo{Kind: "has", Pat: name, Sides: []Operand{*ox, *oy}})
	g := and(v.guards...)
	return boolPair(and(g, v.cedar), and(g, "!"+v.cedar))
}

func (t *translator) asGotNumber(v *val) *val {
	if !got(v) {
		return v
	}
	n := t.value(ValueInfo{Kind: "number", Sides: []Operand{*v.operand}})
	n.needsDoc = v.needsDoc
	n.calc = []CalcStep{{Op: "got", Side: v.operand}}
	n.computed = false
	return n
}

func (t *translator) asGotBool(v *val) *val {
	if !got(v) {
		return v
	}
	b := t.value(ValueInfo{Kind: "flag", Sides: []Operand{*v.operand}})
	b.needsDoc = v.needsDoc
	return b
}

func inListOrMap(needle, hay any) (bool, bool) {
	switch h := hay.(type) {
	case []any:
		for _, e := range h {
			if sameValue(needle, e, true) {
				return true, true
			}
		}
		return false, true
	case map[string]any:
		s, ok := needle.(string)
		if !ok {
			return false, true
		}
		_, there := h[s]
		return there, true
	}
	return false, false
}

func hasLists(kind string, a, b any) (bool, bool) {
	left, ok1 := a.([]any)
	right, ok2 := b.([]any)
	if !ok1 || !ok2 {
		return false, false
	}
	contains := func(list []any, v any) bool {
		for _, e := range list {
			if sameValue(v, e, true) {
				return true
			}
		}
		return false
	}
	switch kind {
	case "hasAny":
		for _, e := range right {
			if contains(left, e) {
				return true, true
			}
		}
		return false, true
	case "hasAll":
		for _, e := range right {
			if !contains(left, e) {
				return false, true
			}
		}
		return true, true
	case "hasOnly":
		for _, e := range left {
			if !contains(right, e) {
				return false, true
			}
		}
		return true, true
	}
	return false, false
}
