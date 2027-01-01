package firestore

import (
	"encoding/base64"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// Cedar can't count, so the enforcement point does it: the
// sizes of its fields are in __sizes__, and how many different values its
// lists have in __distinct__, each by the field's name.
const (
	sizesAttr    = "__sizes__"
	distinctAttr = "__distinct__"
)

// counts are the sizes and the numbers of different values of a document's
// fields that the rules read, in __sizes__ and __distinct__.
func counts(doc map[string]any, types map[string]string, sizes, distinct []string) map[string]any {
	out := map[string]any{}
	if len(sizes) > 0 {
		m := map[string]any{}
		typed := typesByField(types)
		for _, name := range sizes {
			if name == "__doc__" {
				m[name] = len(doc)
				continue
			}
			v := doc[name]
			if tv, ok := withTypes(v, "", typed[name]); ok {
				v = tv
			}
			if n, ok := sizeOfValue(v); ok {
				m[name] = n
			}
		}
		out[sizesAttr] = m
	}
	if len(distinct) > 0 {
		m, typed := map[string]any{}, typesByField(types)
		for _, name := range distinct {
			if n, ok := distinctValues(name, doc[name], typed); ok {
				m[name] = n
			}
		}
		out[distinctAttr] = m
	}
	return out
}

// sizeOfValue is what size() is in Firestore: the characters of a text, the
// bytes of a bytes value, or the entries of a list or map. A timestamp or a
// reference has no size.
func sizeOfValue(v any) (int, bool) {
	switch v := v.(type) {
	case string:
		return utf8.RuneCountInString(v), true
	case []byte:
		return len(v), true
	case []any:
		return len(v), true
	case map[string]any:
		return len(v), true
	}
	return 0, false
}

// keysOfValue is the keys of a map, sorted, including those whose value is
// null. It is false for anything that isn't a map.
func keysOfValue(v any) ([]any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]any, len(names))
	for i, k := range names {
		out[i] = k
	}
	return out, true
}

// fieldTypes are a document's types by top-level field, and then by the path
// of the value below it.
type fieldTypes map[string]map[string]string

func typesByField(types map[string]string) fieldTypes {
	out := fieldTypes{}
	for k, t := range types {
		segs, err := query.TypePath(k)
		if err != nil || len(segs) == 0 {
			continue
		}
		if out[segs[0]] == nil {
			out[segs[0]] = map[string]string{}
		}
		out[segs[0]][valuePath(segs[1:]...)] = t
	}
	return out
}

// valuePath is a path as one text, which no other path has.
func valuePath(segs ...string) string {
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(strconv.Quote(s))
	}
	return b.String()
}

// distinctValues is how many different values the list in a field has, as
// Firestore tells values apart. It is false for what isn't a list, and for a
// list with a value that can't be told apart from others, such as NaN: such a
// value is never left out of the count.
func distinctValues(field string, v any, types fieldTypes) (int, bool) {
	list, ok := v.([]any)
	if !ok {
		return 0, false
	}
	seen := make(map[string]struct{}, len(list))
	for i, e := range list {
		if len(types[field]) > 0 {
			if e, ok = withTypes(e, valuePath(strconv.Itoa(i)), types[field]); !ok {
				return 0, false
			}
		}
		s, ok := encode(e)
		if !ok {
			return 0, false
		}
		seen[s] = struct{}{}
	}
	return len(seen), true
}

// typedText is a value that JSON holds as a text although it is none.
type typedText struct{ kind, text string }

// withTypes is v with the values that types names, by their paths, as what
// they are and not as JSON holds them. It is false for one that isn't what its
// type says.
func withTypes(v any, at string, types map[string]string) (any, bool) {
	if t, ok := types[at]; ok {
		return withType(v, t)
	}
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			var ok bool
			if out[i], ok = withTypes(e, at+valuePath(strconv.Itoa(i)), types); !ok {
				return nil, false
			}
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			var ok bool
			if out[k], ok = withTypes(e, at+valuePath(k), types); !ok {
				return nil, false
			}
		}
		return out, true
	}
	return v, true
}

func withType(v any, t string) (any, bool) {
	s, isText := v.(string)
	switch t {
	case "timestamp":
		at, err := time.Parse(time.RFC3339Nano, s)
		return at, isText && err == nil
	case "bytes":
		b, err := base64.StdEncoding.DecodeString(s)
		return b, isText && err == nil
	case "reference":
		return typedText{"reference", s}, isText
	case "double":
		if f, ok := query.ParseDouble(v); ok {
			return rules.Double(f), true
		}
		return v, !isText
	case "geopoint":
		s, ok := encode(v)
		return typedText{"geopoint", s}, ok
	}
	return nil, false
}
