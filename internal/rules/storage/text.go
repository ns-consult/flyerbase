package storage

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf16"
)

// compileWhole compiles a matches() pattern so that the whole text has to
// match. The pattern is parsed on its own first: one that closes a group it
// never opened is refused, and \Q without \E ends with the pattern.
func compileWhole(pat string) (*regexp.Regexp, error) {
	re, err := syntax.Parse(pat, syntax.Perl)
	if err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + re.String() + ")$")
}

// splitter is what split() splits at: a regular expression, as Firebase takes it.
func splitter(sep string) (*regexp.Regexp, error) {
	if _, err := syntax.Parse(sep, syntax.Perl); err != nil {
		return nil, err
	}
	return regexp.Compile(sep)
}

// utf16Size is the size() of a text: the number of UTF-16 code units.
func utf16Size(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func textOf(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func matchesText(recv, pat any) (any, error) {
	s, ok := textOf(recv)
	p, pok := textOf(pat)
	if !ok || !pok {
		return nil, errNoValue
	}
	re, err := compileWhole(p)
	if err != nil {
		return nil, errNoValue
	}
	return re.MatchString(s), nil
}

func splitText(recv, sep any) (any, error) {
	s, ok := textOf(recv)
	p, pok := textOf(sep)
	if !ok || !pok {
		return nil, errNoValue
	}
	re, err := splitter(p)
	if err != nil {
		return nil, errNoValue
	}
	parts := re.Split(s, -1)
	out := make([]any, len(parts))
	for i, part := range parts {
		out[i] = part
	}
	return out, nil
}

func sizeOf(v any) (any, error) {
	switch x := v.(type) {
	case string:
		return int64(utf16Size(x)), nil
	case []any:
		return int64(len(x)), nil
	case map[string]any:
		return int64(len(x)), nil
	}
	return nil, errNoValue
}

func lowerText(v any) (any, error) {
	s, ok := textOf(v)
	if !ok {
		return nil, errNoValue
	}
	return strings.ToLower(s), nil
}

func upperText(v any) (any, error) {
	s, ok := textOf(v)
	if !ok {
		return nil, errNoValue
	}
	return strings.ToUpper(s), nil
}

func atIndex(v any, i int) (any, error) {
	xs, ok := v.([]any)
	if !ok || i < 0 || i >= len(xs) {
		return nil, errNoValue
	}
	return xs[i], nil
}
