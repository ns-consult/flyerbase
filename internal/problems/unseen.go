package problems

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Unseen says that nobody who reads a text would see this character for what it is: a
// control character other than a line break and a tab, one that shows as nothing, or one
// that has the text around it show in another order. A model reads those all the same, so
// they could tell an agent what no person notices. What joins letters and
// emoji, or picks how an emoji looks, isn't one by itself: see Hides.
func Unseen(r rune) bool {
	switch {
	case r == '\n' || r == '\t' || r == '\u200c' || r == '\u200d':
		return false
	case unicode.IsControl(r),
		r == '\u00ad', r == '\u061c', r == '\u180e', r == '\ufeff',
		r >= '\u200b' && r <= '\u200f', r >= '\u202a' && r <= '\u202e', r >= '\u2060' && r <= '\u206f',
		r >= '\ufe00' && r <= '\ufe0d', // other forms of a character, which hardly any text asks for
		r >= '\ufff9' && r <= '\ufffb', r >= '\U000e0000' && r <= '\U000e0fff':
		return true
	}
	return false
}

// joins finds what picks how the character before it looks, and what joins that to the
// next one. In real text there is at most one of each at a time, in that order. A longer
// row of them shows as nothing, and can spell something out.
var joins = regexp.MustCompile(`[\x{fe0e}\x{fe0f}\x{200c}\x{200d}]+`)

func row(s string) bool {
	rs := []rune(s)
	joiner := func(r rune) bool { return r == '\u200c' || r == '\u200d' }
	return len(rs) > 2 || len(rs) == 2 && (joiner(rs[0]) || !joiner(rs[1]))
}

// Hides says that there is something in a text that nobody would see.
func Hides(s string) bool {
	return strings.ContainsFunc(s, Unseen) || slices.ContainsFunc(joins.FindAllString(s, -1), row)
}

// Seen is a text without what nobody would see in it. The two line breaks that few
// programs show as such become ones that all do.
func Seen(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\u2028', r == '\u2029':
			return '\n'
		case Unseen(r):
			return -1
		}
		return r
	}, s)
	return joins.ReplaceAllStringFunc(s, func(j string) string {
		if row(j) {
			return ""
		}
		return j
	})
}
