package job

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func firstOf(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// list joins names for a sentence.
func list(xs []string) string {
	if n := len(xs) - 1; n > 0 {
		return strings.Join(xs[:n], ", ") + " and " + xs[n]
	}
	return strings.Join(xs, "")
}

// cut is the start of a text, on one line, with at most so many characters and none that
// only a terminal would act on. It ends at a word.
func cut(text string, most int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.Join(strings.Fields(text), " "))
	r := []rune(text)
	if len(r) <= most {
		return text
	}
	text = string(r[:most-1])
	if i := strings.LastIndexByte(text, ' '); i > 0 && r[most-1] != ' ' {
		text = text[:i]
	}
	return strings.TrimRight(text, " ,;:.") + "…"
}

// wrap makes one paragraph of a text, with lines of at most this many characters
// where its words allow it.
func wrap(text string, width int) string {
	var b strings.Builder
	n := 0
	for word := range strings.FieldsSeq(text) {
		w := utf8.RuneCountInString(word)
		switch {
		case n == 0:
		case n+1+w > width:
			b.WriteByte('\n')
			n = 0
		default:
			b.WriteByte(' ')
			n++
		}
		b.WriteString(word)
		n += w
	}
	return b.String()
}
