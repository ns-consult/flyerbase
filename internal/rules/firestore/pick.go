package firestore

import (
	"math"
	"slices"
	"strconv"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// A kPick is `c ? a : b` where a and b are values. Cedar has no such
// operator, so each use expands to the side that c picks. An error in c,
// or in the picked side, is a no for ==, != and !, as in Firestore.

func errVal() *val { return &val{k: kError} }

func failClosed() *val { return boolPair("false", "false") }

func isPick(v *val) bool { return v != nil && (v.k == kPick || v.k == kError) }

func (t *translator) pickOf(c, nc string, tv, fv *val) *val {
	return &val{k: kPick, pickIf: c, pickElse: nc, pickT: tv, pickF: fv}
}

func markNeedsDoc(v *val, needs bool) {
	if v == nil || !needs {
		return
	}
	v.needsDoc = true
	if v.k == kPick {
		markNeedsDoc(v.pickT, true)
		markNeedsDoc(v.pickF, true)
	}
}

// mapPick applies fn to the value a pick chooses, and keeps a pick of the
// results. A branch that Firestore cannot read becomes an error value.
func (t *translator) mapPick(x *val, fn func(*val) *val) *val {
	if x.k == kError {
		return x
	}
	if x.k != kPick {
		t.pickDepth++
		saved := t.intoDoc
		t.intoDoc = false
		defer func() {
			t.pickDepth--
			t.intoDoc = saved
		}()
		r := fn(x)
		markNeedsDoc(r, x.needsDoc || t.intoDoc)
		return r
	}
	return t.pickOf(x.pickIf, x.pickElse, t.mapPick(x.pickT, fn), t.mapPick(x.pickF, fn))
}

// asBoolPick uses a pick where a yes-or-no is needed. Only the picked
// side counts, and an undecidable condition is a no even under !.
func (t *translator) asBoolPick(p *val, use func(*val) *val) *val {
	if p.k == kError {
		return failClosed()
	}
	if p.k != kPick {
		t.pickDepth++
		defer func() { t.pickDepth-- }()
		return withNeeds(use(p), p)
	}
	a := t.asBoolPick(p.pickT, use)
	b := t.asBoolPick(p.pickF, use)
	pos := or(paren(and(p.pickIf, whole(a, false))), paren(and(p.pickElse, whole(b, false))))
	neg := or(paren(and(p.pickIf, whole(a, true))), paren(and(p.pickElse, whole(b, true))))
	return boolPair(pos, neg)
}

func (t *translator) pickAsBool(v *val) *val {
	return t.asBoolPick(v, func(x *val) *val {
		if x.k == kError {
			return failClosed()
		}
		if x.k == kGetVal {
			return t.askBool("flag", x)
		}
		if x.k != kExpr || !unify(x.t, tBool(), t.infer) {
			fail("not a boolean: %s", x.describe())
		}
		return x
	})
}

func boolLit(v *val) (b bool, ok bool) {
	if v == nil || v.k != kExpr || v.t == nil || v.t.Kind != "Bool" || v.neg != "" || len(v.guards) > 0 {
		return false, false
	}
	switch v.cedar {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

func isBoolVal(v *val) bool {
	return v != nil && v.k == kExpr && v.t != nil && v.t.Kind == "Bool"
}

// isAnswer tells whether v is what a comparison or the like comes to. It is a yes or
// a no, never null, and nothing at all if a value that it needs is missing.
func (t *translator) isAnswer(v *val) bool {
	if _, lit := boolLit(v); lit {
		return false
	}
	return isBoolVal(v) && t.operandOf(v) == nil
}

// decided is a yes if v comes to a yes or a no.
func decided(v *val) string { return paren(paren(whole(v, false)) + " || " + paren(whole(v, true))) }

func (t *translator) compareBools(x, y *val, op string) *val {
	if b, ok := boolLit(y); ok {
		return t.boolEquals(x, b, op)
	}
	if b, ok := boolLit(x); ok {
		return t.boolEquals(y, b, op)
	}
	bothT := and(whole(x, false), whole(y, false))
	bothF := and(whole(x, true), whole(y, true))
	diff := or(paren(and(whole(x, false), whole(y, true))), paren(and(whole(x, true), whole(y, false))))
	same := or(paren(bothT), paren(bothF))
	if op == "==" {
		return boolPair(same, diff)
	}
	return boolPair(diff, same)
}

func (t *translator) boolEquals(x *val, wantTrue bool, op string) *val {
	pos, neg := whole(x, false), whole(x, true)
	if !wantTrue {
		pos, neg = neg, pos
	}
	if op == "!=" {
		pos, neg = neg, pos
	}
	return boolPair(pos, neg)
}

func knownKind(v *val) string {
	if v == nil || v.t == nil {
		return ""
	}
	return v.t.Kind
}

func kindsClash(x, y *val) bool {
	a, b := knownKind(x), knownKind(y)
	if a == "" || b == "" {
		return false
	}
	if x.t.numeric() && y.t.numeric() {
		return false
	}
	return a != b
}

func readable(vs ...*val) string {
	var gs []string
	for _, v := range vs {
		if v == nil {
			continue
		}
		if v.k == kError {
			gs = appendGuards(gs, "false")
			continue
		}
		// A yes-or-no that can fail (a comparison, &&, ||, or !) keeps its
		// error in cedar and neg, not in guards. It has a value only when
		// one of those forms holds.
		if v.neg != "" && v.t != nil && v.t.Kind == "Bool" {
			gs = appendGuards(gs, or(whole(v, false), whole(v, true)))
			continue
		}
		gs = appendGuards(gs, v.guards...)
	}
	return and(gs...)
}

// mixedEq is Firestore's == and != for values of different kinds: equal
// is a no, unequal is a yes, and a missing side is a no for both.
func mixedEq(x, y *val, op string) *val {
	g := readable(x, y)
	if op == "==" {
		return boolPair("false", g)
	}
	return boolPair(g, "false")
}

func emptyList(v *val) bool {
	return v != nil && (v.empty || (v.k == kExpr && v.cedar == "[]"))
}

func encodedLit(v *val) (string, bool) {
	if emptyList(v) {
		return "l:[]", true
	}
	if v == nil || v.k != kExpr {
		return "", false
	}
	if v.str != nil {
		return "s:" + *v.str, true
	}
	if b, ok := boolLit(v); ok {
		return "b:" + strconv.FormatBool(b), true
	}
	switch n := v.num.(type) {
	case int64:
		return "n:" + strconv.FormatInt(n, 10), true
	case rules.Double:
		f := float64(n)
		if math.IsNaN(f) {
			return "", false
		}
		if f == math.Trunc(f) && f >= math.MinInt64 && f < 1<<63 {
			return "n:" + strconv.FormatInt(int64(f), 10), true
		}
		return "n:" + strconv.FormatFloat(f, 'g', -1, 64), true
	}
	return "", false
}

func (t *translator) encodedOf(v *val) (*val, bool) {
	if j, ok := t.jsonOf(v); ok {
		return j, true
	}
	s, ok := encodedLit(v)
	if !ok {
		return nil, false
	}
	return expr(cedarString(s), tString()), true
}

// compareEncoded compares two values by the enforcement point's encoding,
// so a field of any type can meet a picked string, number or list.
func (t *translator) compareEncoded(x, y *val, op string) *val {
	ex, ok1 := t.encodedOf(x)
	ey, ok2 := t.encodedOf(y)
	if !ok1 || !ok2 {
		return nil
	}
	g := and(append(append([]string{}, ex.guards...), ey.guards...)...)
	eq, ne := and(g, ex.cedar+" == "+ey.cedar), and(g, ex.cedar+" != "+ey.cedar)
	if op == "==" {
		return boolPair(eq, ne)
	}
	return boolPair(ne, eq)
}

func (t *translator) asList(v *val) bool {
	if emptyList(v) {
		return true
	}
	if v == nil || v.k != kExpr {
		return false
	}
	return unify(v.t, tSet(nil), t.infer)
}

func (t *translator) emptyCmp(list, empty *val, op string) *val {
	if emptyList(list) {
		if op == "==" {
			return expr("true", tBool())
		}
		return expr("false", tBool())
	}
	if !t.asList(list) {
		if t.pickDepth > 0 {
			return mixedEq(list, empty, op)
		}
		fail("comparing %s with %s", list.describe(), empty.describe())
	}
	emptyish := list.cedar + ".isEmpty()"
	switch op {
	case "==":
		return expr(emptyish, tBool(), list.guards)
	case "!=":
		return boolPair(and(append(append([]string{}, list.guards...), "!"+emptyish)...), and(append(append([]string{}, list.guards...), emptyish)...))
	}
	fail("ordering a list")
	return nil
}

func (t *translator) comparePick(x, y *val, op string) *val {
	if x.k == kError || y.k == kError {
		return failClosed()
	}
	if x.k == kPick {
		return t.asBoolPick(x, func(a *val) *val { return t.compare(a, y, op) })
	}
	if y.k == kPick {
		return t.asBoolPick(y, func(b *val) *val { return t.compare(x, b, op) })
	}
	if x.k == kLiteral || y.k == kLiteral {
		return t.compareValue(x, y, op)
	}
	if op == "==" || op == "!=" {
		if t.pickDepth > 0 {
			if ox, oy := t.operandOf(x), t.operandOf(y); ox != nil && oy != nil {
				return t.equal(ox, oy, op, nil)
			}
			if v := t.compareEncoded(x, y, op); v != nil {
				return v
			}
		}
		if emptyList(x) || emptyList(y) {
			list, empty := x, y
			if emptyList(x) {
				list, empty = y, x
			}
			if emptyList(list) {
				if op == "==" {
					return expr("true", tBool())
				}
				return expr("false", tBool())
			}
			if t.asList(list) {
				return t.emptyCmp(list, empty, op)
			}
			if t.pickDepth > 0 {
				return mixedEq(list, empty, op)
			}
		}
		if isBoolVal(x) && isBoolVal(y) && (t.pickDepth > 0 || x.neg != "" || y.neg != "") {
			return t.compareBools(x, y, op)
		}
		if y.k == kNull && t.isAnswer(x) || x.k == kNull && t.isAnswer(y) {
			if x.k == kNull {
				x = y
			}
			return boolPair("false", decided(x)).negatedIf(op == "!=")
		}
		if t.pickDepth > 0 && x.k == kExpr && y.k == kExpr && kindsClash(x, y) {
			return mixedEq(x, y, op)
		}
	}
	return t.compareValue(x, y, op)
}

func orderable(v *val) bool {
	if v == nil || v.k != kExpr || v.t == nil {
		return true
	}
	k := v.t.Kind
	return k == "" || v.t.numeric() || k == "Long" || k == "datetime" || k == "duration"
}

func (t *translator) orderPick(x, y *val, op string) *val {
	if x.k == kError || y.k == kError {
		return failClosed()
	}
	if x.k == kPick {
		return t.asBoolPick(x, func(a *val) *val { return t.order(a, y, op) })
	}
	if y.k == kPick {
		return t.asBoolPick(y, func(b *val) *val { return t.order(x, b, op) })
	}
	if t.pickDepth > 0 && x.k == kExpr && y.k == kExpr && kindsClash(x, y) {
		return failClosed()
	}
	if t.pickDepth > 0 && (!orderable(x) || !orderable(y)) {
		fail("Cedar cannot order %s and %s", x.describe(), y.describe())
	}
	return t.orderValue(x, y, op)
}

func (t *translator) inPick(x, y *val) *val {
	if x.k == kError || y.k == kError || y.k == kNull {
		return failClosed()
	}
	if y.k == kChoice {
		return t.choiceBool(y, func(b *val) *val { return t.in(x, b) })
	}
	if x.k == kChoice {
		return t.choiceBool(x, func(a *val) *val { return t.in(a, y) })
	}
	if y.k == kPick {
		return t.asBoolPick(y, func(b *val) *val { return t.in(x, b) })
	}
	if x.k == kPick {
		return t.asBoolPick(x, func(a *val) *val { return t.in(a, y) })
	}
	if emptyList(y) {
		return boolPair("false", readable(x, y))
	}
	if t.pickDepth > 0 && !t.anyList("in", x, y) && y.k == kExpr && y.t != nil && y.t.Kind != "" && y.t.Kind != "Set" && y.t.Kind != "Record" && y.keys == "" {
		return failClosed()
	}
	if o := y.operand; o != nil && o.Kind == "list" && o.fixed() && t.isAnswer(x) {
		// Only a true or a false in the list counts.
		has := func(b bool) bool {
			return slices.ContainsFunc(o.Items, func(e Operand) bool { return e.Kind == "bool" && e.Bool == b })
		}
		among := func(yes, no bool) string {
			out := "false"
			if yes {
				out = paren(whole(x, false))
			}
			if no {
				out = or(out, paren(whole(x, true)))
			}
			return paren(out)
		}
		return boolPair(among(has(true), has(false)), among(!has(true), !has(false)))
	}
	if asked(x) || asked(y) {
		return t.inValue(x, y)
	}
	if y.k != kExpr {
		if t.pickDepth > 0 {
			return failClosed()
		}
		fail("in %s", y.describe())
	}
	return t.inValue(x, y)
}

// choiceBool uses `c ? value : null` where a yes-or-no is needed. The null
// side is a no, even under !.
func (t *translator) choiceBool(y *val, use func(*val) *val) *val {
	rv := withNeeds(use(y.choice), y.choice)
	pos := and(y.pick, whole(rv, false))
	neg := and(y.pick, whole(rv, true))
	return boolPair(pos, neg)
}

func bothText(x, y *val) bool {
	return x != nil && y != nil && x.k == kExpr && y.k == kExpr &&
		((x.t != nil && x.t.Kind == "String") || x.str != nil) &&
		((y.t != nil && y.t.Kind == "String") || y.str != nil)
}

func (t *translator) arithPick(x, y *val, op string) *val {
	if isPick(x) || isPick(y) {
		if x.k == kPick {
			return t.mapPick(x, func(a *val) *val { return t.arith(a, y, op) })
		}
		if y.k == kPick {
			return t.mapPick(y, func(b *val) *val { return t.arith(x, b, op) })
		}
		return errVal()
	}
	if t.pickDepth > 0 && op == "+" && bothText(x, y) {
		fail("Cedar has no string concatenation")
	}
	if t.pickDepth > 0 && (x.k != kExpr || y.k != kExpr || (x.t != nil && x.t.Kind != "" && !x.t.numeric() && x.t.Kind != "datetime" && x.t.Kind != "duration") ||
		(y.t != nil && y.t.Kind != "" && !y.t.numeric() && y.t.Kind != "datetime" && y.t.Kind != "duration")) {
		return errVal()
	}
	return t.arithValue(x, y, op)
}

func (t *translator) hasPick(recv *val, name string, arg *val) *val {
	if recv.k == kError || arg.k == kError || recv.k == kNull || arg.k == kNull {
		return failClosed()
	}
	if recv.k == kChoice {
		return t.choiceBool(recv, func(r *val) *val { return t.hasPick(r, name, arg) })
	}
	if arg.k == kChoice {
		return t.choiceBool(arg, func(a *val) *val { return t.hasPick(recv, name, a) })
	}
	if recv.k == kPick {
		return t.asBoolPick(recv, func(r *val) *val { return t.hasPick(r, name, arg) })
	}
	if arg.k == kPick {
		return t.asBoolPick(arg, func(a *val) *val { return t.hasPick(recv, name, a) })
	}
	if setOfList(recv, arg) {
		return failClosed()
	}
	if gets(recv, arg) {
		return t.askBool(name, recv, arg)
	}
	if asked(recv) || asked(arg) {
		if v := t.attempt(func() *val { return t.askList(name, recv, arg) }); v != nil {
			return v
		}
		if emptyList(recv) || emptyList(arg) {
			return t.hasEmpty(recv, name, arg)
		}
		fail("%s with %s and %s", name, recv.describe(), arg.describe())
	}
	if recv.k != kExpr || arg.k != kExpr {
		if t.pickDepth > 0 {
			return failClosed()
		}
		fail("%s needs a list", name)
	}
	if !unify(recv.t, tSet(nil), t.infer) || !unify(arg.t, tSet(nil), t.infer) {
		if t.pickDepth > 0 {
			return failClosed()
		}
		fail("%s on %s", name, recv.t)
	}
	if !unify(recv.t.Elem, arg.t.Elem, t.infer) && !unify(arg.t.Elem, recv.t.Elem, t.infer) {
		if t.pickDepth > 0 {
			return failClosed()
		}
		fail("%s mixes %s and %s", name, recv.t.Elem, arg.t.Elem)
	}
	switch name {
	case "hasAny":
		return expr(recv.cedar+".containsAny("+arg.cedar+")", tBool(), recv.guards, arg.guards)
	case "hasAll":
		return expr(recv.cedar+".containsAll("+arg.cedar+")", tBool(), recv.guards, arg.guards)
	}
	return expr(arg.cedar+".containsAll("+recv.cedar+")", tBool(), recv.guards, arg.guards)
}

func (t *translator) hasEmpty(recv *val, name string, arg *val) *val {
	if !t.asList(recv) || !t.asList(arg) {
		if t.pickDepth > 0 {
			return failClosed()
		}
		fail("%s needs a list", name)
	}
	g := readable(recv, arg)
	switch name {
	case "hasAny":
		return boolPair("false", g)
	case "hasAll":
		if emptyList(arg) {
			return boolPair(g, "false")
		}
		if emptyList(recv) {
			if arg.k == kExpr && arg.cedar != "" {
				return boolPair(and(g, arg.cedar+".isEmpty()"), and(g, "!"+arg.cedar+".isEmpty()"))
			}
			return boolPair("false", g)
		}
	case "hasOnly":
		if emptyList(recv) {
			return boolPair(g, "false")
		}
		if emptyList(arg) {
			if recv.k == kExpr && recv.cedar != "" {
				return boolPair(and(g, recv.cedar+".isEmpty()"), and(g, "!"+recv.cedar+".isEmpty()"))
			}
			return boolPair("false", g)
		}
	}
	return failClosed()
}

func (t *translator) sizePick(recv *val) *val {
	if recv.k == kError {
		return errVal()
	}
	if recv.k == kPick {
		return t.mapPick(recv, t.sizePick)
	}
	if recv.k == kGetVal {
		return t.getCall(recv, "size", nil)
	}
	if emptyList(recv) {
		v := &val{k: kSize, cedar: "", guards: recv.guards, count: numLit(0), needsDoc: recv.needsDoc}
		return v
	}
	if recv.k == kLiteral && recv.operand.isList() {
		return withNeeds(t.sizeOfList(recv), recv)
	}
	if recv.k == kExpr && unify(recv.t, tSet(nil), t.infer) {
		return &val{k: kSize, cedar: recv.cedar, guards: recv.guards, needsDoc: recv.needsDoc}
	}
	if t.pickDepth > 0 && recv.k == kExpr && recv.t != nil && recv.t.Kind == "String" {
		fail("Cedar has no size() for %s", recv.t)
	}
	if t.pickDepth > 0 {
		return errVal()
	}
	fail("Cedar has no size() for %s", recv.t)
	return nil
}
