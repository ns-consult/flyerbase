package firestore

import (
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// taggedElem is the Cedar type of one value in a list that holds texts and
// whole numbers together, or numbers beside other values. The enforcement
// point writes each value as a tagged text so 7 and "7" stay distinct, and
// 7.0 equals 7.
const taggedElem = `{"v": String}`

func tTagged() *Type {
	return &Type{Kind: "Set", Elem: tString(), Tagged: true}
}

func (t *Type) tagged() bool {
	return t != nil && t.Kind == "Set" && (t.Tagged || t.Mixed)
}

func fractionalLit(v *val) bool {
	if v == nil || v.num == nil {
		return false
	}
	if _, isInt := v.num.(int64); isInt {
		return false
	}
	if d, ok := v.num.(rules.Double); ok {
		f := float64(d)
		return f != float64(int64(f))
	}
	return true
}

func (t *Type) markTagged() {
	if t == nil || t.Kind != "Set" {
		return
	}
	t.Tagged = true
	if t.Elem == nil {
		t.Elem = tString()
	} else if t.Elem.Kind == "" || t.Elem.numeric() {
		t.Elem.Kind = "String"
	}
}

func (t *Type) markMixed() {
	if t == nil || t.Kind != "Set" {
		return
	}
	t.Mixed = true
	t.Tagged = true
	if t.Elem == nil {
		t.Elem = &Type{}
	}
	t.Elem.Kind = "String"
}

func taggedRecord(v any) (map[string]any, bool) {
	s, ok := encode(v)
	if !ok {
		return nil, false
	}
	return map[string]any{"v": s}, true
}

func taggedList(list []any) ([]any, bool) {
	out := make([]any, 0, len(list))
	for _, e := range list {
		rec, ok := taggedRecord(e)
		if !ok {
			return nil, false
		}
		out = append(out, rec)
	}
	return out, true
}

func cedarTagged(s string) string {
	return `{"v": ` + cedarString(s) + `}`
}

func needleSource(x *val) *LookupPart {
	if p, ok := fieldPart(x); ok {
		return &p
	}
	if x.lookField != nil {
		p := *x.lookField
		p.Sub = append([]string{}, p.Sub...)
		return &p
	}
	if x.authUID {
		return &LookupPart{Auth: "uid"}
	}
	if x.param != "" {
		return &LookupPart{Param: x.param}
	}
	return x.source()
}

// listNeedle is Cedar for looking x up in a tagged list.
func (t *translator) listNeedle(x *val) (cedar string, guards []string, ok bool) {
	if x.str != nil {
		s, ok := encode(*x.str)
		if !ok {
			return "", nil, false
		}
		return cedarTagged(s), x.guards, true
	}
	if x.num != nil {
		s, ok := encode(x.num)
		if !ok {
			return "", nil, false
		}
		return cedarTagged(s), x.guards, true
	}
	if x.k == kExpr && x.t.Kind == "Bool" && (x.cedar == "true" || x.cedar == "false") {
		s, ok := encode(x.cedar == "true")
		if !ok {
			return "", nil, false
		}
		return cedarTagged(s), x.guards, true
	}
	if src := needleSource(x); src != nil && x.k == kExpr && !x.computed {
		kind := "tag"
		if x.t.numeric() {
			kind = "tagNum"
		}
		v := t.value(ValueInfo{Kind: kind, Parts: []LookupPart{*src}})
		guards := v.guards
		// A tagged needle is read from the raw value. An unknown field type
		// must not require the shaped attribute, which drops numbers.
		if x.t != nil && x.t.Kind != "" {
			guards = appendGuards(x.guards, v.guards...)
		}
		return `{"v": ` + v.cedar + `}`, guards, true
	}
	return "", nil, false
}

func stringListKeepExtras(list []any) ([]any, bool) {
	out := make([]any, len(list))
	copy(out, list)
	for i, e := range out {
		if _, ok := e.(string); ok {
			continue
		}
		s, ok := encode(e)
		if !ok {
			return nil, false
		}
		out[i] = otherListValue + s
	}
	return out, true
}

func encodeNumberOnly(v any) (any, bool) {
	switch v.(type) {
	case string, bool, []any, map[string]any, nil:
		return nil, false
	}
	return encode(v)
}

// taggedSet is Cedar for a list whose values are tagged records.
func (t *translator) taggedSet(v *val) (string, []string, bool) {
	if len(v.listElems) == 0 && v.cedar == "[]" {
		return "[]", v.guards, true
	}
	if len(v.listElems) > 0 {
		parts := make([]string, 0, len(v.listElems))
		guards := append([]string{}, v.guards...)
		for _, el := range v.listElems {
			needle, g, ok := t.listNeedle(el)
			if !ok {
				return "", nil, false
			}
			parts = append(parts, needle)
			guards = appendGuards(guards, g...)
		}
		if v.t != nil {
			v.t.markTagged()
		}
		return "[" + strings.Join(parts, ", ") + "]", guards, true
	}
	if v.t != nil && v.t.tagged() {
		return v.cedar, v.guards, true
	}
	return "", nil, false
}

func (t *translator) withMapKeys(x, y, v *val) *val {
	if x.t.Kind != "" && x.t.Kind != "String" && !x.t.numeric() && !x.authUID && x.param == "" {
		return v
	}
	src := needleSource(y)
	if src == nil {
		return v
	}
	needle := needleSource(x)
	if needle == nil && x.str == nil {
		return v
	}
	parts := []LookupPart{}
	if x.str != nil {
		parts = append(parts, LookupPart{Lit: *x.str})
	} else {
		parts = append(parts, *needle)
	}
	parts = append(parts, *src)
	mk := t.value(ValueInfo{Kind: "mapKey", Parts: parts})
	mapThere := and(mk.guards...)
	pos := or(paren(whole(v, false)), paren(and(mapThere, mk.cedar)))
	neg := and(mapThere, "!("+mk.cedar+")", paren("!("+paren(whole(v, false))+")"))
	return boolPair(pos, neg)
}

func (t *translator) listCall(out *val) *val {
	return out
}
