package firestore

import (
	"encoding/json"
	"strconv"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// GetSpec is a map.get() the enforcement point works out from the original
// document, claims or looked-up document. Recv is the map that is read.
// Path on Recv is plain field access: a missing or non-map step is an error.
// Each Op is one get(): a single name, or a list of names walked one at a
// time. A list of names uses the default when a name is missing or a step
// is not a map. A present leaf, including null, is kept.
type GetSpec struct {
	Recv GetRecv `json:"recv"`
	Ops  []GetOp `json:"ops"`
}

// GetRecv is the map a get() reads: the stored document, the proposed
// document, the caller's claims, a looked-up document, or a map inside one
// of those.
type GetRecv struct {
	Src   string   `json:"src"`
	Look  string   `json:"look,omitempty"`
	After bool     `json:"after,omitempty"`
	Path  []string `json:"path,omitempty"`
}

// GetOp is one get() on the map that the previous step gave.
type GetOp struct {
	Keys    []string `json:"keys"`
	List    bool     `json:"list,omitempty"`
	DefKind string   `json:"def"`
	Default any      `json:"default,omitempty"`
}

func getKey(g *GetSpec) string {
	if g == nil {
		return ""
	}
	b, _ := json.Marshal(g)
	return string(b)
}

func deref(e Expr, en *env) (Expr, *env) {
	for range 20 {
		id, ok := e.(*Ident)
		if !ok {
			return e, en
		}
		th, found := en.lookup(id.Name)
		if !found {
			return e, en
		}
		e, en = th.e, th.env
	}
	return e, en
}

func literalKeys(e Expr, en *env) (keys []string, list, ok bool) {
	e, en = deref(e, en)
	switch x := e.(type) {
	case *Lit:
		s, is := x.Value.(string)
		if !is {
			return nil, false, false
		}
		return []string{s}, false, true
	case *ListLit:
		if len(x.Elems) == 0 {
			return nil, true, false
		}
		out := make([]string, 0, len(x.Elems))
		for _, el := range x.Elems {
			el, _ = deref(el, en)
			lit, is := el.(*Lit)
			if !is {
				return nil, true, false
			}
			s, is := lit.Value.(string)
			if !is {
				return nil, true, false
			}
			out = append(out, s)
		}
		return out, true, true
	}
	return nil, false, false
}

type getDefault struct {
	kind string
	val  any
}

func literalDefault(e Expr, en *env) (getDefault, bool) {
	e, en = deref(e, en)
	switch x := e.(type) {
	case *Lit:
		switch v := x.Value.(type) {
		case nil:
			return getDefault{kind: "null"}, true
		case string, bool, int64:
			return getDefault{kind: "value", val: v}, true
		case float64:
			return getDefault{kind: "value", val: rules.Double(v)}, true
		}
	case *MapLit:
		if len(x.Keys) == 0 {
			return getDefault{kind: "empty"}, true
		}
		return getDefault{}, false
	case *ListLit:
		out := make([]any, 0, len(x.Elems))
		for _, el := range x.Elems {
			d, ok := literalDefault(el, en)
			if !ok || d.kind != "value" {
				return getDefault{}, false
			}
			out = append(out, d.val)
		}
		return getDefault{kind: "value", val: out}, true
	case *Unary:
		if x.Op == "-" {
			d, ok := literalDefault(x.X, en)
			if !ok || d.kind != "value" {
				return getDefault{}, false
			}
			switch n := d.val.(type) {
			case int64:
				return getDefault{kind: "value", val: -n}, true
			case rules.Double:
				return getDefault{kind: "value", val: -n}, true
			}
		}
	}
	return getDefault{}, false
}

// recvGuards are the guards that the map a get() reads is there. A nested
// field that is null or a map is dropped from the Cedar record, so its
// presence test is left out: the enforcement point reads the original data.
func recvGuards(v *val) []string {
	if v.presence != "" {
		return v.parentGuards
	}
	return v.guards
}

func recvFrom(v *val) (GetRecv, bool) {
	switch {
	case v == nil:
		return GetRecv{}, false
	case v.docRoot == "resource" && v.docField == nil && v.deep == nil && v.claim == "" && v.lookField == nil:
		return GetRecv{Src: "resource"}, true
	case v.docRoot == "next" && v.docField == nil && v.deep == nil && v.lookField == nil:
		return GetRecv{Src: "request"}, true
	case v.cedar == "principal.token":
		return GetRecv{Src: "token"}, true
	case v.docRoot == "lookup" && v.look != nil && v.lookField == nil && v.deep == nil:
		return GetRecv{Src: "lookup", Look: v.look.Name, After: v.look.After}, true
	case v.deep != nil && v.deep.Claim != "":
		return GetRecv{Src: "token", Path: append([]string{v.deep.Claim}, v.deep.Sub...)}, true
	case v.claim != "":
		return GetRecv{Src: "token", Path: []string{v.claim}}, true
	case v.lookField != nil:
		return GetRecv{Src: "lookup", Look: v.lookField.Lookup, After: v.lookField.After, Path: append([]string{v.lookField.Field}, v.lookField.Sub...)}, true
	case v.deep != nil && v.deep.Lookup != "":
		return GetRecv{Src: "lookup", Look: v.deep.Lookup, After: v.deep.After, Path: append([]string{v.deep.Field}, v.deep.Sub...)}, true
	case v.deep != nil && v.deep.Field != "":
		src := "resource"
		if v.deep.Doc == "request" {
			src = "request"
		}
		return GetRecv{Src: src, Path: append([]string{v.deep.Field}, v.deep.Sub...)}, true
	case v.docField != nil:
		src := "resource"
		if v.docField.Doc == "request" {
			src = "request"
		}
		return GetRecv{Src: src, Path: []string{v.docField.Field}}, true
	}
	return GetRecv{}, false
}

func needsNewGet(recv *val, keys []string, list bool, def getDefault) bool {
	if recv.k == kGetVal || list || def.kind == "null" || def.kind == "empty" {
		return true
	}
	return false
}

// mapGet translates map.get(key, default) and map.get([keys...], default).
func (t *translator) mapGet(recv *val, c *Call, en *env) *val {
	if len(c.Args) != 2 {
		fail("map.get() takes a key and a default")
	}
	keys, list, ok := literalKeys(c.Args[0], en)
	if !ok {
		fail("map.get() with a computed key")
	}
	def, ok := literalDefault(c.Args[1], en)
	if !ok {
		fail("get() default is not translated")
	}
	if !needsNewGet(recv, keys, list, def) && recv.k == kExpr && len(keys) == 1 {
		return t.simpleGet(recv, keys[0], c.Args[1], en)
	}
	op := GetOp{Keys: keys, List: list, DefKind: def.kind, Default: def.val}
	var spec GetSpec
	guards := append([]string{}, recvGuards(recv)...)
	needs := recv.needsDoc
	switch recv.k {
	case kGetVal:
		if recv.get == nil {
			fail("get() of %s", recv.describe())
		}
		spec = cloneGet(recv.get)
		spec.Ops = append(spec.Ops, op)
	case kExpr:
		r, ok := recvFrom(recv)
		if !ok {
			fail("get() of %s", recv.describe())
		}
		spec = GetSpec{Recv: r, Ops: []GetOp{op}}
		if r.Src == "resource" {
			needs = true
		}
		if r.Src == "lookup" && recv.look != nil && !recv.look.After {
			guards = appendGuards(guards, t.exists(recv.look))
		}
		if r.Src == "token" {
			guards = appendGuards(guards, "principal is User")
		}
	default:
		fail("get() of %s", recv.describe())
	}
	v := &val{k: kGetVal, get: &spec, guards: guards, needsDoc: needs, t: &Type{}}
	if def.kind == "value" {
		v.t = typeOfDefault(def.val)
	}
	return v
}

func cloneGet(g *GetSpec) GetSpec {
	out := GetSpec{Recv: g.Recv, Ops: append([]GetOp{}, g.Ops...)}
	out.Recv.Path = append([]string{}, g.Recv.Path...)
	for i := range out.Ops {
		out.Ops[i].Keys = append([]string{}, g.Ops[i].Keys...)
	}
	return out
}

func typeOfDefault(v any) *Type {
	switch v.(type) {
	case string:
		return tString()
	case bool:
		return tBool()
	case int64, float64, rules.Double:
		return tNumber()
	case []any:
		elem := &Type{}
		for _, e := range v.([]any) {
			et := typeOfDefault(e)
			if elem.Kind == "" {
				elem = et
			}
		}
		return tSet(elem)
	}
	return &Type{}
}

// simpleGet is the existing translation of get('name', default) with a
// text, number, boolean or list default.
func (t *translator) simpleGet(recv *val, key string, defExpr Expr, en *env) *val {
	f := t.member(recv, key)
	d := t.val(defExpr, en)
	if d.k != kExpr {
		fail("get() default is %s", d.describe())
	}
	if !unify(f.t, d.t, t.infer) {
		fail("get() default is %s, field is %s", d.t, f.t)
	}
	there := has(recv.cedar, key)
	v := expr("(if "+there+" then "+f.cedar+" else "+d.cedar+")", f.t, recv.guards, d.guards)
	if recv.docRoot == "lookup" && recv.look != nil && !recv.look.After {
		v.guards = appendGuards(v.guards, t.exists(recv.look))
	}
	if isClaim(f) {
		v.guards = appendGuards(v.guards, "("+there+" || !("+t.hasClaim(f)+"))")
	}
	if f.t.numeric() {
		v.form = either(there, f, d)
		if f.docField != nil && f.deep == nil {
			v.guards = appendGuards(appendGuards(v.guards, f.parentGuards...), "(!"+f.presence+" || "+there+")")
		}
		if of, or := stepsOf(f), stepsOf(d); len(of) == 1 && or != nil {
			v.calc = []CalcStep{{Op: "value", Part: of[0].Part, Default: or}}
		}
	}
	return v
}

func (t *translator) getComputed(kind string, g *GetSpec, guards []string, extra ValueInfo) *val {
	vi := extra
	vi.Kind = kind
	vi.Get = g
	v := t.value(vi)
	v.guards = appendGuards(v.guards, guards...)
	v.computed = false
	return v
}

func (t *translator) getJSON(v *val) *val {
	return t.getComputed("getjson", v.get, v.guards, ValueInfo{})
}

func (t *translator) getType(v *val) *val {
	return t.getComputed("gettype", v.get, v.guards, ValueInfo{})
}

func (t *translator) getNum(v *val) *val {
	n := t.getComputed("getnum", v.get, v.guards, ValueInfo{})
	n.needsDoc = v.needsDoc
	n.get = v.get
	n.calc = []CalcStep{{Op: "getnum", Get: v.get}}
	return n
}

func (t *translator) getBool(v *val) *val {
	b := t.getComputed("getbool", v.get, v.guards, ValueInfo{})
	b.neg = ""
	there := and(b.guards...)
	return withNeeds(boolPair(and(there, b.cedar), and(there, "!"+b.cedar)), v)
}

func (t *translator) getList(v *val) *val {
	want := "string"
	if v.t != nil && v.t.Kind == "Set" && v.t.Elem != nil {
		switch {
		case v.t.Elem.numeric():
			want = "number"
		case v.t.Elem.Kind == "Bool":
			want = "bool"
		}
	}
	if t.infer && (v.t == nil || v.t.Kind == "") {
		// The first use of the list fixes its element type later.
	}
	ls := t.getComputed("getlist", v.get, v.guards, ValueInfo{Want: want})
	ls.needsDoc = v.needsDoc
	return ls
}

func (t *translator) isGet(x *val, name string) *val {
	switch name {
	case "null", "string", "int", "float", "number", "bool", "list", "map", "timestamp", "duration", "path":
	default:
		fail("type %s is not translated", name)
	}
	tv := t.getType(x)
	g := and(append(append([]string{}, x.guards...), tv.guards...)...)
	var pos string
	switch name {
	case "number":
		pos = and(g, "("+tv.cedar+` == "int" || `+tv.cedar+` == "float")`)
	case "timestamp", "duration", "path":
		pos = "false"
		g = and(x.guards...)
	default:
		pos = and(g, tv.cedar+" == "+cedarString(name))
	}
	neg := and(g, "!"+paren(pos))
	if name == "timestamp" || name == "duration" || name == "path" {
		neg = g
	}
	return withNeeds(boolPair(pos, neg), x)
}

func (t *translator) jsonText(v *val) (*val, bool) {
	switch {
	case v.k == kGetVal:
		return t.getJSON(v), true
	case v.k == kNull:
		return expr(`"null"`, tString()), true
	case v.k != kExpr:
		return nil, false
	case v.str != nil:
		s, ok := encode(*v.str)
		if !ok {
			return nil, false
		}
		return expr(cedarString(s), tString()), true
	case v.num != nil:
		s, ok := encode(v.num)
		if !ok {
			return nil, false
		}
		return expr(cedarString(s), tString()), true
	case v.t != nil && v.t.Kind == "Bool" && (v.cedar == "true" || v.cedar == "false"):
		s, _ := encode(v.cedar == "true")
		return expr(cedarString(s), tString()), true
	}
	if p, ok := partOf(v); ok {
		return t.value(ValueInfo{Kind: "json", Parts: []LookupPart{p}}), true
	}
	return nil, false
}

func partOf(v *val) (LookupPart, bool) {
	if v == nil || v.k != kExpr || v.computed {
		return LookupPart{}, false
	}
	switch {
	case v.deep != nil:
		p := *v.deep
		p.Sub = append([]string{}, p.Sub...)
		return p, true
	case v.docField != nil:
		return *v.docField, true
	case v.claim != "":
		return LookupPart{Claim: v.claim}, true
	case v.lookField != nil:
		p := *v.lookField
		p.Sub = append([]string{}, v.lookField.Sub...)
		return p, true
	case v.authUID:
		return LookupPart{Auth: "uid"}, true
	case v.param != "":
		return LookupPart{Param: v.param}, true
	}
	return LookupPart{}, false
}

func (t *translator) compareGet(x, y *val, op string) *val {
	if x.k == kNull {
		x, y = y, x
	}
	xj, ok1 := t.jsonText(x)
	yj, ok2 := t.jsonText(y)
	if !ok1 || !ok2 {
		fail("comparing %s with %s", x.describe(), y.describe())
	}
	g := and(append(append(append([]string{}, recvGuards(x)...), recvGuards(y)...), xj.guards...)...)
	g = and(g, and(yj.guards...))
	eq := and(g, xj.cedar+" == "+yj.cedar)
	ne := and(g, xj.cedar+" != "+yj.cedar)
	if op == "==" {
		return withNeeds(boolPair(eq, ne), x, y)
	}
	return withNeeds(boolPair(ne, eq), x, y)
}

func (t *translator) inGet(x, y *val) *val {
	if y.k == kGetVal {
		y = t.getList(y)
	}
	if x.k == kGetVal {
		vi := ValueInfo{Get: x.get}
		switch {
		case y.k == kExpr && y.str == nil:
			if lits, ok := listLits(y); ok {
				if lits == nil {
					lits = []string{}
				}
				vi.HayLits = lits
			} else if p, ok := partOf(y); ok {
				vi.Hay = &p
			} else {
				fail("%s in %s", x.describe(), y.describe())
			}
		default:
			lits, ok := listLits(y)
			if !ok {
				fail("%s in %s", x.describe(), y.describe())
			}
			if lits == nil {
				lits = []string{}
			}
			vi.HayLits = lits
		}
		b := t.getComputed("getin", x.get, appendGuards(recvGuards(x), recvGuards(y)...), vi)
		g := and(b.guards...)
		return withNeeds(boolPair(and(g, b.cedar), and(g, "!"+b.cedar)), x, y)
	}
	plain("in", x, y)
	if y.k != kExpr {
		fail("in %s", y.describe())
	}
	if x.k != kExpr {
		fail("%s in a list", x.describe())
	}
	if !unify(y.t, tSet(nil), t.infer) {
		fail("in needs a list, got %s", y.t)
	}
	v := expr(y.cedar+".contains("+x.cedar+")", tBool(), x.guards, y.guards)
	if x.t != nil && x.t.numeric() {
		f := formOf(x)
		v = expr(y.cedar+".contains("+f.parts+")", tBool(), f.guards, y.guards)
	}
	return v
}

func listLits(v *val) ([]string, bool) {
	if v == nil || v.k != kExpr {
		return nil, false
	}
	if v.listEnc != nil {
		return v.listEnc, true
	}
	// Literal lists are Cedar sets of literals: ["a", "b"] or number parts.
	s := v.cedar
	if len(s) < 2 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, false
	}
	inner := s[1 : len(s)-1]
	if inner == "" {
		return []string{}, true
	}
	// Fall back: only accept when every element is a quoted string or a
	// number form we can encode from the original default type. The
	// translator still has the Cedar text; decode quoted strings.
	var out []string
	i := 0
	for i < len(inner) {
		for i < len(inner) && (inner[i] == ' ' || inner[i] == ',') {
			i++
		}
		if i >= len(inner) {
			break
		}
		if inner[i] == '"' {
			j := i + 1
			for j < len(inner) {
				if inner[j] == '\\' {
					j += 2
					continue
				}
				if inner[j] == '"' {
					break
				}
				j++
			}
			if j >= len(inner) {
				return nil, false
			}
			q, err := strconv.Unquote(inner[i : j+1])
			if err != nil {
				return nil, false
			}
			enc, ok := encode(q)
			if !ok {
				return nil, false
			}
			out = append(out, enc)
			i = j + 1
			continue
		}
		return nil, false
	}
	return out, true
}

func (t *translator) hasGet(recv *val, name string, arg *val) *val {
	lits, ok := listLits(arg)
	if !ok {
		fail("%s of a list that is not a literal", name)
	}
	if lits == nil {
		lits = []string{}
	}
	b := t.getComputed("gethas", recv.get, appendGuards(recv.guards, arg.guards...), ValueInfo{HasOp: name, HasLits: lits})
	g := and(b.guards...)
	return withNeeds(boolPair(and(g, b.cedar), and(g, "!"+b.cedar)), recv, arg)
}

// computeGet works out a get() value. An error, such as a missing receiver
// or get() of a present non-map, leaves the value out.
func (vi *ValueInfo) computeGet(params map[string]any, op Op, looks map[string]map[string]any) (any, bool) {
	if vi.Get == nil {
		return nil, false
	}
	got, ok := evalGet(*vi.Get, op, looks)
	if !ok {
		return nil, false
	}
	switch vi.Kind {
	case "getjson":
		return encode(got)
	case "gettype":
		n := getTypeName(got)
		if n == "" {
			return nil, false
		}
		return n, true
	case "getstr":
		s, is := got.(string)
		return s, is
	case "getnum":
		return rules.NumberOf(got)
	case "getbool":
		b, is := got.(bool)
		return b, is
	case "getlist":
		list, is := got.([]any)
		if !is {
			return nil, false
		}
		return shapeGetList(list, vi.Want)
	case "getin":
		enc, ok := encode(got)
		if !ok {
			return false, true
		}
		hay, ok := haystack(vi, params, op, looks)
		if !ok {
			return nil, false
		}
		for _, e := range hay {
			if e == enc {
				return true, true
			}
		}
		return false, true
	case "gethas":
		list, is := got.([]any)
		if !is {
			return nil, false
		}
		return hasList(list, vi.HasOp, vi.HasLits)
	}
	return nil, false
}

func haystack(vi *ValueInfo, params map[string]any, op Op, looks map[string]map[string]any) ([]string, bool) {
	if vi.Hay == nil {
		if vi.HayLits == nil {
			return []string{}, true
		}
		return vi.HayLits, true
	}
	v, ok := present(*vi.Hay, params, op, looks)
	if !ok {
		return nil, false
	}
	list, is := v.([]any)
	if !is {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		enc, ok := encode(e)
		if !ok {
			return nil, false
		}
		out = append(out, enc)
	}
	return out, true
}

func hasList(list []any, op string, want []string) (bool, bool) {
	have := make([]string, 0, len(list))
	for _, e := range list {
		enc, ok := encode(e)
		if !ok {
			return false, false
		}
		have = append(have, enc)
	}
	switch op {
	case "hasAny":
		for _, w := range want {
			for _, h := range have {
				if h == w {
					return true, true
				}
			}
		}
		return false, true
	case "hasAll":
		for _, w := range want {
			found := false
			for _, h := range have {
				if h == w {
					found = true
					break
				}
			}
			if !found {
				return false, true
			}
		}
		return true, true
	case "hasOnly":
		for _, h := range have {
			found := false
			for _, w := range want {
				if h == w {
					found = true
					break
				}
			}
			if !found {
				return false, true
			}
		}
		return true, true
	}
	return false, false
}

func shapeGetList(list []any, want string) (any, bool) {
	out := make([]any, 0, len(list))
	for _, e := range list {
		switch want {
		case "number":
			n, ok := rules.NumberOf(e)
			if !ok {
				return nil, false
			}
			out = append(out, n)
		case "bool":
			b, ok := e.(bool)
			if !ok {
				return nil, false
			}
			out = append(out, b)
		default:
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
	}
	return out, true
}

func getTypeName(v any) string {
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
	if _, d := n.(rules.Double); d {
		return "float"
	}
	return "int"
}

func evalGet(spec GetSpec, op Op, looks map[string]map[string]any) (any, bool) {
	cur, ok := loadRecv(spec.Recv, op, looks)
	if !ok {
		return nil, false
	}
	for _, step := range spec.Ops {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return nil, false
		}
		if step.List {
			v, found := walkKeys(m, step.Keys)
			if !found {
				cur, ok = defaultValue(step)
				if !ok {
					return nil, false
				}
				continue
			}
			cur = v
			continue
		}
		if len(step.Keys) != 1 {
			return nil, false
		}
		v, found := m[step.Keys[0]]
		if !found {
			cur, ok = defaultValue(step)
			if !ok {
				return nil, false
			}
			continue
		}
		cur = v
	}
	return cur, true
}

func defaultValue(step GetOp) (any, bool) {
	switch step.DefKind {
	case "null":
		return nil, true
	case "empty":
		return map[string]any{}, true
	case "value":
		return reviveDefault(step.Default), true
	}
	return nil, false
}

func reviveDefault(v any) any {
	switch x := v.(type) {
	case float64:
		n, ok := rules.NumberOf(x)
		if ok {
			return n
		}
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = reviveDefault(e)
		}
		return out
	case json.Number:
		n, ok := rules.NumberOf(x)
		if ok {
			return n
		}
	case map[string]any:
		if s, ok := x[rules.DoubleAttr].(string); ok && len(x) == 1 {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return rules.Double(f)
			}
		}
	}
	return v
}

func loadRecv(r GetRecv, op Op, looks map[string]map[string]any) (any, bool) {
	var root any
	switch r.Src {
	case "resource":
		if op.Old == nil {
			return nil, false
		}
		root = op.Old
	case "request":
		if op.Next == nil {
			return nil, false
		}
		root = op.Next
	case "token":
		if op.UID == "" {
			return nil, false
		}
		if op.Token == nil {
			root = map[string]any{}
		} else {
			root = op.Token
		}
	case "lookup":
		doc := looks[r.Look]
		if doc == nil {
			return nil, false
		}
		root = doc
	default:
		return nil, false
	}
	cur := root
	for _, k := range r.Path {
		m, isMap := cur.(map[string]any)
		if !isMap {
			return nil, false
		}
		v, found := m[k]
		if !found {
			return nil, false
		}
		cur = v
	}
	if _, isMap := cur.(map[string]any); !isMap {
		return nil, false
	}
	return cur, true
}

// walkKeys follows names through maps only. A list is not indexed, even
// when a name looks like a number. A missing name or a non-map step is
// not found, so the default applies.
func walkKeys(m map[string]any, keys []string) (any, bool) {
	var cur any = m
	for i, k := range keys {
		mm, isMap := cur.(map[string]any)
		if !isMap {
			return nil, false
		}
		v, found := mm[k]
		if !found {
			return nil, false
		}
		if i == len(keys)-1 {
			return v, true
		}
		cur = v
	}
	return nil, false
}
