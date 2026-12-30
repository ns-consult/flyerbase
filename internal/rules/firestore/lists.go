package firestore

import (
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
	kind := op
	if op == "in" {
		kind = "within"
	}
	v := t.value(ValueInfo{Kind: kind, Sides: []Operand{*ox, *oy}})
	g := and(v.guards...)
	if !t.listing || !ox.ofDocument(t) && !oy.ofDocument(t) {
		return boolPair(and(g, v.cedar), and(g, "!"+v.cedar))
	}
	// A query has no document yet. Its filter can hold a field against values,
	// and find what is there, but not tell a list from something else. So it
	// leaves documents out where it would have to.
	yes, no := "false", "false"
	switch {
	case op == "in" && oy.isEmpty():
		no = and(x.guards...)
	case !asked(list.alone()) && (op != "in" && !asked(other.alone()) || op == "in" && !asked(other)):
		p := t.attempt(func() *val {
			if op == "in" {
				return t.in(x, y.alone())
			}
			return t.has(op, x.alone(), y.alone())
		})
		if p != nil {
			yes = whole(p, false)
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
