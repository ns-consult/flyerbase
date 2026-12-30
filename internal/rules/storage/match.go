package storage

import (
	"fmt"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// How a wildcard for several parts of a path ends in a pattern.
const (
	anyParts  = "=**}"
	someParts = "=+}" // one at least
)

// Matcher knows the match statements of an imported ruleset.
type Matcher struct {
	patterns []string
	parts    [][]string // of each pattern
}

// Load reads the match statements of the ruleset in dir. A directory without a
// ruleset for files is an error.
func Load(dir string) (*Matcher, error) {
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		return nil, fmt.Errorf("no imported ruleset in %s: %w", dir, err)
	}
	if m.Service != firestore.StorageService {
		return nil, fmt.Errorf("the ruleset in %s isn't one for files: `flyerbase rules import` makes one of a storage.rules file", dir)
	}
	out := &Matcher{patterns: m.Matches}
	for _, p := range m.Matches {
		out.parts = append(out.parts, strings.Split(p, "/"))
	}
	return out, nil
}

// Matches are the patterns that cover a file, for context.matches. The policies name
// a pattern by its whole text, so one of another version of the rules fits none of them.
func (m *Matcher) Matches(bucket, name string) []any {
	path := append([]string{"b", bucket, "o"}, strings.Split(name, "/")...)
	out := []any{}
	for i, p := range m.parts {
		if fits(p, path) {
			out = append(out, m.patterns[i])
		}
	}
	return out
}

// fits says whether the pattern covers the whole path. Its time is at most the product of the
// two lengths, however many wildcards there are: anybody can ask for any name.
func fits(pattern, path []string) bool {
	// at[i] says whether the pattern so far covers the first i parts.
	at := make([]bool, len(path)+1)
	at[0] = true
	for _, p := range pattern {
		wild := strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}")
		if wild && strings.HasSuffix(p, anyParts) {
			for i := range path {
				at[i+1] = at[i+1] || at[i]
			}
			continue
		}
		some := wild && strings.HasSuffix(p, someParts)
		before := false // at[i] as it was
		next := false   // whether p covers up to here
		for i := range at {
			was := at[i]
			next = i > 0 && (before && (wild || p == path[i-1]) || some && next)
			at[i], before = next, was
		}
	}
	return at[len(path)]
}
