package firestore

import (
	"encoding/json"
	"slices"
	"unicode/utf16"
)

// Cedar can't read one entry of a list, and its sets have no order. So the
// enforcement point reads it, as it reads what a map.get() gives: the entry's kind
// stays what it is, and a position that isn't there is an error, also under !.

// isEntry tells whether v is an entry of a list, or something inside of one.
func isEntry(v *val) bool {
	return v.k == kGetVal && slices.ContainsFunc(v.operand.Get, func(g GetOp) bool { return g.Entry })
}

// then is v with one more step.
func (v *val) then(g GetOp) *val {
	o := *v.operand
	o.Get = append(slices.Clone(o.Get), g)
	out := *v
	out.operand = &o
	return &out
}

// entryAt is the entry of the list base that g says, or a character of a text.
func (t *translator) entryAt(base *val, g GetOp) *val {
	p, ok := t.listOf(base)
	if !ok {
		fail("index of %s: only entries of a list in a document, a claim or what get() finds are translated", base.describe())
	}
	return &val{k: kGetVal, operand: &Operand{Kind: "get", Part: &p, Get: []GetOp{g}}, needsDoc: base.needsDoc, t: &Type{}}
}

// listOf is where the enforcement point finds the list v: a field or a claim.
func (t *translator) listOf(v *val) (LookupPart, bool) {
	if v.dyn != nil || v.k != kExpr || v.docRoot != "" || v.tokenRoot {
		return LookupPart{}, false
	}
	return t.getPart(v)
}

// isLast tells whether x is list[list.size() - 1] for the one list base.
func (t *translator) isLast(x *Index, base *val, en *env) bool {
	e, een := t.behind(x.Index, en)
	minus, ok := e.(*Binary)
	if !ok || minus.Op != "-" || t.val(minus.Y, een).num != any(int64(1)) {
		return false
	}
	e, een = t.behind(minus.X, een)
	size, ok := e.(*Call)
	if !ok || len(size.Args) != 0 {
		return false
	}
	m, ok := size.Fn.(*Member)
	if !ok || m.Name != "size" {
		return false
	}
	p, ok1 := t.listOf(base)
	q, ok2 := t.listOf(t.val(m.X, een))
	a, _ := json.Marshal(p)
	b, _ := json.Marshal(q)
	return ok1 && ok2 && string(a) == string(b)
}

// entryOf is the entry of the list v at i, or the last one, and where it is. A
// text has characters instead: plain says that v isn't a value of another kind
// that JSON holds as a text.
func entryOf(v any, i int64, last, plain bool) (any, int64, bool) {
	var units []uint16
	var n int64
	list, isList := v.([]any)
	if s, isText := v.(string); isText && plain {
		units = utf16.Encode([]rune(s))
		n = int64(len(units))
	} else if isList {
		n = int64(len(list))
	}
	if last {
		i = n - 1
	}
	if i < 0 || i >= n {
		return nil, 0, false
	}
	if isList {
		return list[i], i, true
	}
	return fromUTF16(units[i : i+1]), i, true
}
