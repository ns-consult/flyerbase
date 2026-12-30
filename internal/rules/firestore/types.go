package firestore

import (
	"fmt"
	"sort"
	"strings"
)

// Type is a Cedar type inferred from how the rules use a value. Kind is
// one of "" (not yet known), String, Number, Long, Bool, Set, Record, datetime
// and duration. A Number can have a fraction (rules.NumberAttr), as any in a
// document or claim can; a Long is a count or a whole number in the rules. Documents have no schema, so every record attribute is optional.
type Type struct {
	Kind   string           `json:"kind"`
	Elem   *Type            `json:"elem,omitempty"`
	Fields map[string]*Type `json:"fields,omitempty"`
	// Mixed is a list the rules look in for both texts and whole numbers.
	Mixed bool `json:"mixed,omitempty"`
	// Tagged is a list whose values are written as tagged texts, so texts,
	// whole numbers and other values can sit in one Cedar set.
	Tagged bool `json:"tagged,omitempty"`
	// Frac is a list the rules look in for a number that has a fraction.
	Frac bool `json:"frac,omitempty"`
}

func tString() *Type   { return &Type{Kind: "String"} }
func tLong() *Type     { return &Type{Kind: "Long"} }
func tNumber() *Type   { return &Type{Kind: "Number"} }
func tBool() *Type     { return &Type{Kind: "Bool"} }
func tDatetime() *Type { return &Type{Kind: "datetime"} }
func tDuration() *Type { return &Type{Kind: "duration"} }
func tSet(e *Type) *Type {
	if e == nil {
		e = &Type{}
	}
	return &Type{Kind: "Set", Elem: e}
}
func tRecord() *Type { return &Type{Kind: "Record", Fields: map[string]*Type{}} }

func (t *Type) String() string {
	if t == nil || t.Kind == "" {
		return "unknown"
	}
	if t.Kind == "Set" {
		if t.tagged() {
			return "Set<tagged>"
		}
		return "Set<" + t.Elem.String() + ">"
	}
	if t.Kind == "DynMap" {
		return "map"
	}
	return t.Kind
}

func (t *Type) numeric() bool { return t.Kind == "Number" || t.Kind == "Long" }

// field returns the slot for a record attribute, creating an unknown one.
func (t *Type) field(name string) *Type {
	if t.Fields == nil {
		t.Fields = map[string]*Type{}
	}
	f, ok := t.Fields[name]
	if !ok {
		f = &Type{}
		t.Fields[name] = f
	}
	return f
}

// unify makes slot agree with want. In infer mode an unknown slot takes
// want's kind; otherwise a mismatch is reported as false.
func unify(slot, want *Type, infer bool) bool {
	if slot == nil || want == nil || want.Kind == "" {
		return true
	}
	if slot.Kind == "" {
		if !infer {
			return false
		}
		slot.Kind = want.Kind
		if want.Kind == "Long" {
			slot.Kind = "Number" // what the slot holds can have a fraction
		}
		switch want.Kind {
		case "Set":
			slot.Elem = &Type{}
			slot.Mixed = want.Mixed
			slot.Tagged = want.Tagged
		case "Record":
			if slot.Fields == nil {
				slot.Fields = map[string]*Type{}
			}
		}
	}
	if slot.numeric() && want.numeric() {
		return true
	}
	if slot.Kind == "Set" && want.Kind == "Set" {
		if slot.Elem == nil {
			slot.Elem = &Type{}
		}
		if want.Elem == nil {
			want.Elem = &Type{}
		}
		if slot.tagged() || want.tagged() {
			if infer || slot.tagged() && want.tagged() || slot.Elem.Kind == "" || want.Elem.Kind == "" {
				slot.markTagged()
				want.markTagged()
				if slot.Mixed || want.Mixed || slot.Elem.Kind == "String" && want.Elem.numeric() || slot.Elem.numeric() && want.Elem.Kind == "String" {
					slot.markMixed()
					want.markMixed()
				}
				return true
			}
		}
		if infer && ((slot.Elem.Kind == "String" && want.Elem.numeric()) || (slot.Elem.numeric() && want.Elem.Kind == "String")) {
			slot.markMixed()
			want.markMixed()
			return true
		}
		return unify(slot.Elem, want.Elem, infer)
	}
	if slot.Kind != want.Kind {
		return false
	}
	return true
}

// settle gives every still-unknown slot a default: String, or a Set of
// String. Unknown values are only ever compared with each other.
func (t *Type) settle() {
	if t == nil {
		return
	}
	switch t.Kind {
	case "":
		t.Kind = "String"
	case "Set":
		if t.Elem == nil {
			t.Elem = &Type{}
		}
		if t.tagged() {
			t.Elem.Kind = "String"
			return
		}
		t.Elem.settle()
	case "Record":
		for _, f := range t.Fields {
			f.settle()
		}
	}
}

// cedarType writes the schema form of t.
func (t *Type) cedarType(indent string) string {
	switch t.Kind {
	case "Set":
		if t.tagged() {
			return "Set<" + taggedElem + ">"
		}
		if t.Elem.Kind == "Number" {
			return "Set<" + partsType + ">"
		}
		return "Set<" + t.Elem.cedarType(indent) + ">"
	case "Number":
		return numberType
	case "Record":
		return recordType(t.Fields, nil, indent)
	case "DynMap":
		return "{}"
	case "":
		return "String"
	}
	return t.Kind
}

func recordType(fields map[string]*Type, extra []string, indent string) string {
	names := make([]string, 0, len(fields))
	for n := range fields {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 && len(extra) == 0 {
		return "{}"
	}
	var b strings.Builder
	b.WriteString("{\n")
	in := indent + "  "
	for _, n := range names {
		if fields[n] != nil && fields[n].Kind == "DynMap" {
			continue
		}
		fmt.Fprintf(&b, "%s%s?: %s,\n", in, cedarString(n), fields[n].cedarType(in))
	}
	for _, e := range extra {
		fmt.Fprintf(&b, "%s%s,\n", in, e)
	}
	b.WriteString(indent + "}")
	return b.String()
}

// CedarString quotes s as a Cedar string literal.
func CedarString(s string) string { return cedarString(s) }

// cedarString quotes s as a Cedar string literal.
func cedarString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

var cedarReserved = map[string]bool{
	"true": true, "false": true, "if": true, "then": true, "else": true,
	"in": true, "like": true, "has": true, "is": true, "__cedar": true,
	"permit": true, "forbid": true, "when": true, "unless": true,
	"principal": true, "action": true, "resource": true, "context": true,
}

func isCedarIdent(s string) bool {
	if s == "" || cedarReserved[s] {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// attr is `x.name` or `x["name"]`.
func attr(x, name string) string {
	if isCedarIdent(name) {
		return x + "." + name
	}
	return x + "[" + cedarString(name) + "]"
}

// has is `x has name` or `x has "name"`.
func has(x, name string) string {
	if isCedarIdent(name) {
		return x + " has " + name
	}
	return x + " has " + cedarString(name)
}
