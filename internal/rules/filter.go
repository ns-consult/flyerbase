package rules

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// Filter is a residual condition in a store-neutral form that a query
// engine can apply to documents. Exactly one of And, Or, Not, Const or
// Field is set. Field paths are dotted document paths; values are JSON
// values as stored in documents (entity references as their id).
//
// Op is one of the Data API's query operators ("==", "!=", "<", "<=", ">",
// ">=", "array-contains", "array-contains-any") or "has".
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
func filterOf(p *xast.Policy, shape resolved.RecordType) (Filter, error) {
	if _, ok := p.Resource.(xast.ScopeTypeAll); !ok {
		return Filter{}, untranslatable("the policy scopes the resource to specific entities")
	}
	var all []Filter
	for _, c := range p.Conditions {
		f, err := filterNode(c.Body, shape)
		if err != nil {
			return Filter{}, err
		}
		if c.Condition == xast.ConditionUnless {
			f = Filter{Not: &f}
		}
		all = append(all, f)
	}
	switch len(all) {
	case 0:
		t := true
		return Filter{Const: &t}, nil
	case 1:
		return all[0], nil
	}
	return Filter{And: all}, nil
}

func filterNode(n xast.IsNode, shape resolved.RecordType) (Filter, error) {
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
		return Filter{And: []Filter{l, r}}, nil
	case xast.NodeTypeOr:
		l, err := filterNode(x.Left, shape)
		if err != nil {
			return Filter{}, err
		}
		r, err := filterNode(x.Right, shape)
		if err != nil {
			return Filter{}, err
		}
		return Filter{Or: []Filter{l, r}}, nil
	case xast.NodeTypeNot:
		a, err := filterNode(x.Arg, shape)
		if err != nil {
			return Filter{}, err
		}
		return Filter{Not: &a}, nil
	case xast.NodeTypeHas:
		field, t, err := fieldPath(x.Arg, shape)
		if err != nil {
			return Filter{}, err
		}
		if _, isEnt := t.(resolved.EntityType); isEnt {
			return Filter{}, untranslatable("%s is another entity; has on it is a cross-document lookup", field)
		}
		if field != "" {
			field += "."
		}
		return Filter{Field: field + string(x.Value), Op: "has"}, nil
	case xast.NodeTypeAccess:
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
	case xast.NodeTypeContains:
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

func compare(l, r xast.IsNode, op string, shape resolved.RecordType) (Filter, error) {
	if !isResourcePath(l) {
		l, r, op = r, l, flipped[op]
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
func fieldPath(n xast.IsNode, shape resolved.RecordType) (string, resolved.IsType, error) {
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
	var t resolved.IsType = shape
	for i, s := range segs {
		rec, ok := t.(resolved.RecordType)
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
	return strings.Join(segs, "."), t, nil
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
	case types.EntityUID:
		if isResourceVar(xast.NodeValue{Value: x}) {
			return nil, untranslatable("compares the resource with itself")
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
