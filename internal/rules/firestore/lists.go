package firestore

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/validate"
)

// Cedar has no empty list, and none with values of several types. Where the
// rules ask something of such a list, or of a field that map.get() takes for one
// while it is missing, the enforcement point works the answer out. What isn't
// there, or is no list, leaves it out, so that the rules say no, also under !.

// asked tells whether v is a list or a map that Cedar has no form for.
func asked(v *val) bool { return v.k == kLiteral || v.empty }

// anyList tells whether the enforcement point looks for values of the rules, or
// for another value, in a list or a map of a document or a claim. Cedar would
// need all of a list's values to be of one type, and no map in its place.
func (t *translator) anyList(op string, x, y *val) bool {
	if t.plain {
		return false
	}
	list, other := x, y
	if op == "in" || other.k == kExpr && anyKind(other) && !anyKind(list) {
		list, other = y, x
	}
	if !anyKind(list) || withDefault(list) || list.distinct {
		return false
	}
	o := t.operandOf(list)
	if o == nil || o.Part == nil || o.Part.Field == "" && o.Part.Claim == "" {
		return false
	}
	var elems []Operand
	if op == "in" {
		// x can be a claim, a field, a lookup or a value of any kind: the
		// enforcement point reads what it is when the request comes.
		if e := t.operandOf(other); e != nil {
			elems = []Operand{*e}
		}
	} else if l := t.operandOf(other); l != nil && l.Kind == "list" {
		elems = l.Items
	}
	if len(elems) == 0 {
		return false
	}
	kinds := map[string]bool{}
	for _, e := range elems {
		k := e.element()
		if k == "" {
			// Fractions stay on the old path: a list of texts still
			// refuses them, and a list of fractions still translates.
			if op != "in" || e.Kind == "calc" || e.Kind == "bool" {
				return false
			}
			continue
		}
		kinds[k] = true
	}
	if op == "in" && len(kinds) == 0 {
		// A claim or a field can be a text or a number. Keep the list of
		// texts so a query can still ask for contains, as before.
		kinds["String"] = true
	}
	key := t.listKey(o.Part)
	if t.elements[key] == nil {
		t.elements[key] = map[string]bool{}
	}
	maps.Copy(t.elements[key], kinds)
	t.listTypes[key] = list.t
	if o.Part.Doc != "" {
		t.cur.counted[o.Part.Field] = true
	}
	return true
}

// settleLists makes lists of the fields that anyList looked into and whose type no
// other rule says, so that size() of a text there is an error, as before.
func (t *translator) settleLists() {
	for key, typ := range t.listTypes {
		if typ.Kind == "" {
			elem := tString()
			if !t.elements[key]["String"] {
				elem = tNumber()
			}
			*typ = *tSet(elem)
		}
	}
}

// listKey names the list at p, the same for each way that rules read it.
func (t *translator) listKey(p *LookupPart) string {
	of := "token " + p.Claim
	if p.Claim == "" {
		of = t.cur.Name + " " + p.Field
		for _, l := range t.looked {
			if l.Name == p.Lookup {
				of = l.Type.Name + " " + p.Field
			}
		}
	}
	return fmt.Sprintf("%s %q", of, p.Sub)
}

// otherElements refuses to look for v, or the values in it, in a list where the
// rules also look for values that can't be of one type with them.
func (t *translator) otherElements(list, v *val) {
	o, e := t.operandOf(list), t.operandOf(v)
	if o == nil || e == nil || o.Part == nil || !anyKind(list) {
		return
	}
	for _, e := range append([]Operand{*e}, e.Items...) {
		beside := t.elements[t.listKey(o.Part)]
		switch {
		case e.Kind == "bool" && len(beside) > 0:
			fail("Bool in a list of other values")
		case e.Kind == "calc" && len(e.Calc) == 1 && e.Calc[0].Double && beside["String"]:
			fail("a number that isn't whole in a list of texts")
		}
	}
}

// element is the type of o as one of a list's values: a text or a whole number.
// It is "" for all others.
func (o *Operand) element() string {
	switch {
	case o.Kind == "text", o.Kind == "part" && (o.Part.Auth == "uid" || o.Part.Param != ""):
		return "String"
	case o.Kind == "calc" && len(o.Calc) == 1 && o.Calc[0].Op == "number" && !o.Calc[0].Double:
		return "Number"
	}
	return ""
}

// oneType tells whether the values of a list in the rules are all of one type, or
// only texts and whole numbers.
func (o *Operand) oneType() bool {
	kinds := map[string]bool{}
	for _, e := range o.Items {
		switch k := e.element(); {
		case k != "":
			kinds[k] = true
		case e.Kind == "calc":
			kinds["fraction"] = true
		case e.Kind == "bool" || e.Kind == "null":
			kinds[e.Kind] = true
		}
	}
	return len(kinds) < 2 || len(kinds) == 2 && kinds["Number"] && (kinds["String"] || kinds["fraction"])
}

// askList is x in y, or x.hasAny(y), x.hasAll(y) or x.hasOnly(y) by op, where one
// of the two is such a list.
func (t *translator) askList(op string, x, y *val) *val {
	list, other := x, y
	if op == "in" {
		list, other = y, x
	}
	if !asked(list) && list.computed || list.keySet || !asked(list) && list.operand == nil && list.t.Kind == "Set" && t.operandOf(list) == nil {
		return t.askKeys(op, list, other)
	}
	ox, oy := t.operandOf(x), t.operandOf(y)
	if ox == nil && op == "in" && oy != nil && oy.isEmpty() && x.k == kExpr {
		return boolPair("false", and(x.guards...))
	}
	if ox == nil || oy == nil {
		fail("%s with %s and %s", op, x.describe(), y.describe())
	}
	if slices.ContainsFunc(append(slices.Clone(ox.Items), oy.Items...), func(o Operand) bool { return o.Kind == "list" || o.Kind == "map" }) {
		fail("%s with a list that has lists or maps in it", op)
	}
	if !ox.oneType() || !oy.oneType() {
		fail("%s with a list that has texts or whole numbers beside other values", op)
	}
	kind := op
	if op == "in" {
		kind = "within"
	}
	v := t.value(ValueInfo{Kind: kind, Sides: []Operand{*ox, *oy}})
	g := and(v.guards...)
	found := list.lookField != nil && !asked(x) && !asked(y) // which the engine finds too, without the enforcement point
	if !found && (!t.listing || !ox.ofDocument(t) && !oy.ofDocument(t)) {
		return boolPair(and(g, v.cedar), and(g, "!"+v.cedar))
	}
	// A query has no document yet. Its filter can hold a field against values,
	// and find what is there, but not tell a list from something else. So it
	// leaves documents out where it would have to.
	yes, no := "false", "false"
	switch {
	case op == "in" && oy.isEmpty():
		no = and(x.guards...)
	case !t.infer && !asked(list.alone()) && (op != "in" && !asked(other.alone()) || op == "in" && !asked(other)):
		// Inferring types from Cedar's contains would make the field a list,
		// and a later members.role or members[uid] would drop the rule.
		p := t.attempt(func() *val {
			defer func(was bool) { t.plain = was }(t.plain)
			t.plain = true
			if op == "in" {
				return t.in(x, y.alone())
			}
			return t.has(op, x.alone(), y.alone())
		})
		if p != nil {
			yes = whole(p, false)
			if !asked(x) && !asked(y) {
				// Cedar's !(x in list) is yes when x is missing. Firestore
				// treats a missing x as an error, so a claim or a field
				// that the schema dropped must not widen a list query.
				if op != "in" || oneKind(x) {
					no = whole(p, true)
				}
			}
		}
	}
	return boolPair("(if "+g+" then "+v.cedar+" else "+yes+")", "(if "+g+" then !"+v.cedar+" else "+no+")")
}

// askKeys is askList for keys(), affectedKeys() and the like, which are always
// lists of texts, and which Cedar has.
func (t *translator) askKeys(op string, keys, other *val) *val {
	if !other.empty {
		fail("%s with %s and %s", op, keys.describe(), other.describe())
	}
	there := and(keys.guards...)
	switch op {
	case "hasAny":
		return boolPair("false", there)
	case "hasAll":
		return boolPair(there, "false")
	case "hasOnly":
		return boolPair(and(there, keys.cedar+".isEmpty()"), and(there, "!"+keys.cedar+".isEmpty()"))
	}
	fail("%s in %s", other.describe(), keys.describe())
	return nil
}

// sizeOfList is size() of such a list. No query has it, as none has other sizes.
func (t *translator) sizeOfList(v *val) *val {
	kind := "listSize"
	if v.distinct {
		kind = "distinct"
	}
	n := t.value(ValueInfo{Kind: kind, Sides: []Operand{*v.operand}})
	n.computed = false // a number can be compared by < too
	return n
}

// alone is v without the default of map.get().
func (v *val) alone() *val {
	if v.of != nil {
		return v.of
	}
	return v
}

// negatedIf is v, or if no the opposite of v.
func (v *val) negatedIf(no bool) *val {
	if !no {
		return v
	}
	return boolPair(whole(v, true), whole(v, false))
}

// sizeOf is how many values, or different ones, are in a list.
func sizeOf(kind string, v any) (any, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	if kind == "distinct" {
		n, ok := distinctValues("", list, nil)
		return int64(n), ok
	}
	return int64(len(list)), true
}

// emittedPolicy is a policy as it is in the output, with the number of the allow
// statement that it is of.
type emittedPolicy struct {
	allow, line int
	text        string
}

// onlyValid is policies without those that don't fit the schema, each of which
// would keep all the others from being loaded. The report has them.
func (t *translator) onlyValid(policies, schemaText string) string {
	var s schema.Schema
	if err := s.UnmarshalCedar([]byte(schemaText)); err != nil {
		return policies
	}
	sch, err := s.Resolve()
	if err != nil {
		return policies
	}
	v := validate.New(sch, validate.WithStrict())
	check := func(text string) error {
		ps, err := cedar.NewPolicySetFromBytes("", []byte(text))
		if err != nil {
			return err
		}
		for id, p := range ps.All() {
			if err := v.Policy(string(id), (*xast.Policy)(p.AST())); err != nil {
				return err
			}
		}
		return nil
	}
	good, bad := map[int]int{}, map[int]int{}
	for _, p := range t.emitted {
		err := check(p.text)
		if err == nil {
			good[p.allow]++
			continue
		}
		bad[p.allow]++
		policies = strings.Replace(policies, p.text, "", 1)
		t.issue(p.line, SevUntranslated, "Cedar doesn't take the rule: %v (treated as false)", err)
	}
	for allow := range bad {
		if t.partial[allow] {
			t.report.Partial--
		} else {
			t.report.Translated--
		}
		if good[allow] > 0 {
			t.report.Partial++
		} else {
			t.report.Dropped++
		}
	}
	return policies
}
