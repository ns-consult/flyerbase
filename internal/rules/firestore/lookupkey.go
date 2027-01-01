package firestore

import (
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// pickInfo is a map lookup whose key is known only when the request comes:
// map[key] or map.get(key, default), then Sub fields of that value.
type pickInfo struct {
	Map        LookupPart
	Key        LookupPart
	Sub        []string
	HasDefault bool
	Default    any
}

func copyPart(p LookupPart) LookupPart {
	p.Sub = append([]string{}, p.Sub...)
	return p
}

// mapPart is where the enforcement point finds the map that is indexed.
func mapPart(v *val) (LookupPart, bool) {
	if v == nil || v.dyn != nil || v.computed {
		return LookupPart{}, false
	}
	switch {
	case v.lookField != nil:
		return copyPart(*v.lookField), true
	case v.docRoot == "resource":
		return LookupPart{Doc: "resource"}, true
	case v.docRoot == "next":
		return LookupPart{Doc: "request"}, true
	case v.docRoot == "lookup" && v.look != nil:
		return LookupPart{Lookup: v.look.Name, After: v.look.After}, true
	case v.cedar == "principal.token":
		return LookupPart{Doc: "token"}, true
	}
	if p, ok := fieldPart(v); ok {
		return p, true
	}
	return LookupPart{}, false
}

// keyPart is a key that is a text known at request time: request.auth.uid, a
// claim, a path name or a document field. Literals stay static members.
func keyPart(v *val) (LookupPart, bool) {
	if v == nil || v.dyn != nil || v.str != nil || v.computed {
		return LookupPart{}, false
	}
	src := v.textSource()
	if src == nil {
		return LookupPart{}, false
	}
	return copyPart(*src), true
}

func pickNeedsDoc(p pickInfo) bool {
	return p.Map.Doc == "resource" || p.Key.Doc == "resource"
}

func (t *translator) pickValue(p pickInfo, kind string) *val {
	return t.pickValueOf(p, ValueInfo{Kind: kind})
}

// matchKeyed is x.matches(pat) for a value whose key is only known when the
// request comes. One that is no text has no answer.
func (t *translator) matchKeyed(x *val, pat string) *val {
	v := t.pickValueOf(*x.dyn, ValueInfo{Kind: "pickMatch", Pat: pat})
	v.needsDoc = v.needsDoc || x.needsDoc
	return v
}

// pickValueOf is what the enforcement point works out of p, as vi's kind says.
func (t *translator) pickValueOf(p pickInfo, vi ValueInfo) *val {
	kind := vi.Kind
	vi = ValueInfo{Pat: vi.Pat, Kind: kind, Parts: []LookupPart{copyPart(p.Map)}, Key: ptrPart(p.Key), Sub: append([]string{}, p.Sub...), HasDefault: p.HasDefault, Default: p.Default}
	v := t.value(vi)
	v.computed = false
	if kind == "pick" {
		info := p
		info.Map, info.Key = copyPart(p.Map), copyPart(p.Key)
		info.Sub = append([]string{}, p.Sub...)
		v.dyn = &info
	}
	if pickNeedsDoc(p) {
		v.needsDoc = true
	}
	return v
}

func ptrPart(p LookupPart) *LookupPart {
	c := copyPart(p)
	return &c
}

// pickIndex translates map[key] or, with def, map.get(key, def).
func (t *translator) pickIndex(recv, key, def *val) *val {
	m, ok := mapPart(recv)
	if !ok {
		return nil
	}
	k, ok := keyPart(key)
	if !ok && key != nil && key.str != nil {
		k, ok = LookupPart{Lit: *key.str}, true
	}
	if !ok {
		return nil
	}
	if recv.t != nil && (recv.docField != nil || recv.claim != "" || recv.deep != nil || recv.lookField != nil) {
		// The map is read from the raw document or claims, so it must not
		// be typed as a string: a list or a text there is a no, not a 400.
		recv.t.Kind = "DynMap"
		recv.t.Fields = nil
		recv.t.Elem = nil
	}
	p := pickInfo{Map: m, Key: k}
	if def != nil {
		lit, ok := literalValue(def)
		if !ok {
			fail("map.get() default is %s", def.describe())
		}
		if d, ok := lit.(rules.Double); ok {
			lit = float64(d) // the manifest has a number of its own for it
		}
		p.HasDefault, p.Default = true, lit
	}
	v := t.pickValue(p, "pick")
	if recv.needsDoc || key.needsDoc || pickNeedsDoc(p) {
		v.needsDoc = true
	}
	return v
}

func (t *translator) pickMember(x *val, name string) *val {
	p := *x.dyn
	p.Map, p.Key = copyPart(p.Map), copyPart(p.Key)
	p.Sub = append(append([]string{}, p.Sub...), name)
	v := t.pickValue(p, "pick")
	v.needsDoc = x.needsDoc || v.needsDoc
	return v
}

func literalValue(v *val) (any, bool) {
	switch {
	case v.k == kNull:
		return nil, true
	case v.str != nil:
		return *v.str, true
	case v.num != nil:
		return v.num, true
	case v.t != nil && v.t.Kind == "Bool" && (v.cedar == "true" || v.cedar == "false"):
		return v.cedar == "true", true
	}
	return nil, false
}

func encodeLit(v *val) (string, bool) {
	if v.k == kNull {
		return "null", true
	}
	lit, ok := literalValue(v)
	if !ok {
		return "", false
	}
	return encode(lit)
}

// encOf is the enforcement point's encoding of v, so that values of any type
// can be compared.
func (t *translator) encOf(v *val) (*val, bool) {
	if v.dyn != nil {
		return v, true
	}
	if enc, ok := encodeLit(v); ok {
		return expr(cedarString(enc), tString()), true
	}
	if j, ok := t.jsonOf(v); ok {
		return j, true
	}
	if v.lookField != nil {
		p := copyPart(*v.lookField)
		e := t.value(ValueInfo{Kind: "enc", Parts: []LookupPart{p}})
		e.computed = false
		return e, true
	}
	if src := v.textSource(); src != nil && v.str == nil {
		e := t.value(ValueInfo{Kind: "enc", Parts: []LookupPart{copyPart(*src)}})
		e.computed = false
		if src.Doc == "resource" {
			e.needsDoc = true
		}
		return e, true
	}
	if v.param != "" {
		e := t.value(ValueInfo{Kind: "enc", Parts: []LookupPart{{Param: v.param}}})
		e.computed = false
		return e, true
	}
	if v.authUID {
		e := t.value(ValueInfo{Kind: "enc", Parts: []LookupPart{{Auth: "uid"}}})
		e.computed = false
		return e, true
	}
	return nil, false
}

func (t *translator) compareKeyed(x, y *val, op string) *val {
	if x.k == kNull {
		x, y = y, x
	}
	if y.k == kNull {
		enc, ok := t.encOf(x)
		if !ok {
			fail("comparing %s with null", x.describe())
		}
		g := and(enc.guards...)
		isNull := and(g, enc.cedar+` == "null"`)
		nonNull := and(g, enc.cedar+` != "null"`)
		if op == "==" {
			return withNeeds(boolPair(isNull, nonNull), x, y)
		}
		return withNeeds(boolPair(nonNull, isNull), x, y)
	}
	xe, ok1 := t.encOf(x)
	ye, ok2 := t.encOf(y)
	if !ok1 || !ok2 {
		fail("comparing %s with %s", x.describe(), y.describe())
	}
	g := and(append(append([]string{}, xe.guards...), ye.guards...)...)
	eq, ne := and(g, xe.cedar+" == "+ye.cedar), and(g, xe.cedar+" != "+ye.cedar)
	if op == "==" {
		return withNeeds(boolPair(eq, ne), x, y)
	}
	return withNeeds(boolPair(ne, eq), x, y)
}

func (t *translator) pickNum(x *val) *val {
	if x.dyn == nil {
		return x
	}
	n := t.pickValue(*x.dyn, "pickNum")
	n.needsDoc = x.needsDoc
	return n
}

func (t *translator) orderKeyed(x, y *val, op string) *val {
	if x.dyn != nil {
		x = t.pickNum(x)
	}
	if y.dyn != nil {
		y = t.pickNum(y)
	}
	if x.k != kExpr || y.k != kExpr {
		fail("ordering %s and %s", x.describe(), y.describe())
	}
	if t.infer && x.t.Kind == "" && y.t.Kind == "" {
		unify(x.t, tLong(), true)
	}
	t.unifyPair(x, y)
	if !x.t.numeric() || !y.t.numeric() {
		fail("Cedar cannot order %s values", x.t)
	}
	pos := compareNumbers(x, y, op)
	negOp := map[string]string{"<": ">=", "<=": ">", ">": "<=", ">=": "<"}[op]
	neg := compareNumbers(x, y, negOp)
	return withNeeds(boolPair(whole(pos, false), whole(neg, false)), x, y)
}

func (t *translator) isKeyed(x *val, name string) *val {
	if _, ok := typeNames[name]; !ok {
		fail("type %s is not translated", name)
	}
	kind := t.pickValue(*x.dyn, "pickKind")
	kind.needsDoc = x.needsDoc
	g := and(kind.guards...)
	var pos, neg string
	switch name {
	case "int", "float", "number", "string", "bool", "list", "map":
		if name == "number" {
			pos = and(g, "("+kind.cedar+` == "int" || `+kind.cedar+` == "float")`)
			neg = and(g, "("+kind.cedar+` != "int" && `+kind.cedar+` != "float")`)
		} else {
			pos = and(g, kind.cedar+" == "+cedarString(name))
			neg = and(g, kind.cedar+" != "+cedarString(name))
		}
	case "timestamp", "duration":
		pos, neg = "false", g
	default:
		fail("type %s is not translated", name)
	}
	return withNeeds(boolPair(pos, neg), x)
}

func listPart(v *val) (LookupPart, bool) {
	if v.lookField != nil {
		return copyPart(*v.lookField), true
	}
	return fieldPart(v)
}

func (t *translator) inKeyed(x, y *val) *val {
	enc, ok := t.encOf(x)
	if !ok {
		fail("%s in a list", x.describe())
	}
	if y.listLit {
		elems := make([]string, len(y.listLits))
		for i, e := range y.listLits {
			elems[i] = cedarString(e)
		}
		set := "[" + strings.Join(elems, ", ") + "]"
		g := and(enc.guards...)
		pos := and(g, set+".contains("+enc.cedar+")")
		neg := and(g, "!"+set+".contains("+enc.cedar+")")
		return withNeeds(boolPair(pos, neg), x, y)
	}
	if p, ok := listPart(y); ok {
		vi := ValueInfo{Kind: "pickWithin", Parts: []LookupPart{copyPart(x.dyn.Map)}, Key: ptrPart(x.dyn.Key), Sub: append([]string{}, x.dyn.Sub...), HasDefault: x.dyn.HasDefault, Default: x.dyn.Default, List: ptrPart(p)}
		in := t.value(vi)
		in.computed = false
		if x.needsDoc || p.Doc == "resource" {
			in.needsDoc = true
		}
		g := and(in.guards...)
		return withNeeds(boolPair(and(g, in.cedar), and(g, "!"+in.cedar)), x, y)
	}
	fail("in needs a list or a map, got %s", y.describe())
	return nil
}

func pickKey(vi ValueInfo) string {
	var b strings.Builder
	if vi.Key != nil {
		p := vi.Key
		fmt.Fprintf(&b, "k:%q|%s|%s|%s|%s|%s|%s|%t|%q/", p.Lit, p.Param, p.Auth, p.Claim, p.Field, p.Doc, p.Lookup, p.After, p.Sub)
	}
	if vi.List != nil {
		p := vi.List
		fmt.Fprintf(&b, "l:%q|%s|%s|%s|%s|%s|%s|%t|%q/", p.Lit, p.Param, p.Auth, p.Claim, p.Field, p.Doc, p.Lookup, p.After, p.Sub)
	}
	fmt.Fprintf(&b, "s:%q|d:%t|%#v", vi.Sub, vi.HasDefault, vi.Default)
	return b.String()
}

// pickAt is the value of a map lookup, or the default, with the path of the
// value and whether the default stood in. false when Firestore would fail: a
// missing or non-map container, a key that isn't a text, a missing key
// without a default, or a nested field that isn't there.

func pickAt(vi ValueInfo, params map[string]any, op Op, looks lookedUp) (any, []string, bool, bool) {
	if len(vi.Parts) != 1 || vi.Key == nil {
		return nil, nil, false, false
	}
	key, ok := keyText(*vi.Key, params, op, looks)
	if !ok {
		return nil, nil, false, false
	}
	m, ok := mapAt(vi.Parts[0], params, op, looks)
	if !ok {
		return nil, nil, false, false
	}
	v, found := m[key]
	usedDefault := false
	if !found {
		if !vi.HasDefault {
			return nil, nil, false, false
		}
		v = vi.Default
		usedDefault = true
	}
	path := pickPath(vi.Parts[0], key, vi.Sub)
	for _, name := range vi.Sub {
		sub, isMap := v.(map[string]any)
		if !isMap {
			return nil, nil, false, false
		}
		v, found = sub[name]
		if !found {
			return nil, nil, false, false
		}
	}
	return v, path, usedDefault, true
}

func pickPath(p LookupPart, key string, sub []string) []string {
	var path []string
	if p.Field != "" {
		path = append(path, p.Field)
	}
	path = append(path, p.Sub...)
	path = append(path, key)
	path = append(path, sub...)
	return path
}

func typedPick(vi ValueInfo, params map[string]any, op Op, looks lookedUp) (any, bool) {
	v, path, usedDefault, ok := pickAt(vi, params, op, looks)
	if !ok {
		return nil, false
	}
	if usedDefault || vi.Parts[0].Claim != "" || vi.Parts[0].Auth == "token" || vi.Parts[0].Doc == "token" {
		return v, true
	}
	return withTypes(v, valuePath(path...), typesAt(vi.Parts[0], op, looks))
}

func keyText(p LookupPart, params map[string]any, op Op, looks lookedUp) (string, bool) {
	if p.Auth == "uid" {
		if op.UID == "" {
			return "", false
		}
		return op.UID, true
	}
	if p.Param != "" {
		s, ok := params[p.Param].(string)
		return s, ok
	}
	return part(p, params, op, looks)
}

func mapAt(p LookupPart, params map[string]any, op Op, looks lookedUp) (map[string]any, bool) {
	if p.Doc == "token" && p.Claim == "" && p.Field == "" && len(p.Sub) == 0 {
		if op.Token == nil {
			return nil, false
		}
		return op.Token, true
	}
	v, found, _ := valueAt(p, params, op, looks.docs)
	if !found {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

func valueOf(p LookupPart, params map[string]any, op Op, looks lookedUp) (any, bool) {
	if p.Auth == "uid" {
		if op.UID == "" {
			return nil, false
		}
		return op.UID, true
	}
	if p.Param != "" {
		v, ok := params[p.Param]
		return v, ok
	}
	if p.Lit != "" {
		return p.Lit, true
	}
	if typed, ok := typedAt(p, params, op, looks); ok {
		return typed, true
	}
	v, found, _ := valueAt(p, params, op, looks.docs)
	return v, found
}

func kindOf(v any) string {
	switch v.(type) {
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
	}
	n, ok := rules.NumberOf(v)
	if !ok {
		return ""
	}
	if _, isInt := n.(int64); isInt {
		return "int"
	}
	return "float"
}

func (vi *ValueInfo) computePick(params map[string]any, op Op, looks lookedUp) (any, bool) {
	switch vi.Kind {
	case "pick":
		v, ok := typedPick(*vi, params, op, looks)
		if !ok {
			return nil, false
		}
		return encode(v)
	case "pickKind":
		v, ok := typedPick(*vi, params, op, looks)
		if !ok {
			return nil, false
		}
		k := typeOf(v)
		if k == "" {
			k = kindOf(v)
		}
		return k, k != ""
	case "pickNum":
		v, ok := typedPick(*vi, params, op, looks)
		if !ok {
			return nil, false
		}
		return rules.NumberOf(v)
	case "pickMatch":
		v, ok := typedPick(*vi, params, op, looks)
		s, isText := v.(string)
		if !ok || !isText {
			return nil, false
		}
		re, err := compileWhole(vi.Pat)
		if err != nil {
			return nil, false
		}
		return re.MatchString(s), true
	case "pickIn", "pickWithin":
		v, ok := typedPick(*vi, params, op, looks)
		if !ok || vi.List == nil {
			return nil, false
		}
		list, found := valueOf(*vi.List, params, op, looks)
		if !found {
			return nil, false
		}
		if vi.Kind == "pickWithin" {
			if m, isMap := list.(map[string]any); isMap {
				name, isText := v.(string)
				if !isText {
					return nil, false
				}
				_, there := m[name]
				return there, true
			}
		}
		arr, isList := list.([]any)
		if !isList {
			return nil, false
		}
		want, ok := encode(v)
		if !ok {
			return nil, false
		}
		for _, e := range arr {
			got, ok := encode(e)
			if ok && got == want {
				return true, true
			}
		}
		return false, true
	case "enc":
		if len(vi.Parts) != 1 {
			return nil, false
		}
		v, ok := valueOf(vi.Parts[0], params, op, looks)
		if !ok {
			return nil, false
		}
		return encode(v)
	}
	return nil, false
}

func literalEncodings(vs []*val) ([]string, bool) {
	out := make([]string, len(vs))
	for i, v := range vs {
		enc, ok := encodeLit(v)
		if !ok {
			return nil, false
		}
		out[i] = enc
	}
	return out, true
}
