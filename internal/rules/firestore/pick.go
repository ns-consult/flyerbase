package firestore

// A kPick is `c ? a : b` where a and b are values. Cedar has no such
// operator, so each use expands to the side that c picks. An error in c,
// or in the picked side, is a no for ==, != and !, as in Firestore.

func errVal() *val { return &val{k: kError} }

func failClosed() *val { return boolPair("false", "false") }

func isPick(v *val) bool { return v != nil && (v.k == kPick || v.k == kError) }

func (t *translator) pickOf(c, nc string, tv, fv *val) *val {
	return &val{k: kPick, pickIf: c, pickElse: nc, pickT: tv, pickF: fv}
}

// mapPick applies fn to the value a pick chooses, and keeps a pick of the
// results. A branch that Firestore cannot read becomes an error value.
func (t *translator) mapPick(x *val, fn func(*val) *val) *val {
	if x.k == kError {
		return x
	}
	if x.k != kPick {
		t.pickDepth++
		defer func() { t.pickDepth-- }()
		return fn(x)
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
		return use(p)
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
		if v != nil {
			gs = appendGuards(gs, v.guards...)
		}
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

func (t *translator) emptyCmp(list, empty *val, op string) *val {
	if emptyList(list) {
		if op == "==" {
			return expr("true", tBool())
		}
		return expr("false", tBool())
	}
	if list.k != kExpr || !unify(list.t, tSet(nil), t.infer) {
		if t.pickDepth > 0 {
			return failClosed()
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
	if op == "==" || op == "!=" {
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
			if list.k == kExpr && (list.t == nil || list.t.Kind == "" || list.t.Kind == "Set") {
				return t.emptyCmp(list, empty, op)
			}
			if t.pickDepth > 0 {
				return failClosed()
			}
		}
		if isBoolVal(x) && isBoolVal(y) && (t.pickDepth > 0 || x.neg != "" || y.neg != "") {
			return t.compareBools(x, y, op)
		}
		if t.pickDepth > 0 && x.k == kExpr && y.k == kExpr && kindsClash(x, y) {
			return mixedEq(x, y, op)
		}
	}
	return t.compareValue(x, y, op)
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
	if t.pickDepth > 0 && ((x.k == kExpr && x.t != nil && x.t.Kind != "" && !x.t.numeric() && x.t.Kind != "Long" && x.t.Kind != "datetime" && x.t.Kind != "duration") ||
		(y.k == kExpr && y.t != nil && y.t.Kind != "" && !y.t.numeric() && y.t.Kind != "Long" && y.t.Kind != "datetime" && y.t.Kind != "duration")) {
		return failClosed()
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
	if t.pickDepth > 0 && y.k == kExpr && y.t != nil && y.t.Kind != "" && y.t.Kind != "Set" && y.t.Kind != "Record" && y.keys == "" {
		return failClosed()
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
	rv := use(y.choice)
	pos := and(y.pick, whole(rv, false))
	neg := and(y.pick, whole(rv, true))
	return boolPair(pos, neg)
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
	if emptyList(recv) || emptyList(arg) {
		return t.hasEmpty(recv, name, arg)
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
	g := readable(recv, arg)
	switch name {
	case "hasAny":
		return boolPair("false", g)
	case "hasAll":
		if emptyList(arg) {
			return boolPair(g, "false")
		}
		if emptyList(recv) {
			if arg.k == kExpr && arg.t != nil && (arg.t.Kind == "" || arg.t.Kind == "Set") && arg.cedar != "" {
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
	if emptyList(recv) {
		return &val{k: kSize, cedar: "", guards: recv.guards, count: numLit(0)}
	}
	if recv.k == kExpr && unify(recv.t, tSet(nil), t.infer) {
		return &val{k: kSize, cedar: recv.cedar, guards: recv.guards}
	}
	if t.pickDepth > 0 {
		return errVal()
	}
	fail("Cedar has no size() for %s", recv.t)
	return nil
}
