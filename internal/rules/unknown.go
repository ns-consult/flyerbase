package rules

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// Unknown is a value in a plan's context that follows from the document, so
// that it can't be given. A policy that reads one isn't decided as if the value
// were missing. It becomes a filter, or says why it can't.
type Unknown struct {
	// Name is the place in the context, such as values.v0.
	Name string `json:"name"`
	// Field is set if the value is this field of the document, encoded as
	// the import of Firestore rules does it.
	Field string `json:"field,omitempty"`
	// Key is set if the value is whether Field is a map that has this key.
	Key string `json:"key,omitempty"`
	// MapKeys is set if the value is whether Field is one of Keys.
	MapKeys bool `json:"mapKeys,omitempty"`
	// Keys are the map keys, when MapKeys is set.
	Keys []string `json:"keys,omitempty"`
	// Why says, for any other value, what it takes to know it.
	Why string `json:"why,omitempty"`
}

// UnmarshalJSON takes the name alone, too, as services sent it before.
func (u *Unknown) UnmarshalJSON(b []byte) error {
	if json.Unmarshal(b, &u.Name) == nil {
		return nil
	}
	type plain Unknown
	return json.Unmarshal(b, (*plain)(u))
}

// unknownAttr starts the names of the resource's attributes that stand for
// unknown values while a policy is evaluated in part. No field is named so.
const unknownAttr = "\x00context."

// docShape is what a residual condition can read of the document.
type docShape struct {
	fields  resolved.RecordType
	unknown map[string]Unknown // by name
	fitted  bool
}

func shapeOf(fields resolved.RecordType, unknown []Unknown, fitted bool) docShape {
	s := docShape{fields: fields, unknown: map[string]Unknown{}, fitted: fitted}
	for _, u := range unknown {
		s.unknown[u.Name] = u
	}
	return s
}

// readsUnknown is the unknown value that n is, if it is one.
func (s docShape) readsUnknown(n xast.IsNode) (Unknown, bool) {
	a, ok := n.(xast.NodeTypeAccess)
	if !ok || !isResourceVar(a.Arg) {
		return Unknown{}, false
	}
	name, ok := strings.CutPrefix(string(a.Value), unknownAttr)
	if !ok {
		return Unknown{}, false
	}
	return s.unknown[name], true
}

// withUnknowns is p with the unknown values read from the resource, which is
// the unknown part of a plan.
func (s docShape) withUnknowns(p *xast.Policy) *xast.Policy {
	if len(s.unknown) == 0 {
		return p
	}
	cp := *p
	cp.Conditions = make([]xast.ConditionType, len(p.Conditions))
	for i, c := range p.Conditions {
		cp.Conditions[i] = xast.ConditionType{Condition: c.Condition, Body: s.replace(c.Body)}
	}
	return &cp
}

// attrOf is the resource's attribute for context.<in>.<name>, if that is unknown.
func (s docShape) attrOf(x xast.StrOpNode) (xast.StrOpNode, bool) {
	in, ok := x.Arg.(xast.NodeTypeAccess)
	if !ok {
		return x, false
	}
	v, ok := in.Arg.(xast.NodeTypeVariable)
	if !ok || v.Name != "context" {
		return x, false
	}
	name := string(in.Value) + "." + string(x.Value)
	if _, ok := s.unknown[name]; !ok {
		return x, false
	}
	return xast.StrOpNode{Arg: xast.NodeTypeVariable{Name: "resource"}, Value: types.String(unknownAttr + name)}, true
}

func (s docShape) replace(n xast.IsNode) xast.IsNode {
	two := func(b xast.BinaryNode) xast.BinaryNode {
		return xast.BinaryNode{Left: s.replace(b.Left), Right: s.replace(b.Right)}
	}
	one := func(u xast.UnaryNode) xast.UnaryNode { return xast.UnaryNode{Arg: s.replace(u.Arg)} }
	named := func(x xast.StrOpNode) xast.StrOpNode {
		if a, ok := s.attrOf(x); ok {
			return a
		}
		return xast.StrOpNode{Arg: s.replace(x.Arg), Value: x.Value}
	}
	all := func(ns []xast.IsNode) []xast.IsNode {
		out := make([]xast.IsNode, len(ns))
		for i, x := range ns {
			out[i] = s.replace(x)
		}
		return out
	}
	switch x := n.(type) {
	case xast.NodeTypeAccess:
		return xast.NodeTypeAccess{StrOpNode: named(x.StrOpNode)}
	case xast.NodeTypeHas:
		return xast.NodeTypeHas{StrOpNode: named(x.StrOpNode)}
	case xast.NodeTypeAnd:
		return xast.NodeTypeAnd{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeOr:
		return xast.NodeTypeOr{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeNot:
		return xast.NodeTypeNot{UnaryNode: one(x.UnaryNode)}
	case xast.NodeTypeNegate:
		return xast.NodeTypeNegate{UnaryNode: one(x.UnaryNode)}
	case xast.NodeTypeIsEmpty:
		return xast.NodeTypeIsEmpty{UnaryNode: one(x.UnaryNode)}
	case xast.NodeTypeEquals:
		return xast.NodeTypeEquals{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeNotEquals:
		return xast.NodeTypeNotEquals{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeLessThan:
		return xast.NodeTypeLessThan{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeLessThanOrEqual:
		return xast.NodeTypeLessThanOrEqual{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeGreaterThan:
		return xast.NodeTypeGreaterThan{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeGreaterThanOrEqual:
		return xast.NodeTypeGreaterThanOrEqual{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeIn:
		return xast.NodeTypeIn{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeHasTag:
		return xast.NodeTypeHasTag{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeGetTag:
		return xast.NodeTypeGetTag{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeAdd:
		return xast.NodeTypeAdd{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeSub:
		return xast.NodeTypeSub{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeMult:
		return xast.NodeTypeMult{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeContains:
		return xast.NodeTypeContains{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeContainsAll:
		return xast.NodeTypeContainsAll{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeContainsAny:
		return xast.NodeTypeContainsAny{BinaryNode: two(x.BinaryNode)}
	case xast.NodeTypeLike:
		return xast.NodeTypeLike{Arg: s.replace(x.Arg), Value: x.Value}
	case xast.NodeTypeIs:
		return xast.NodeTypeIs{Left: s.replace(x.Left), EntityType: x.EntityType}
	case xast.NodeTypeIsIn:
		return xast.NodeTypeIsIn{NodeTypeIs: xast.NodeTypeIs{Left: s.replace(x.Left), EntityType: x.EntityType}, Entity: s.replace(x.Entity)}
	case xast.NodeTypeIfThenElse:
		return xast.NodeTypeIfThenElse{If: s.replace(x.If), Then: s.replace(x.Then), Else: s.replace(x.Else)}
	case xast.NodeTypeExtensionCall:
		return xast.NodeTypeExtensionCall{Name: x.Name, Args: all(x.Args)}
	case xast.NodeTypeSet:
		return xast.NodeTypeSet{Elements: all(x.Elements)}
	case xast.NodeTypeRecord:
		out := make([]xast.RecordElementNode, len(x.Elements))
		for i, e := range x.Elements {
			out[i] = xast.RecordElementNode{Key: e.Key, Value: s.replace(e.Value)}
		}
		return xast.NodeTypeRecord{Elements: out}
	}
	return n // a constant or a variable
}

// typeOf is what Value a Filter with the Op "type" has for a schema's type, "" if
// none tells it. A time is saved as a text.
func typeOf(t resolved.IsType) string {
	switch t.(type) {
	case resolved.StringType, resolved.ExtensionType:
		return "string"
	case resolved.BoolType:
		return "bool"
	case resolved.SetType:
		return "list"
	case resolved.RecordType:
		return "map"
	}
	return ""
}

// mapKeyUnknown is the filter for an unknown map membership.
func mapKeyUnknown(u Unknown) (Filter, error) {
	if u.Key != "" && u.Field != "" {
		return Filter{Field: u.Field + "." + FieldPath(u.Key), Op: "has"}, nil
	}
	if u.MapKeys && u.Field != "" {
		if len(u.Keys) == 0 {
			return constFilter(false), nil
		}
		vals := make([]any, len(u.Keys))
		for i, k := range u.Keys {
			vals[i] = k
		}
		return Filter{And: []Filter{
			{Field: u.Field, Op: "type", Value: "string"},
			{Field: u.Field, Op: "in", Value: vals},
		}}, nil
	}
	return Filter{}, u.cannot()
}

// compareUnknown is the filter for `u op r`.
func compareUnknown(u Unknown, r xast.IsNode, op string) (Filter, error) {
	if op != "==" && op != "!=" || u.Field == "" {
		return Filter{}, u.cannot()
	}
	v, err := literal(r)
	if err != nil {
		return Filter{}, err
	}
	s, ok := v.(string)
	if !ok {
		return Filter{}, u.cannot()
	}
	if v, ok = decodeValue(s); !ok {
		return Filter{}, u.cannot()
	}
	eq := Filter{Field: u.Field, Op: "==", Value: v}
	if op == "!=" {
		return notFilter(eq), nil
	}
	return eq, nil
}

// kindsByStart are the types of a field by how its encoding starts.
var kindsByStart = map[string]string{"s:": "string", "n:": "number", "b:": "bool", "l:": "list", "m:": "map"}

// likeUnknown is the filter for `u like p`, which asks for the type of a field.
func likeUnknown(u Unknown, p types.Pattern) (Filter, error) {
	for start, kind := range kindsByStart {
		if u.Field != "" && p.Equal(types.NewPattern(start, types.Wildcard{})) {
			return Filter{Field: u.Field, Op: "type", Value: kind}, nil
		}
	}
	return Filter{}, u.cannot()
}

func (u Unknown) cannot() error {
	if u.Why != "" {
		return untranslatable("%s", u.Why)
	}
	if u.Field == "" {
		return untranslatable("%s depends on the document", u.Name)
	}
	return untranslatable("it does more with a document's value than compare it")
}

// decodeValue is the JSON value that the import of Firestore rules encodes as s,
// false for one that no document holds as such.
func decodeValue(s string) (any, bool) {
	if s == "null" {
		return nil, true
	}
	if len(s) < 2 {
		return nil, false
	}
	text := s[2:]
	switch s[:2] {
	case "s:":
		return text, true
	case "b:":
		return text == "true", text == "true" || text == "false"
	case "n:":
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(text, 64)
		return f, err == nil && !math.IsInf(f, 0)
	case "l:":
		var parts []string
		if !unquoteAll(text, '[', ']', &parts) {
			return nil, false
		}
		out := make([]any, len(parts))
		for i, p := range parts {
			v, ok := decodeValue(p)
			if !ok {
				return nil, false
			}
			out[i] = v
		}
		return out, true
	case "m:":
		var parts []string
		if !unquoteAll(text, '{', '}', &parts) || len(parts)%2 != 0 {
			return nil, false
		}
		out := map[string]any{}
		for i := 0; i < len(parts); i += 2 {
			v, ok := decodeValue(parts[i+1])
			if !ok {
				return nil, false
			}
			out[parts[i]] = v
		}
		return out, true
	}
	return nil, false
}

// unquoteAll reads the quoted texts between start and end, whatever separates them.
func unquoteAll(s string, start, end byte, out *[]string) bool {
	if len(s) < 2 || s[0] != start || s[len(s)-1] != end {
		return false
	}
	for s = s[1 : len(s)-1]; s != ""; {
		q, err := strconv.QuotedPrefix(s)
		if err != nil {
			return false
		}
		text, err := strconv.Unquote(q)
		if err != nil {
			return false
		}
		*out = append(*out, text)
		if s = s[len(q):]; s != "" {
			s = s[1:]
		}
	}
	return true
}

func constFilter(b bool) Filter { return Filter{Const: &b} }

func andFilter(l, r Filter) Filter {
	for _, p := range [][2]Filter{{l, r}, {r, l}} {
		if c := p[0].Const; c != nil {
			if *c {
				return p[1]
			}
			return p[0]
		}
	}
	if _, text := r.Value.(string); text && r.Op == "==" && l.Op == "type" && l.Value == "string" && l.Field == r.Field {
		return r // it says the type already
	}
	return Filter{And: []Filter{l, r}}
}

func orFilter(l, r Filter) Filter {
	for _, p := range [][2]Filter{{l, r}, {r, l}} {
		if c := p[0].Const; c != nil {
			if *c {
				return p[0]
			}
			return p[1]
		}
	}
	return Filter{Or: []Filter{l, r}}
}

func notFilter(f Filter) Filter {
	if f.Const != nil {
		return constFilter(!*f.Const)
	}
	return Filter{Not: &f}
}

// plainName is a field name that needs no quotes in a field path.
var plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// FieldPath writes the names of a field and of those around it as the field
// path that a Filter has, the way Firestore quotes them.
func FieldPath(names ...string) string {
	out := make([]string, len(names))
	for i, n := range names {
		if !plainName.MatchString(n) {
			n = "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(n) + "`"
		}
		out[i] = n
	}
	return strings.Join(out, ".")
}
