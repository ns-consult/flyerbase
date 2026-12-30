package rules

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/eval"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// Filter is a residual condition in a store-neutral form that a query
// engine can apply to documents. Exactly one of And, Or, Not, Const or
// Field is set. Field paths are dotted document paths; values are JSON
// values as stored in documents (entity references as their id).
//
// Op is one of the Data API's query operators ("==", "!=", "<", "<=", ">",
// ">=", "in", "array-contains", "array-contains-any"), "has", "number" (the field is a number), "int" (it
// is a whole one that isn't saved as a double) or "type" (it is a "string", "number", "bool", "list" or
// "map", as Value says).
type Filter struct {
	And   []Filter `json:"and,omitempty"`
	Or    []Filter `json:"or,omitempty"`
	Not   *Filter  `json:"not,omitempty"`
	Const *bool    `json:"const,omitempty"`
	Field string   `json:"field,omitempty"`
	Op    string   `json:"op,omitempty"`
	Value any      `json:"value,omitempty"`
}

// errUntranslatable explains why a residual cannot become a Filter.
var errUntranslatable = errors.New("cannot be expressed as a document filter")

func untranslatable(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUntranslatable, fmt.Sprintf(format, a...))
}

// filterOf translates a residual policy's conditions into a Filter, using
// the schema shape of the resource type to tell document fields from
// references to other entities.
//
// A permit may lose a side of an || that can't be translated: the filter is
// then narrower than the policy, and lost says why. A forbid may not.
func filterOf(p *xast.Policy, shape docShape) (f Filter, lost, err error) {
	if _, ok := p.Resource.(xast.ScopeTypeAll); !ok {
		return Filter{}, nil, untranslatable("the policy scopes the resource to specific entities")
	}
	all := constFilter(true)
	for _, c := range p.Conditions {
		var f Filter
		var l, err error
		if c.Condition == xast.ConditionWhen && p.Effect == xast.EffectPermit {
			f, l, err = narrowed(c.Body, shape)
		} else {
			f, err = filterNode(c.Body, shape)
		}
		if err != nil {
			return Filter{}, nil, err
		}
		if c.Condition == xast.ConditionUnless {
			f = notFilter(f)
		}
		all, lost = andFilter(all, f), cmp.Or(lost, l)
	}
	if c := all.Const; c != nil && lost != nil {
		if !*c {
			return Filter{}, nil, lost // nothing is left of it
		}
		lost = nil
	}
	return all, lost, nil
}

// narrowed is filterNode, without the sides of an || that can't be translated.
func narrowed(n xast.IsNode, shape docShape) (f Filter, lost, err error) {
	f, err = filterNode(n, shape)
	if err == nil {
		return f, nil, nil
	}
	switch x := n.(type) {
	case xast.NodeTypeAnd:
		l, ll, errL := narrowed(x.Left, shape)
		r, lr, errR := narrowed(x.Right, shape)
		if err := cmp.Or(errL, errR); err != nil {
			return Filter{}, nil, err
		}
		return andFilter(l, r), cmp.Or(ll, lr), nil
	case xast.NodeTypeOr:
		l, ll, errL := narrowed(x.Left, shape)
		r, lr, errR := narrowed(x.Right, shape)
		switch {
		case errL != nil && errR != nil:
			return Filter{}, nil, errL
		case errL != nil:
			return r, errL, nil
		case errR != nil:
			return l, errR, nil
		}
		return orFilter(l, r), cmp.Or(ll, lr), nil
	}
	return Filter{}, nil, err
}

func filterNode(n xast.IsNode, shape docShape) (Filter, error) {
	switch x := n.(type) {
	case xast.NodeValue:
		if b, ok := x.Value.(types.Boolean); ok {
			v := bool(b)
			return Filter{Const: &v}, nil
		}
	case xast.NodeTypeAnd:
		l, err := filterNode(x.Left, shape)
		if err != nil {
			return Filter{}, err
		}
		r, err := filterNode(x.Right, shape)
		if err != nil {
			return Filter{}, err
		}
		return andFilter(l, r), nil
	case xast.NodeTypeOr:
		if f, ok := numberOrder(x, shape); ok {
			return f, nil
		}
		l, err := filterNode(x.Left, shape)
		if err != nil {
			return Filter{}, err
		}
		r, err := filterNode(x.Right, shape)
		if err != nil {
			return Filter{}, err
		}
		return orFilter(l, r), nil
	case xast.NodeTypeNot:
		if field, ok := numberField(x.Arg, shape, DoubleAttr); ok {
			return Filter{Field: field, Op: "int"}, nil
		}
		a, err := filterNode(x.Arg, shape)
		if err != nil {
			return Filter{}, err
		}
		return notFilter(a), nil
	case xast.NodeTypeHas:
		if u, ok := shape.readsUnknown(xast.NodeTypeAccess(x)); ok {
			if u.Key != "" || u.MapKeys {
				return constFilter(true), nil
			}
			if u.Field != "" {
				return Filter{Field: u.Field, Op: "has"}, nil
			}
			return Filter{}, u.cannot()
		}
		if isResourceVar(x.Arg) {
			switch x.Value {
			case keysAttr:
				return constFilter(true), nil
			case nextAttr:
				return constFilter(false), nil // nothing is proposed
			}
		}
		if field, ok := numberField(x.Arg, shape); ok && x.Value == NumberAttr {
			return Filter{Field: field, Op: "number"}, nil
		}
		field, t, err := fieldPath(x.Arg, shape)
		if err != nil {
			return Filter{}, err
		}
		if _, isEnt := t.(resolved.EntityType); isEnt {
			return Filter{}, untranslatable("%s is another entity; has on it is a cross-document lookup", field)
		}
		if field == "" && reserved(string(x.Value)) {
			return Filter{}, untranslatable("%s isn't a field of the document", x.Value)
		}
		if field != "" {
			field += "."
		}
		field += FieldPath(string(x.Value))
		if r, ok := t.(resolved.RecordType); ok && isNumber(r[x.Value].Type) {
			return Filter{Field: field, Op: "number"}, nil
		} else if ok && shape.fitted {
			if name := typeOf(r[x.Value].Type); name != "" {
				return Filter{Field: field, Op: "type", Value: name}, nil
			}
		}
		return Filter{Field: field, Op: "has"}, nil
	case xast.NodeTypeAccess:
		if u, ok := shape.readsUnknown(x); ok {
			return mapKeyUnknown(u)
		}
		field, t, err := fieldPath(x, shape)
		if err != nil {
			return Filter{}, err
		}
		if _, ok := t.(resolved.BoolType); !ok {
			return Filter{}, untranslatable("%s is used as a condition but is not a Bool", field)
		}
		return Filter{Field: field, Op: "==", Value: true}, nil
	case xast.NodeTypeEquals:
		return compare(x.Left, x.Right, "==", shape)
	case xast.NodeTypeNotEquals:
		return compare(x.Left, x.Right, "!=", shape)
	case xast.NodeTypeLessThan:
		return compare(x.Left, x.Right, "<", shape)
	case xast.NodeTypeLessThanOrEqual:
		return compare(x.Left, x.Right, "<=", shape)
	case xast.NodeTypeGreaterThan:
		return compare(x.Left, x.Right, ">", shape)
	case xast.NodeTypeGreaterThanOrEqual:
		return compare(x.Left, x.Right, ">=", shape)
	case xast.NodeTypeLike:
		if u, ok := shape.readsUnknown(x.Arg); ok {
			return likeUnknown(u, x.Value)
		}
	case xast.NodeTypeContainsAll:
		if isKeys(x.Left) {
			return hasFields(x.Right, andFilter, true)
		}
	case xast.NodeTypeContains:
		if isKeys(x.Left) {
			return hasFields(xast.NodeTypeSet{Elements: []xast.IsNode{x.Right}}, andFilter, true)
		}
		if !isResourcePath(x.Left) {
			return oneOf(x.Right, x.Left, shape)
		}
		field, _, err := fieldPath(x.Left, shape)
		if err != nil {
			return Filter{}, err
		}
		v, err := literal(x.Right)
		if err != nil {
			return Filter{}, err
		}
		return Filter{Field: field, Op: "array-contains", Value: v}, nil
	case xast.NodeTypeContainsAny:
		if isKeys(x.Left) {
			return hasFields(x.Right, orFilter, false)
		}
		field, _, err := fieldPath(x.Left, shape)
		if err != nil {
			return Filter{}, err
		}
		v, err := literal(x.Right)
		if err != nil {
			return Filter{}, err
		}
		if _, ok := v.([]any); !ok {
			return Filter{}, untranslatable("containsAny needs a literal set")
		}
		return Filter{Field: field, Op: "array-contains-any", Value: v}, nil
	}
	return Filter{}, untranslatable("unsupported expression %T", n)
}

var flipped = map[string]string{"==": "==", "!=": "!=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

func compare(l, r xast.IsNode, op string, shape docShape) (Filter, error) {
	if !isResourcePath(l) {
		l, r, op = r, l, flipped[op]
	}
	if u, ok := shape.readsUnknown(l); ok {
		return compareUnknown(u, r, op)
	}
	if field, ok := numberField(l, shape, NumberAttr); ok && (op == "==" || op == "!=") {
		v, err := literal(r)
		if err != nil {
			return Filter{}, err
		}
		return Filter{Field: field, Op: op, Value: v}, nil
	}
	field, t, err := fieldPath(l, shape)
	if err != nil {
		return Filter{}, err
	}
	switch t.(type) {
	case resolved.ExtensionType:
		// datetime, decimal and friends are stored as strings, whose order is
		// not the value's order. Leave these to per-document evaluation.
		return Filter{}, untranslatable("%s is a %s; comparisons on it are not translated", field, t)
	case resolved.SetType, resolved.RecordType:
		if op != "==" && op != "!=" {
			return Filter{}, untranslatable("%s is not ordered", field)
		}
	}
	v, err := literal(r)
	if err != nil {
		return Filter{}, err
	}
	return Filter{Field: field, Op: op, Value: v}, nil
}

// numberField is the field whose number n reads the attributes attrs of.
func numberField(n xast.IsNode, shape docShape, attrs ...types.String) (string, bool) {
	for i := len(attrs) - 1; i >= 0; i-- {
		a, ok := n.(xast.NodeTypeAccess)
		if !ok || a.Value != attrs[i] {
			return "", false
		}
		n = a.Arg
	}
	field, t, err := fieldPath(n, shape)
	return field, err == nil && isNumber(t)
}

// numberOrder is the comparison of a field with a constant that an imported rule
// writes as a.whole < b.whole || (a.whole == b.whole && a.part < b.part), with
// <= at the end for <=.
func numberOrder(or xast.NodeTypeOr, shape docShape) (Filter, bool) {
	first, ok1 := or.Left.(xast.NodeTypeLessThan)
	and, ok2 := or.Right.(xast.NodeTypeAnd)
	if !ok1 || !ok2 {
		return Filter{}, false
	}
	same, ok := and.Left.(xast.NodeTypeEquals)
	if !ok {
		return Filter{}, false
	}
	var last xast.BinaryNode
	op := "<"
	switch x := and.Right.(type) {
	case xast.NodeTypeLessThan:
		last = x.BinaryNode
	case xast.NodeTypeLessThanOrEqual:
		last, op = x.BinaryNode, "<="
	default:
		return Filter{}, false
	}
	side := func(b xast.BinaryNode, left bool) xast.IsNode {
		if left {
			return b.Left
		}
		return b.Right
	}
	for _, left := range []bool{true, false} {
		field, ok := numberField(side(first.BinaryNode, left), shape, NumberAttr, WholeAttr)
		again, ok1 := numberField(side(same.BinaryNode, left), shape, NumberAttr, WholeAttr)
		part, ok2 := numberField(side(last, left), shape, NumberAttr, PartAttr)
		if !ok || !ok1 || !ok2 || again != field || part != field {
			continue
		}
		w, err := literal(side(first.BinaryNode, !left))
		w2, err1 := literal(side(same.BinaryNode, !left))
		p, err2 := literal(side(last, !left))
		wl, ok := w.(int64)
		pl, ok1 := p.(int64)
		if err != nil || err1 != nil || err2 != nil || !ok || !ok1 || w2 != w {
			return Filter{}, false
		}
		if !left {
			op = flipped[op]
		}
		return Filter{Field: field, Op: op, Value: joinNumber(wl, pl)}, true
	}
	return Filter{}, false
}

func isResourcePath(n xast.IsNode) bool {
	for {
		a, ok := n.(xast.NodeTypeAccess)
		if !ok {
			return isResourceVar(n)
		}
		n = a.Arg
	}
}

// fieldPath turns resource.a.b into "a.b" and returns the attribute's
// schema type. Following an attribute that is an entity reference would be a
// cross-document lookup, which a single-collection filter cannot do.
func fieldPath(n xast.IsNode, shape docShape) (string, resolved.IsType, error) {
	var segs []string
	for {
		a, ok := n.(xast.NodeTypeAccess)
		if !ok {
			break
		}
		segs = append([]string{string(a.Value)}, segs...)
		n = a.Arg
	}
	if !isResourceVar(n) {
		return "", nil, untranslatable("the expression does not read the resource's own fields")
	}
	if len(segs) > 0 {
		if name, ok := strings.CutPrefix(segs[0], unknownAttr); ok {
			return "", nil, shape.unknown[name].cannot()
		}
		if reserved(segs[0]) {
			return "", nil, untranslatable("%s isn't a field of the document", segs[0])
		}
	}
	var t resolved.IsType = shape.fields
	for i, s := range segs {
		rec, ok := t.(resolved.RecordType)
		if ok && isNumber(t) {
			return "", nil, untranslatable("%s is a number, which this reads a part of", strings.Join(segs[:i], "."))
		}
		if !ok {
			if _, isEnt := t.(resolved.EntityType); isEnt {
				return "", nil, untranslatable("%s reads another entity's attributes (a cross-document lookup)", strings.Join(segs[:i+1], "."))
			}
			return "", nil, untranslatable("%s is not a record", strings.Join(segs[:i], "."))
		}
		attr, ok := rec[types.String(s)]
		if !ok {
			return "", nil, untranslatable("%s is not in the schema", strings.Join(segs[:i+1], "."))
		}
		t = attr.Type
	}
	return FieldPath(segs...), t, nil
}

// literal converts a constant to the JSON value documents store.
func literal(n xast.IsNode) (any, error) {
	switch x := n.(type) {
	case xast.NodeValue:
		return jsonValue(x.Value)
	case xast.NodeTypeSet:
		out := make([]any, 0, len(x.Elements))
		for _, e := range x.Elements {
			v, err := literal(e)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, untranslatable("expected a constant, got %T", n)
}

func jsonValue(v types.Value) (any, error) {
	switch x := v.(type) {
	case types.String:
		return string(x), nil
	case types.Long:
		return int64(x), nil
	case types.Boolean:
		return bool(x), nil
	case types.Record:
		if n, ok := numberFrom(x); ok {
			return n, nil
		}
		if v, ok := taggedFilterValue(x); ok {
			return v, nil
		}
	case types.EntityUID:
		if isResourceVar(xast.NodeValue{Value: x}) {
			return nil, untranslatable("compares the resource with itself")
		}
		if name, ok := eval.ToVariable(x); ok {
			return nil, untranslatable("%s depends on the document", name)
		}
		return string(x.ID), nil
	case types.Set:
		var out []any
		for e := range x.All() {
			j, err := jsonValue(e)
			if err != nil {
				return nil, err
			}
			out = append(out, j)
		}
		return out, nil
	}
	return nil, untranslatable("unsupported constant %T", v)
}

// What an imported ruleset knows of a document besides its fields: their names,
// and the document that is proposed.
const (
	keysAttr = "__keys__"
	nextAttr = "__next__"
)

// reserved tells whether no field of a document can have this name.
func reserved(name string) bool {
	return len(name) > 4 && strings.HasPrefix(name, "__") && strings.HasSuffix(name, "__")
}

func isKeys(n xast.IsNode) bool {
	a, ok := n.(xast.NodeTypeAccess)
	return ok && a.Value == keysAttr && isResourceVar(a.Arg)
}

// hasFields asks for the fields that names has, put together by join. It is none
// if there are no names.
func hasFields(names xast.IsNode, join func(l, r Filter) Filter, none bool) (Filter, error) {
	v, err := literal(names)
	if err != nil {
		return Filter{}, err
	}
	list, _ := v.([]any)
	out := constFilter(none)
	for _, n := range list {
		name, ok := n.(string)
		if !ok || name == "" {
			return Filter{}, untranslatable("%v isn't the name of a field", n)
		}
		out = join(out, Filter{Field: FieldPath(name), Op: "has"})
	}
	return out, nil
}

// oneOf is the filter for a field that is one of a list's values.
func oneOf(field, list xast.IsNode, shape docShape) (Filter, error) {
	v, err := literal(list)
	if err != nil {
		return Filter{}, err
	}
	vs, ok := v.([]any)
	if !ok {
		return Filter{}, untranslatable("contains needs a set")
	}
	out := constFilter(false)
	if u, ok := shape.readsUnknown(field); ok {
		for _, v := range vs {
			s, isText := v.(string)
			if !isText {
				return Filter{}, u.cannot()
			}
			f, err := compareUnknown(u, xast.NodeValue{Value: types.String(s)}, "==")
			if err != nil {
				return Filter{}, err
			}
			out = orFilter(out, f)
		}
		return out, nil
	}
	name, t, err := fieldPath(field, shape)
	if err != nil {
		return Filter{}, err
	}
	if _, ok := t.(resolved.ExtensionType); ok {
		return Filter{}, untranslatable("%s is a %s; comparisons on it are not translated", name, t)
	}
	if len(vs) == 0 {
		return out, nil
	}
	return Filter{Field: name, Op: "in", Value: vs}, nil
}
