package firestore

import (
	"strings"
	"unicode"
)

// Template is a document path pattern relative to /databases/{db}/documents.
type Template []Seg

func (t Template) String() string {
	parts := make([]string, len(t))
	for i, s := range t {
		parts[i] = s.String()
	}
	return strings.Join(parts, "/")
}

// key identifies a template regardless of wildcard names.
func (t Template) key() string {
	parts := make([]string, len(t))
	for i, s := range t {
		switch {
		case s.Recursive:
			parts[i] = "{**}"
		case s.Var != "":
			parts[i] = "{}"
		default:
			parts[i] = s.Lit
		}
	}
	return strings.Join(parts, "/")
}

func (t Template) recursive() bool { return len(t) > 0 && t[len(t)-1].Recursive }

// literals counts literal segments, for picking the most specific template.
func (t Template) literals() int {
	n := 0
	for _, s := range t {
		if s.Lit != "" {
			n++
		}
	}
	return n
}

// ParseTemplate parses "users/{uid}/posts/{post=**}".
func ParseTemplate(s string) Template {
	var t Template
	for _, p := range strings.Split(strings.Trim(s, "/"), "/") {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			inner := p[1 : len(p)-1]
			if name, ok := strings.CutSuffix(inner, "=**"); ok {
				t = append(t, Seg{Var: name, Recursive: true})
			} else {
				t = append(t, Seg{Var: inner})
			}
			continue
		}
		t = append(t, Seg{Lit: p})
	}
	return t
}

// bind matches a concrete document path against t and returns the
// wildcard values, or false. A recursive wildcard matches zero or more
// segments (rules_version 2) and must be last.
func (t Template) bind(path []string) (map[string]string, bool) {
	out := map[string]string{}
	for i, s := range t {
		if s.Recursive {
			if i != len(t)-1 {
				return nil, false
			}
			out[s.Var] = strings.Join(path[i:], "/")
			return out, true
		}
		if i >= len(path) {
			return nil, false
		}
		switch {
		case s.Var != "":
			out[s.Var] = path[i]
		case s.Lit != path[i]:
			return nil, false
		}
	}
	if len(path) != len(t) {
		return nil, false
	}
	return out, true
}

// constraint says a wildcard of the type's template must equal a literal
// for a policy written for another template to apply.
type constraint struct {
	Var, Lit string
}

// covers reports whether every document of type template b that also
// matches a can be identified by constraints on b's wildcards. It returns
// false when the two never overlap or when the overlap cannot be stated.
func covers(a, b Template) ([]constraint, bool) {
	var cs []constraint
	j := 0
	for i, s := range a {
		if s.Recursive {
			if i != len(a)-1 {
				return nil, false
			}
			return cs, true // matches the rest of b, recursive or not
		}
		if j >= len(b) {
			return nil, false
		}
		bs := b[j]
		if bs.Recursive {
			return nil, false // b goes deeper than a can state
		}
		switch {
		case s.Lit != "" && bs.Lit != "":
			if s.Lit != bs.Lit {
				return nil, false
			}
		case s.Lit != "" && bs.Var != "":
			cs = append(cs, constraint{Var: bs.Var, Lit: s.Lit})
		}
		j++
	}
	if j != len(b) {
		return nil, false
	}
	return cs, true
}

// typeName derives a Cedar entity type name from a template:
// users/{u}/posts/{p} becomes Users_Posts, {document=**} AnyDocument.
func typeName(t Template) string {
	var parts []string
	for _, s := range t {
		if s.Lit != "" {
			parts = append(parts, pascal(s.Lit))
		}
	}
	if len(parts) == 0 {
		return "AnyDocument"
	}
	if t.recursive() {
		parts = append(parts, "Any")
	}
	if t[0].Lit == "" {
		parts = append([]string{"Any"}, parts...)
	}
	return strings.Join(parts, "_")
}

func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if (!unicode.IsLetter(r) && !unicode.IsDigit(r)) || r > unicode.MaxASCII {
			up = true
			continue
		}
		if up {
			b.WriteRune(unicode.ToUpper(r))
			up = false
		} else {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" || unicode.IsDigit(rune(out[0])) {
		out = "C" + out
	}
	return out
}
