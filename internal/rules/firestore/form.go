package firestore

import (
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf16"
)

// compileWhole compiles a Firestore matches() pattern so that the whole
// text has to match. The pattern is parsed on its own first: one that closes
// a group it never opened is refused, and \Q without \E ends with the pattern.
func compileWhole(pat string) (*regexp.Regexp, error) {
	re, err := syntax.Parse(pat, syntax.Perl)
	if err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + re.String() + ")$")
}

// trimText is the imported trim(). Like Firestore, it removes spaces and
// control characters up to U+0020 from both ends, and no other blanks, such as
// a non-breaking space.
func trimText(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// utf16Size is Firestore's string size: the number of UTF-16 code units.
func utf16Size(s string) int {
	return len(utf16.Encode([]rune(s)))
}
