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

// kindAt is the ADR-0016 kind of the value at p, "" if JSON tells it or the
// value is a claim, a path part or a literal.
func kindAt(p LookupPart, op Op, looks lookedUp) string {
	return typeAt(p, op, looks)
}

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
func rewriteSchemaKinds(doc map[string]any, typs map[string]string, fields map[string]*Type, prefix string) map[string]any {
	if len(typs) == 0 || doc == nil {
		return doc
	}
	out := maps.Clone(doc)
	for name, ft := range fields {
		if ft == nil {
			continue
		}
		v, ok := out[name]
		if !ok || v == nil {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + path
		}
		out[name] = rewriteSchemaKind(v, typs, ft, path)
	}
	return out
}

func rewriteSchemaKind(v any, typs map[string]string, t *Type, path string) any {
	if t == nil {
		return v
	}
	switch t.Kind {
	case "String", "":
		if s, ok := v.(string); ok && notAText(typs[path]) {
			return "\x00" + typs[path] + ":" + s
		}
	case "Set":
		list, ok := v.([]any)
		if !ok {
			return v
		}
		out := make([]any, len(list))
		for i, e := range list {
			out[i] = rewriteSchemaKind(e, typs, t.Elem, path+"."+strconv.Itoa(i))
		}
		return out
	case "Record":
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		return rewriteSchemaKinds(m, typs, t.Fields, path)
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
// Only a text, or a list of texts, is looked for: a fraction in a list stays
// untranslated, as before.
func (t *translator) typedMembership(x, y *val) bool {
	if t.plain || !documentValue(x) && !documentValue(y) {
		return false
	}
	if t.operandOf(x) == nil || t.operandOf(y) == nil {
		return false
	}
	textish := func(v *val) bool {
		if v.str != nil || v.authUID || v.param != "" {
			return true
		}
		o := t.operandOf(v)
		if o == nil {
			return false
		}
		if o.Kind == "text" || o.Kind == "part" || o.Kind == "get" {
			return true
		}
		if o.Kind == "list" {
			for _, e := range o.Items {
				if e.Kind != "text" && e.Kind != "part" && e.Kind != "get" {
					return false
				}
			}
			return true
		}
		return false
	}
	return textish(x) && textish(y)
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
