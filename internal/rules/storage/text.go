package storage

import (
	"errors"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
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

// separator is what split() splits at: a regular expression, as Firebase takes it.
type separator struct {
	re *regexp.Regexp
	// empty says that it also fits the empty text, such as 'x*'.
	empty bool
}

func splitter(sep string) (*separator, error) {
	tree, err := syntax.Parse(sep, syntax.Perl)
	if err != nil {
		return nil, err
	}
	re, err := regexp.Compile(sep)
	if err != nil {
		return nil, err
	}
	empty, places := fitsEmpty(tree)
	if empty && places {
		return nil, errors.New("it fits the empty text at some places only")
	}
	return &separator{re: re, empty: empty}, nil
}

// fitsEmpty says whether a pattern can fit the empty text, and whether it asks
// where in the text it is, as ^, $ and \b do.
func fitsEmpty(re *syntax.Regexp) (empty, places bool) {
	some, all := false, true
	for _, sub := range re.Sub {
		e, p := fitsEmpty(sub)
		some, all, places = some || e, all && e, places || p
	}
	switch re.Op {
	case syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true, true
	case syntax.OpEmptyMatch, syntax.OpStar, syntax.OpQuest:
		return true, places
	case syntax.OpLiteral:
		return len(re.Rune) == 0, places
	case syntax.OpRepeat:
		return re.Min == 0 || all, places
	case syntax.OpCapture, syntax.OpPlus, syntax.OpConcat:
		return all, places
	case syntax.OpAlternate:
		return some, places
	}
	return false, places
}

// split gives the parts of s as Firebase does: none that is empty at the end,
// so that 'a.' has one part and ” has none. Where the separator fits the empty
// text, that counts at the beginning and right behind another match too.
func (sep *separator) split(s string) (parts []any, err error) {
	if sep.empty {
		parts, err = sep.splitAnywhere(s)
	} else {
		from := 0
		for _, at := range sep.re.FindAllStringIndex(s, -1) {
			parts, from = append(parts, s[from:at[0]]), at[1]
		}
		parts = append(parts, s[from:])
	}
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts, err
}

// splitAnywhere splits at a separator that fits the empty text. Firebase goes
// on by one UTF-16 unit then, which cuts an emoji in two. No text here can be
// half of one, so such a text is an error.
func (sep *separator) splitAnywhere(s string) (parts []any, err error) {
	if strings.ContainsFunc(s, func(r rune) bool { return r > 0xFFFF }) {
		return nil, errNoValue
	}
	from, next := 0, 0
	for next <= len(s) {
		at := sep.re.FindStringIndex(s[next:])
		if at == nil {
			break
		}
		start, end := next+at[0], next+at[1]
		parts, from, next = append(parts, s[from:start]), end, end
		if start == end {
			_, n := utf8.DecodeRuneInString(s[end:])
			next += max(n, 1)
		}
	}
	return append(parts, s[from:]), nil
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
	parts, err := re.split(s)
	if err != nil {
		return nil, err
	}
	return parts, nil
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

// changeCase changes the letters from one to the other, which are A to Z or a
// to z. Firebase's lower() and upper() leave all others as they are, such as É.
func changeCase(s string, from, to rune) string {
	return strings.Map(func(r rune) rune {
		if r >= from && r <= to {
			return r ^ ('a' - 'A')
		}
		return r
	}, s)
}

func lowerText(v any) (any, error) {
	s, ok := textOf(v)
	if !ok {
		return nil, errNoValue
	}
	return changeCase(s, 'A', 'Z'), nil
}

func upperText(v any) (any, error) {
	s, ok := textOf(v)
	if !ok {
		return nil, errNoValue
	}
	return changeCase(s, 'a', 'z'), nil
}

func atIndex(v any, i int) (any, error) {
	xs, ok := v.([]any)
	if !ok || i < 0 || i >= len(xs) {
		return nil, errNoValue
	}
	return xs[i], nil
}
