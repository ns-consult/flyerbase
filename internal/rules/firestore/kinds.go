package firestore

import (
	"maps"
	"strconv"
	"strings"
)

// Firestore keeps a timestamp, bytes and a reference apart from a text, even
// when JSON holds all of them as texts. The type map beside a document
// (ADR-0016) says which is which. A document written without kinds has only
// texts; where a rule needs a time, a text in the usual form still counts.

// typedAt is the value at p as its kind, not as JSON holds it. It is false
// when the value is missing or is not what its kind says.
func typedAt(p LookupPart, params map[string]any, op Op, looks lookedUp) (any, bool) {
	v, found, _ := valueAt(p, params, op, looks.docs)
	if !found {
		return nil, false
	}
	at := p.Sub
	if p.Field != "" {
		at = append([]string{p.Field}, p.Sub...)
	}
	return withTypes(v, valuePath(at...), typesAt(p, op, looks))
}

// notAText tells whether kind is a timestamp, bytes or a reference: JSON
// holds each as a text, and Firestore does not.
func notAText(kind string) bool {
	return kind == "timestamp" || kind == "bytes" || kind == "reference"
}

// rewriteSchemaKinds is doc with a timestamp, bytes or a reference, where the
// rules take a text, as a text that equals none of the document's texts. A
// field the rules take as a time keeps its RFC 3339 text.
func rewriteSchemaKinds(doc map[string]any, typs map[string]string, fields map[string]*Type, prefix []string) map[string]any {
	if len(typs) == 0 || doc == nil {
		return doc
	}
	byPath := typesByPath(typs)
	return rewriteSchemaKindsAt(doc, byPath, fields, prefix)
}

func rewriteSchemaKindsAt(doc map[string]any, byPath map[string]string, fields map[string]*Type, prefix []string) map[string]any {
	out := maps.Clone(doc)
	for name, ft := range fields {
		if ft == nil {
			continue
		}
		v, ok := out[name]
		if !ok || v == nil {
			continue
		}
		out[name] = rewriteSchemaKind(v, byPath, ft, append(append([]string{}, prefix...), name))
	}
	return out
}

func rewriteSchemaKind(v any, byPath map[string]string, t *Type, path []string) any {
	if t == nil {
		return v
	}
	switch t.Kind {
	case "String", "":
		if s, ok := v.(string); ok && notAText(byPath[valuePath(path...)]) {
			return "\x00" + byPath[valuePath(path...)] + ":" + s
		}
	case "Set":
		list, ok := v.([]any)
		if !ok {
			return v
		}
		out := make([]any, len(list))
		for i, e := range list {
			out[i] = rewriteSchemaKind(e, byPath, t.Elem, append(append([]string{}, path...), strconv.Itoa(i)))
		}
		return out
	case "Record":
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		return rewriteSchemaKindsAt(m, byPath, t.Fields, path)
	}
	return v
}

// pathKindError tells whether a value of this kind cannot be a part of a
// document path. A timestamp or bytes is an error; a text of the same
// letters names a document.
func pathKindError(kind string) bool {
	return kind == "timestamp" || kind == "bytes"
}

// documentValue tells whether x is a value of a stored or proposed document,
// of one that get() or getAfter() finds, or of map.get() on one of those.
func documentValue(x *val) bool {
	if x == nil {
		return false
	}
	if x.k == kGetVal || withDefault(x) {
		return true
	}
	if x.lookField != nil {
		return true
	}
	if x.claim != "" || isClaim(x) {
		return false
	}
	p, ok := fieldPart(x)
	return ok && p.Claim == ""
}

// typedMembership tells whether in/hasAny/hasAll/hasOnly should look at kinds.
// A document field in a list of texts, a text in a document list, and
// hasAny/hasAll/hasOnly of a document list with a list of texts. A field in a
// claim list keeps the translation it had, so a mixed claim still matches.
func (t *translator) typedMembership(x, y *val) bool {
	if t.plain {
		return false
	}
	listOfTexts := func(v *val) bool {
		o := t.operandOf(v)
		if o == nil || o.Kind != "list" {
			return false
		}
		for _, e := range o.Items {
			if e.Kind != "text" {
				return false
			}
		}
		return true
	}
	textNeedle := func(v *val) bool {
		return v.str != nil || v.authUID || v.param != ""
	}
	if documentValue(x) && listOfTexts(y) && t.operandOf(x) != nil {
		return true
	}
	if documentValue(y) && textNeedle(x) && t.operandOf(y) != nil {
		return true
	}
	return documentValue(x) && documentValue(y) && t.operandOf(x) != nil && t.operandOf(y) != nil
}

// isByKind asks the enforcement point what kind x is. During a list plan the
// document is not known yet, so plain is the check Cedar can make; each
// document is held against the typed answer afterwards.
func (t *translator) isByKind(x *val, name string, plain *val) *val {
	o := t.operandOf(x)
	if o == nil {
		if plain != nil {
			return plain
		}
		fail("%s is %s", x.describe(), name)
	}
	names := []string{name}
	if name == "number" {
		names = []string{"int", "float"}
	}
	v := t.value(ValueInfo{Kind: "type", Sides: []Operand{*o}})
	g := and(v.guards...)
	var is []string
	for _, n := range names {
		is = append(is, v.cedar+" == "+cedarString(n))
	}
	one := paren(strings.Join(is, " || "))
	yes, no := and(g, one), and(g, "!"+one)
	if plain != nil && t.listing {
		yes = "(if " + g + " then " + one + " else " + whole(plain, false) + ")"
		no = "(if " + g + " then !" + one + " else " + whole(plain, true) + ")"
	}
	return withNeeds(boolPair(yes, no), x)
}
