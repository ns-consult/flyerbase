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

// hasRecursive reports whether any segment of t is a recursive wildcard.
func (t Template) hasRecursive() bool { return t.recursives() > 0 }

// CoversGroup reports whether t opens a collection group query for group.
// Firestore allows that only for a leading recursive wildcard: a catch-all
// such as /{document=**}, a match for every collection such as
// /{path=**}/{coll}/{id}, or a match for that collection at every depth
// such as /{path=**}/feedback/{id}. A match for one place, for some
// documents of the collection, or for a collection above or below it does
// not. Collection ids may contain a dot; they are still one path segment.
func (t Template) CoversGroup(group string) bool {
	if group == "" || len(t) == 0 {
		return false
	}
	if len(t) == 1 && t[0].Recursive {
		return true
	}
	if len(t) != 3 || !t[0].Recursive {
		return false
	}
	coll, id := t[1], t[2]
	if coll.Recursive || id.Recursive || id.Var == "" {
		return false
	}
	return coll.Var != "" || coll.Lit == group
}

// recursives counts the recursive wildcards.
func (t Template) recursives() int {
	n := 0
	for _, s := range t {
		if s.Recursive {
			n++
		}
	}
	return n
}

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
// segments (rules_version 2), anywhere in the template.
func (t Template) bind(path []string) (map[string]string, bool) {
	out := map[string]string{}
	if !bindAt(t, path, out) {
		return nil, false
	}
	return out, true
}

func bindAt(t Template, path []string, out map[string]string) bool {
	if len(t) == 0 {
		return len(path) == 0
	}
	s := t[0]
	if s.Recursive {
		for n := len(path); n >= 0; n-- {
			if bindAt(t[1:], path[n:], out) {
				out[s.Var] = strings.Join(path[:n], "/")
				return true
			}
		}
		return false
	}
	if len(path) == 0 || (s.Lit != "" && s.Lit != path[0]) {
		return false
	}
	if !bindAt(t[1:], path[1:], out) {
		return false
	}
	if s.Var != "" {
		out[s.Var] = path[0]
	}
	return true
}

// constraint says a wildcard of the type's template must equal a literal
// for a policy written for another template to apply.
type constraint struct {
	Var, Lit string
}

// covers reports whether every document of type template b that also
// matches a can be identified by constraints on b's wildcards. It returns
// false when the two never overlap or when the overlap cannot be stated.
// A recursive wildcard in a matches zero or more of b's segments (including
// a recursive wildcard in b).
func covers(a, b Template) ([]constraint, bool) {
	if len(a) == 0 {
		return nil, len(b) == 0
	}
	s := a[0]
	if s.Recursive {
		if len(a) == 1 {
			return nil, true
		}
		for n := 0; n <= len(b); n++ {
			if cs, ok := covers(a[1:], b[n:]); ok {
				return cs, true
			}
		}
		return nil, false
	}
	if len(b) == 0 || b[0].Recursive {
		return nil, false
	}
	bs := b[0]
	var c *constraint
	switch {
	case s.Lit != "" && bs.Lit != "":
		if s.Lit != bs.Lit {
			return nil, false
		}
	case s.Lit != "" && bs.Var != "":
		c = &constraint{Var: bs.Var, Lit: s.Lit}
	}
	cs, ok := covers(a[1:], b[1:])
	if !ok {
		return nil, false
	}
	if c != nil {
		cs = append([]constraint{*c}, cs...)
	}
	return cs, true
}

// overlaps reports whether there exists at least one non-empty even-length
// document path that matches both templates a and b.
func overlaps(a, b Template) bool {
	type state struct {
		i, j     int
		parity   int
		nonEmpty bool
	}
	seen := map[state]bool{}
	var dfs func(state) bool
	dfs = func(st state) bool {
		if seen[st] {
			return false
		}
		seen[st] = true
		if st.i == len(a) && st.j == len(b) {
			return st.parity == 0 && st.nonEmpty
		}
		if st.i < len(a) && a[st.i].Recursive {
			if dfs(state{st.i + 1, st.j, st.parity, st.nonEmpty}) {
				return true
			}
			if st.j < len(b) && b[st.j].Recursive {
				if dfs(state{st.i, st.j + 1, st.parity, st.nonEmpty}) {
					return true
				}
				return dfs(state{st.i, st.j, 1 - st.parity, true})
			}
			if st.j < len(b) {
				return dfs(state{st.i, st.j + 1, 1 - st.parity, true})
			}
			return false
		}
		if st.j < len(b) && b[st.j].Recursive {
			if dfs(state{st.i, st.j + 1, st.parity, st.nonEmpty}) {
				return true
			}
			if st.i < len(a) {
				return dfs(state{st.i + 1, st.j, 1 - st.parity, true})
			}
			return false
		}
		if st.i < len(a) && st.j < len(b) {
			if a[st.i].Lit != "" && b[st.j].Lit != "" && a[st.i].Lit != b[st.j].Lit {
				return false
			}
			return dfs(state{st.i + 1, st.j + 1, 1 - st.parity, true})
		}
		return false
	}
	return dfs(state{})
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
