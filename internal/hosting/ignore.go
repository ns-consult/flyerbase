package hosting

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// defaultIgnore is what Firebase documents as left out of a deploy when a
// firebase.json has no ignore list. Scan leaves hidden files out anyway.
var defaultIgnore = []string{"firebase.json", "**/.*", "**/node_modules/**"}

// maxIgnore bounds the patterns of an ignore list, with each {a,b} written
// out.
const maxIgnore = 1000

// Ignore is the files that a firebase.json keeps out of a deploy. The nil
// Ignore keeps none out.
type Ignore struct{ res []*regexp.Regexp }

// ParseIgnore reads the ignore list of a firebase.json's hosting section, or
// Firebase's defaults if it has none. A site config of our own has no such
// list, so it keeps nothing out.
//
// The patterns match as in Firebase's own command: against the whole path
// below the directory, so *.map is only the ones at the top and **/*.map all
// of them. There are two differences, both for patterns that keep nothing out
// there: the name of a directory stands for all that is in it, and a leading /
// is the top of the directory. What can't be followed is an error.
func ParseIgnore(raw []byte) (*Ignore, error) {
	var config struct {
		Hosting *struct {
			Ignore json.RawMessage `json:"ignore"`
		} `json:"hosting"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("%w: site config: %w", ErrInvalid, err)
	}
	if config.Hosting == nil {
		return nil, nil
	}
	patterns := defaultIgnore
	if list := config.Hosting.Ignore; len(list) > 0 && string(list) != "null" {
		patterns = nil
		if err := json.Unmarshal(list, &patterns); err != nil {
			return nil, fmt.Errorf("%w: ignore must be a list of patterns", ErrInvalid)
		}
	}
	ig := &Ignore{}
	for i, p := range patterns {
		all, err := braces(p)
		if err == nil && len(ig.res)+len(all) > maxIgnore {
			err = fmt.Errorf("more than %d patterns", maxIgnore)
		}
		for _, one := range all {
			if err != nil {
				break
			}
			var re *regexp.Regexp
			if re, err = ignorePattern(one); err == nil {
				ig.res = append(ig.res, re)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: ignore[%d]: %q: %w", ErrInvalid, i, p, err)
		}
	}
	return ig, nil
}

// match says if the list names the file with a URL path such as /a/b.html.
func (ig *Ignore) match(urlPath string) bool {
	if ig == nil {
		return false
	}
	for _, re := range ig.res {
		if re.MatchString(urlPath) {
			return true
		}
	}
	return false
}

// braces writes out each {a,b} of a pattern, also one in another.
func braces(p string) ([]string, error) {
	open, depth := -1, 0
	var cuts []int // where the commas of the first {} are
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case '{':
			if depth == 0 {
				open = i
			}
			depth++
		case ',':
			if depth == 1 {
				cuts = append(cuts, i)
			}
		case '}':
			if depth == 0 {
				return nil, errors.New("} without a {")
			}
			if depth--; depth > 0 {
				continue
			}
			if len(cuts) == 0 {
				return nil, errors.New("only {a,b} is supported in braces")
			}
			rest, err := braces(p[i+1:])
			if err != nil {
				return nil, err
			}
			var out []string
			from := open + 1
			for _, to := range append(cuts, i) {
				alternatives, err := braces(p[from:to])
				if err != nil {
					return nil, err
				}
				from = to + 1
				if len(out)+len(alternatives)*len(rest) > maxIgnore {
					return nil, fmt.Errorf("stands for more than %d patterns", maxIgnore)
				}
				for _, a := range alternatives {
					for _, r := range rest {
						out = append(out, p[:open]+a+r)
					}
				}
			}
			return out, nil
		}
	}
	if depth > 0 {
		return nil, errors.New("{ without a }")
	}
	return []string{p}, nil
}

// ignorePattern translates a pattern without braces for URL paths.
func ignorePattern(p string) (*regexp.Regexp, error) {
	if strings.HasPrefix(p, "!") {
		return nil, errors.New("a pattern that starts with ! is not supported")
	}
	p = strings.TrimPrefix(strings.TrimPrefix(p, "./"), "/")
	p, dir := strings.CutSuffix(p, "/")
	var b strings.Builder
	b.WriteString("(?s)^")
	named := false // the last segment is a name, not a wildcard
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		switch seg {
		case "", ".", "..":
			return nil, errors.New("a path with an empty, . or .. part is not supported")
		case "**":
			named, dir = false, dir && i < len(segs)-1
			switch {
			case i < len(segs)-1:
				b.WriteString("(?:/[^/]+)*")
			case i == 0:
				b.WriteString("/.+")
			default: // a/** is a file a too
				b.WriteString("(?:/.+)?")
			}
			continue
		}
		expr, literal, err := ignoreSegment(seg)
		if err != nil {
			return nil, err
		}
		named = literal
		b.WriteString("/" + expr)
	}
	switch {
	case dir:
		b.WriteString("/.+")
	case named:
		b.WriteString("(?:/.+)?")
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ignoreSegment translates what is between two slashes, and says if it is a
// name with no wildcard.
func ignoreSegment(seg string) (string, bool, error) {
	var b strings.Builder
	literal, group := true, false
	rs := []rune(seg)
	for i := 0; i < len(rs); i++ {
		next := rune(0)
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		switch c := rs[i]; {
		case c == '\\':
			if next == 0 {
				return "", false, errors.New(`a \ at the end of a name is not supported`)
			}
			b.WriteString(regexp.QuoteMeta(string(next)))
			i++
		case c == '@' && next == '(' && !group:
			b.WriteString("(?:")
			literal, group = false, true
			i++
		case strings.ContainsRune("@!+*?", c) && next == '(':
			return "", false, fmt.Errorf("%c( is not supported here", c)
		case c == '|' && group:
			b.WriteString("|")
		case c == ')' && group:
			b.WriteString(")")
			group = false
		case c == '*':
			b.WriteString("[^/]*")
			literal = false
		case c == '?':
			b.WriteString("[^/]")
			literal = false
		case c == '[':
			set, n, err := ignoreSet(rs[i+1:])
			if err != nil {
				return "", false, err
			}
			b.WriteString(set)
			literal = false
			i += n
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if group {
		return "", false, errors.New("@( without a )")
	}
	return b.String(), literal, nil
}

// ignoreSet translates [abc], [a-z] or [!a] from what follows the [, and says
// how much of it that took.
func ignoreSet(rs []rune) (string, int, error) {
	var b strings.Builder
	b.WriteString("[")
	i := 0
	if len(rs) > 0 && (rs[0] == '!' || rs[0] == '^') {
		b.WriteString("^/")
		i++
	}
	for first := i; i < len(rs); i++ {
		switch c := rs[i]; {
		case c == ']' && i > first:
			b.WriteString("]")
			if _, err := regexp.Compile(b.String()); err != nil {
				return "", 0, errors.New("a [ ] with such a range is not supported")
			}
			return b.String(), i + 1, nil
		case c == ']' || c == '[' || c == '\\':
			return "", 0, fmt.Errorf("a %c in [ ] is not supported", c)
		case c == '-':
			b.WriteString("-")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return "", 0, errors.New("[ without a ]")
}
