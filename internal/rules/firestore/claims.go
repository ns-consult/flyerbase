package firestore

import (
	"crypto/rand"
	"slices"
	"strconv"
	"strings"
)

// A claim can have any form, whatever the rules expect. The enforcement point
// gives the principal only what fits (ShapeToken), so an expression that reads
// another claim fails by itself, like one on a missing claim. Where Firestore has
// an answer for a claim of another form, the rules read what it is from its
// encoding in context.values.

// kindPrefix is how encode starts the values of a type, "" for a type that no
// claim has.
func kindPrefix(t *Type) string {
	switch t.Kind {
	case "String", "":
		return "s:"
	case "Number", "Long":
		return "n:"
	case "Bool":
		return "b:"
	case "Set":
		return "l:"
	case "Record":
		return "m:"
	}
	return ""
}

// claimIs says in Cedar that claim c is there, and that it is a value of type
// ty, null or not.
func (t *translator) claimIs(c *val, ty *Type) (there, fits string) {
	j, _ := t.jsonOf(c)
	there, fits = and(append(append([]string{}, c.parentGuards...), j.guards...)...), "false"
	if p := kindPrefix(ty); p != "" {
		fits = j.cedar + ` like "` + p + `*"`
	}
	return there, fits
}

// compareClaim compares claim c with something else, o, by eq and ne, which
// need a claim of o's type. One of another form isn't equal to o.
func (t *translator) compareClaim(c, o, eq, ne *val, op string) *val {
	there, fits := t.claimIs(c, o.t)
	pos := whole(eq, false)
	neg := and(append(append([]string{}, o.guards...), there, paren("!("+fits+") || "+whole(ne, false)))...)
	if op == "==" {
		return boolPair(pos, neg)
	}
	return boolPair(neg, pos)
}

// claimInList is v, claim c in list l, with a no for a claim of another form
// than the list's values, and so a yes for its opposite.
func (t *translator) claimInList(c, l, v *val) *val {
	there, fits := t.claimIs(c, l.t.Elem)
	return boolPair(whole(v, false), and(append(append([]string{}, l.guards...), there, paren("!("+fits+") || "+whole(v, true)))...))
}

// claimIsType is `claim is name` for the types that a claim can have.
func (t *translator) claimIsType(c *val, name string, want *Type) *val {
	there, fits := t.claimIs(c, want)
	if name == "int" || name == "float" {
		n := t.isNumeric(c, name)
		return boolPair(whole(n, false), and(there, paren("!("+fits+") || "+whole(n, true))))
	}
	return boolPair(and(there, fits), and(there, "!("+fits+")"))
}

// otherListValue starts the text that stands for a value of a list of texts
// that is no text itself. Nobody outside this process knows it, so no document
// and no claim can hold such a text.
var otherListValue = "other:" + rand.Text() + ":"

// ShapeToken is request.auth.token as the rules' schema wants it. A claim of
// another form is left out, so an expression that reads it fails closed. In a
// list where the rules expect texts, the other values stay as texts that equal
// only the same value. A manifest from before it knew the claims leaves the token
// as it is.
func (m *Manifest) ShapeToken(token map[string]any) map[string]any {
	if m == nil || m.Token == nil || token == nil {
		return token
	}
	return shapeClaims(token, m.Token)
}

func shapeClaims(claims map[string]any, fields map[string]*Type) map[string]any {
	out := map[string]any{}
	for name, ft := range fields {
		if ft != nil && ft.Kind == "DynMap" {
			continue
		}
		if v, ok := shapeClaim(claims[name], ft); ok {
			out[name] = v
		}
	}
	return out
}

func shapeClaim(v any, t *Type) (any, bool) {
	switch t.Kind {
	case "Record":
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		return shapeClaims(m, t.Fields), true
	case "datetime":
		return nil, false // a claim is never a timestamp, also if its text looks like one
	case "Set":
		list, ok := v.([]any)
		if !ok || t.Elem.Kind != "String" {
			return shape(v, t)
		}
		out := slices.Clone(list)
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
	return shape(v, t)
}

// DecodeListElem is a list value as ShapeToken wrote it: a text, or a value
// of another kind that a list of texts keeps as a text of its own.
func DecodeListElem(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	enc, ok := strings.CutPrefix(s, otherListValue)
	if !ok {
		return s
	}
	if d, ok := decode(enc); ok {
		return d
	}
	return s
}

func decode(s string) (any, bool) {
	switch {
	case s == "null":
		return nil, true
	case strings.HasPrefix(s, "s:"):
		return s[2:], true
	case s == "b:true":
		return true, true
	case s == "b:false":
		return false, true
	case strings.HasPrefix(s, "n:"):
		n := s[2:]
		if i, err := strconv.ParseInt(n, 10, 64); err == nil {
			return i, true
		}
		f, err := strconv.ParseFloat(n, 64)
		return f, err == nil
	}
	return nil, false
}

// hasClaim says in Cedar that claim c is there, whatever it is.
func (t *translator) hasClaim(c *val) string {
	j, _ := t.jsonOf(c)
	return and(j.guards...)
}
