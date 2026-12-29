package firestore

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
)

// compileWhole compiles a Firestore matches() pattern so that the whole
// text must match, as Firestore does. Firestore uses RE2: lookarounds,
// backreferences and other PCRE features are refused.
func compileWhole(pat string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(pat); err != nil {
		return nil, err
	}
	return regexp.Compile("^(?:" + pat + ")$")
}

// trimText removes Unicode whitespace from both ends, including
// non-breaking spaces, as the imported trim() does.
func trimText(s string) string {
	return strings.TrimFunc(s, unicode.IsSpace)
}

// utf16Size is Firestore's string size: the number of UTF-16 code units.
func utf16Size(s string) int {
	return len(utf16.Encode([]rune(s)))
}
