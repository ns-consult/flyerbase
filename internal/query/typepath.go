package query

import "strings"

// TypePath parses a type map key (ADR-0016): a field path in Firestore's
// syntax, where an array position may also be a bare number (log.1).
func TypePath(k string) ([]string, error) {
	return FieldPath(quoteNumbers(k))
}

// quoteNumbers backtick-quotes bare numeric segments outside backticks.
func quoteNumbers(k string) string {
	var b strings.Builder
	seg := strings.Builder{}
	quoted, inTick := false, false
	flush := func() {
		x := seg.String()
		if !quoted && x != "" && strings.Trim(x, "0123456789") == "" {
			x = "`" + x + "`"
		}
		b.WriteString(x)
		seg.Reset()
		quoted = false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case inTick && c == '\\' && i+1 < len(k):
			seg.WriteByte(c)
			i++
			seg.WriteByte(k[i])
			continue
		case c == '`':
			inTick = !inTick
			quoted = true
		case c == '.' && !inTick:
			flush()
			b.WriteByte('.')
			continue
		}
		seg.WriteByte(c)
	}
	flush()
	return b.String()
}

// typeKey is a query field's key in a document's type map.
func typeKey(field string) string {
	segs, err := FieldPath(field)
	if err != nil {
		return ""
	}
	return FormatTypePath(segs)
}

// FormatTypePath is the canonical type map key (ADR-0016) for segments:
// Firestore's field path syntax, with array positions as bare numbers.
func FormatTypePath(segs []string) string {
	parts := make([]string, len(segs))
	for i, s := range segs {
		if s != "" && strings.Trim(s, "0123456789") == "" {
			parts[i] = s
		} else {
			parts[i] = FormatFieldPath([]string{s})
		}
	}
	return strings.Join(parts, ".")
}
