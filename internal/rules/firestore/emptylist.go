package firestore

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/validate"
)

// emptyListJSON is how encode writes an empty list, for == [] and get(k, []).
const emptyListJSON = "l:[]"

// inEmptyList is x in [] or x in m.get(k, []). The empty list never holds x.
// A missing get() field is empty. A field of another form, or an x that
// errors, makes both the test and its negation a no.
func (t *translator) inEmptyList(x, y *val) *val {
	if x.k != kExpr {
		fail("%s in a list", x.describe())
	}
	if y.empty {
		return boolPair("false", and(x.guards...))
	}
	if t.listing && y.claim == "" && y.lookField == nil && y.look == nil {
		return t.inEmptyListCedar(x, y)
	}
	present, isList, list := t.emptyDefault(y)
	contains := list.cedar + ".contains(" + x.cedar + ")"
	xg := x.guards
	if x.t.numeric() {
		unify(y.t.Elem, tNumber(), t.infer)
		unify(list.t.Elem, tNumber(), t.infer)
		f := formOf(x)
		contains = list.cedar + ".contains(" + f.parts + ")"
		xg = f.guards
	}
	safe := and(append(append([]string{}, list.guards...), isList)...)
	pos := and(append(append([]string{}, xg...), safe, contains)...)
	miss := and(append(append([]string{}, xg...), y.guards...)...)
	miss = and(miss, "!"+paren(present))
	notIn := and(append(append([]string{}, xg...), safe, "!"+paren(contains))...)
	return boolPair(pos, or(miss, notIn))
}

// hasEmpty is hasOnly, hasAll or hasAny with an empty list, or on get(k, []).
func (t *translator) hasEmpty(op string, recv, a *val) *val {
	if !unify(recv.t, tSet(nil), t.infer) {
		fail("%s on %s", op, recv.t)
	}
	if !a.empty {
		if a.k != kExpr || !unify(a.t, tSet(nil), t.infer) {
			fail("%s needs a list", op)
		}
		if !unify(recv.t.Elem, a.t.Elem, t.infer) && !unify(a.t.Elem, recv.t.Elem, t.infer) {
			fail("%s mixes %s and %s", op, recv.t.Elem, a.t.Elem)
		}
	}

	if recv.missingEmpty {
		if t.listing && recv.claim == "" && recv.lookField == nil && recv.look == nil {
			return t.hasEmptyCedar(op, recv, a)
		}
		present, isList, list := t.emptyDefault(recv)
		ok := t.emptyDefaultOK(recv, present, isList)
		switch op {
		case "hasAny":
			if a.empty {
				return boolPair("false", ok)
			}
			safe := and(append(append([]string{}, list.guards...), isList)...)
			pos := and(safe, list.cedar+".containsAny("+a.cedar+")")
			neg := or(and(ok, "!"+paren(present)), and(safe, "!"+list.cedar+".containsAny("+a.cedar+")"))
			return boolPair(pos, neg)
		case "hasAll":
			if a.empty {
				return boolPair(ok, "false")
			}
			safe := and(append(append([]string{}, list.guards...), isList)...)
			pos := and(safe, list.cedar+".containsAll("+a.cedar+")")
			neg := or(and(ok, "!"+paren(present)), and(safe, "!"+list.cedar+".containsAll("+a.cedar+")"))
			return boolPair(pos, neg)
		default: // hasOnly
			if a.empty {
				safe := and(append(append([]string{}, list.guards...), isList)...)
				pos := or(and(append(append([]string{}, recv.guards...), "!"+paren(present))...), and(safe, list.cedar+".isEmpty()"))
				neg := and(safe, "!"+list.cedar+".isEmpty()")
				return boolPair(pos, neg)
			}
			safe := and(append(append([]string{}, list.guards...), isList)...)
			pos := or(and(append(append(append([]string{}, a.guards...), recv.guards...), "!"+paren(present))...), and(append(append([]string{}, a.guards...), safe, a.cedar+".containsAll("+list.cedar+")")...))
			neg := and(append(append([]string{}, a.guards...), safe, "!"+a.cedar+".containsAll("+list.cedar+")")...)
			return boolPair(pos, neg)
		}
	}

	if recv.k != kExpr {
		fail("%s needs a list", op)
	}
	if a.empty {
		if j, ok := t.jsonOfList(recv); ok && !t.listing {
			g := and(j.guards...)
			isList := and(g, j.cedar+` like "l:*"`)
			switch op {
			case "hasAny":
				return boolPair("false", isList)
			case "hasAll":
				return boolPair(isList, "false")
			default:
				eq := and(g, j.cedar+` == "`+emptyListJSON+`"`)
				ne := and(isList, j.cedar+` != "`+emptyListJSON+`"`)
				return boolPair(eq, ne)
			}
		}
	}
	switch op {
	case "hasAny":
		if a.empty {
			return boolPair("false", and(recv.guards...))
		}
		return expr(recv.cedar+".containsAny("+a.cedar+")", tBool(), recv.guards, a.guards)
	case "hasAll":
		if a.empty {
			if t.listing {
				return boolPair(and(append(append([]string{}, recv.guards...), "("+recv.cedar+".isEmpty() || !"+recv.cedar+".isEmpty())")...), "false")
			}
			return boolPair(and(recv.guards...), "false")
		}
		return expr(recv.cedar+".containsAll("+a.cedar+")", tBool(), recv.guards, a.guards)
	default:
		if a.empty {
			return expr(recv.cedar+".isEmpty()", tBool(), recv.guards)
		}
		return expr(a.cedar+".containsAll("+recv.cedar+")", tBool(), recv.guards, a.guards)
	}
}

// compareEmptyList is tags == [] or tags != [], or keys() == []. A missing
// field makes both == and != a no. Null, a text or a map is not an empty
// list, so != holds.
func (t *translator) compareEmptyList(x, y *val, op string) *val {
	if op != "==" && op != "!=" {
		fail("comparing a list with %s", op)
	}
	if x.empty && y.empty {
		if op == "==" {
			return expr("true", tBool())
		}
		return expr("false", tBool())
	}
	if x.empty {
		x, y = y, x
	}
	if !y.empty {
		fail("comparing whole lists or maps")
	}
	if x.missingEmpty {
		present, isList, list := t.emptyDefault(x)
		safe := and(append(append([]string{}, list.guards...), isList)...)
		eq := or(and(append(append([]string{}, x.guards...), "!"+paren(present))...), and(safe, list.cedar+".isEmpty()"))
		ne := and(safe, "!"+list.cedar+".isEmpty()")
		if op == "==" {
			return boolPair(eq, ne)
		}
		return boolPair(ne, eq)
	}
	if x.keySet {
		eq := and(append(append([]string{}, x.guards...), x.cedar+".isEmpty()")...)
		ne := and(append(append([]string{}, x.guards...), "!"+x.cedar+".isEmpty()")...)
		if op == "==" {
			return boolPair(eq, ne)
		}
		return boolPair(ne, eq)
	}
	if t.listing && x.k == kExpr && x.claim == "" && x.lookField == nil {
		unify(x.t, tSet(nil), t.infer)
		safe := and(append(append([]string{}, x.parentGuards...), hasField(x))...)
		eq := and(safe, x.cedar+".isEmpty()")
		ne := and(safe, "!"+x.cedar+".isEmpty()")
		if op == "==" {
			return boolPair(eq, ne)
		}
		return boolPair(ne, eq)
	}
	j, ok := t.jsonOfList(x)
	if !ok {
		fail("comparing %s with an empty list", x.describe())
	}
	g := and(j.guards...)
	eq := and(g, j.cedar+` == "`+emptyListJSON+`"`)
	ne := and(g, j.cedar+` != "`+emptyListJSON+`"`)
	if op == "==" {
		return boolPair(eq, ne)
	}
	return boolPair(ne, eq)
}

// sizeEmptyList is size() of [] or of get(k, []). A missing field has size 0.
// A field that is there and is no list is an error.
func (t *translator) sizeEmptyList(recv *val) *val {
	if recv.empty {
		return numLit(0)
	}
	if t.listing && recv.claim == "" && recv.lookField == nil && recv.look == nil {
		return t.sizeEmptyListCedar(recv)
	}
	present, isList, list := t.emptyDefault(recv)
	listOK := "(!" + paren(present) + " || " + isList + ")"
	if recv.docField != nil || recv.inLook != "" {
		cnt := t.countOf(recv, sizesAttr)
		cedar := "(if " + and(cnt.guards...) + " && " + present + " && " + isList + " then " + cnt.cedar + " else 0)"
		g := append([]string{}, recv.guards...)
		g = appendGuards(g, listOK)
		return expr(cedar, tLong(), g)
	}
	safe := and(append(append([]string{}, list.guards...), isList)...)
	cedar := "(if " + safe + " && !" + list.cedar + ".isEmpty() then 1 else 0)"
	g := append([]string{}, recv.guards...)
	g = appendGuards(g, listOK)
	return expr(cedar, tLong(), g)
}

// emptyDefault is the json presence, list test and Cedar list of get(k, []).
// Listing cannot read stored-field json, so these use Cedar has tests.
// A missing or non-list field is a no, which can only narrow a query.
func (t *translator) inEmptyListCedar(x, y *val) *val {
	if x.k != kExpr {
		fail("%s in a list", x.describe())
	}
	contains := y.cedar + ".contains(" + x.cedar + ")"
	xg := x.guards
	if x.t.numeric() {
		unify(y.t.Elem, tNumber(), t.infer)
		f := formOf(x)
		contains = y.cedar + ".contains(" + f.parts + ")"
		xg = f.guards
	}
	safe := and(append(append([]string{}, y.parentGuards...), hasField(y), "principal is User", "principal has uid")...)
	pos := and(append(append([]string{}, xg...), safe, contains)...)
	// isEmpty keeps a nested !in from becoming a has-filter that matches a text.
	neg := and(append(append([]string{}, xg...), safe, "("+y.cedar+".isEmpty() || !"+paren(contains)+")")...)
	return boolPair(pos, neg)
}

func (t *translator) hasEmptyCedar(op string, recv, a *val) *val {
	safe := and(append(append([]string{}, recv.parentGuards...), hasField(recv))...)
	switch op {
	case "hasAny":
		if a.empty {
			return boolPair("false", safe)
		}
		return boolPair(and(safe, recv.cedar+".containsAny("+a.cedar+")"), and(safe, "!"+recv.cedar+".containsAny("+a.cedar+")"))
	case "hasAll":
		if a.empty {
			// isEmpty is untranslatable as a query filter, so a list query is
			// refused rather than matching any present non-null value.
			return boolPair(and(safe, "("+recv.cedar+".isEmpty() || !"+recv.cedar+".isEmpty())"), "false")
		}
		return boolPair(and(safe, recv.cedar+".containsAll("+a.cedar+")"), and(safe, "!"+recv.cedar+".containsAll("+a.cedar+")"))
	default:
		if a.empty {
			return boolPair(and(safe, recv.cedar+".isEmpty()"), and(safe, "!"+recv.cedar+".isEmpty()"))
		}
		return boolPair(and(append(append([]string{}, a.guards...), safe, a.cedar+".containsAll("+recv.cedar+")")...), and(append(append([]string{}, a.guards...), safe, "!"+a.cedar+".containsAll("+recv.cedar+")")...))
	}
}

func (t *translator) sizeEmptyListCedar(recv *val) *val {
	safe := and(append(append([]string{}, recv.parentGuards...), hasField(recv))...)
	if recv.docField != nil && recv.deep == nil {
		cnt := t.countOf(recv, sizesAttr)
		return expr("(if "+and(cnt.guards...)+" then "+cnt.cedar+" else 0)", tLong(), []string{safe})
	}
	return expr("(if "+recv.cedar+".isEmpty() then 0 else 1)", tLong(), []string{safe})
}

func hasField(v *val) string {
	if v.docField != nil && v.deep == nil {
		base := "resource"
		if v.docField.Doc == "request" {
			base = "resource.__next__"
		}
		return has(base, v.docField.Field)
	}
	if v.presence != "" {
		return v.presence
	}
	return "true"
}

// jsonOfList encodes a field, claim or looked-up field so empty-list checks
// can tell a missing value from one of another form.
func (t *translator) jsonOfList(v *val) (*val, bool) {
	if j, ok := t.jsonOf(v); ok {
		return j, true
	}
	if v.k != kExpr || v.lookField == nil {
		return nil, false
	}
	p := *v.lookField
	p.Sub = append([]string{}, v.lookField.Sub...)
	return t.value(ValueInfo{Kind: "json", Parts: []LookupPart{p}}), true
}

func (t *translator) emptyDefault(v *val) (present, isList string, list *val) {
	j, ok := t.jsonOfList(v)
	if !ok {
		fail("get() with an empty list default of %s", v.describe())
	}
	present = and(j.guards...)
	isList = and(present, j.cedar+` like "l:*"`)
	list = expr(v.cedar, v.t, v.parentGuards, []string{v.presence})
	if v.docField != nil && v.deep == nil {
		base := "resource"
		if v.docField.Doc == "request" {
			base = "resource.__next__"
		}
		list.guards = appendGuards(list.guards, has(base, v.docField.Field))
	}
	return present, isList, list
}

func (t *translator) emptyDefaultOK(v *val, present, isList string) string {
	return and(append(append([]string{}, v.guards...), paren("!"+paren(present)+" || "+isList))...)
}

var policyIDLine = regexp.MustCompile(`^fs-L(\d+)-`)

// isolateInvalid drops each permit whose Cedar fails strict validation, so
// one rule cannot stop the import. The rule becomes false and is reported
// with its line.
func (t *translator) isolateInvalid(res *Result) {
	var s schema.Schema
	s.SetFilename("schema.cedarschema")
	if err := s.UnmarshalCedar([]byte(res.Schema)); err != nil {
		return
	}
	sch, err := s.Resolve()
	if err != nil {
		return
	}
	ps, err := cedar.NewPolicySetFromBytes("policies.cedar", []byte(res.Policies))
	if err != nil {
		return
	}
	v := validate.New(sch, validate.WithStrict())
	bad := map[string]string{}
	for id, p := range ps.All() {
		name := string(id)
		if aid, ok := p.Annotations()["id"]; ok {
			name = string(aid)
		}
		if err := v.Policy(name, (*xast.Policy)(p.AST())); err != nil {
			bad[name] = err.Error()
		}
	}
	if len(bad) == 0 {
		return
	}
	var b strings.Builder
	lines := strings.Split(res.Policies, "\n")
	skip := false
	droppedLines := map[int]bool{}
	pendingComment := ""
	for _, line := range lines {
		if skip {
			if strings.HasSuffix(strings.TrimSpace(line), ";") {
				skip = false
			}
			continue
		}
		if strings.HasPrefix(line, "@id(") {
			id := strings.Trim(strings.TrimSuffix(strings.TrimPrefix(line, "@id("), ")"), `"`)
			if msg, ok := bad[id]; ok {
				skip = true
				pendingComment = ""
				if m := policyIDLine.FindStringSubmatch(id); m != nil {
					n, _ := strconv.Atoi(m[1])
					if !droppedLines[n] {
						droppedLines[n] = true
						t.issue(n, SevUntranslated, "policy does not validate: %s (treated as false)", msg)
						t.report.Dropped++
						if t.report.Translated > 0 {
							t.report.Translated--
						} else if t.report.Partial > 0 {
							t.report.Partial--
						}
					}
				}
				continue
			}
		}
		if strings.HasPrefix(line, "// ") && strings.Contains(line, "(match /") {
			if pendingComment != "" {
				b.WriteString(pendingComment)
				b.WriteByte('\n')
			}
			pendingComment = line
			continue
		}
		if pendingComment != "" {
			b.WriteString(pendingComment)
			b.WriteByte('\n')
			pendingComment = ""
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if pendingComment != "" {
		b.WriteString(pendingComment)
		b.WriteByte('\n')
	}
	res.Policies = b.String()
}
