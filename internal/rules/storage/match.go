package storage

import (
	"encoding/json"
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
	// conditions are those of the allow statements that have one.
	conditions []matched
}

type matched struct {
	*condition
	parts []string // of its pattern
	key   string
	// looks says that it looks up documents: the rules service works it out (Resolve).
	looks bool
}

// Load reads the match statements of the ruleset in dir. A directory without a
// ruleset for files is an error.
func Load(dir string) (*Matcher, error) {
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		return nil, fmt.Errorf("no imported ruleset in %s: %w", dir, err)
	}
	return fromManifest(m, dir)
}

// FromManifest reads the match statements of a ruleset's paths.json.
func FromManifest(data []byte) (*Matcher, error) {
	var m firestore.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("the ruleset's %s: %w", firestore.ManifestFile, err)
	}
	return fromManifest(&m, "the ruleset")
}

func fromManifest(m *firestore.Manifest, dir string) (*Matcher, error) {
	if m.Service != firestore.StorageService {
		return nil, fmt.Errorf("the ruleset in %s isn't one for files: `flyerbase rules import` makes one of a storage.rules file", dir)
	}
	out := &Matcher{patterns: m.Matches}
	for _, p := range m.Matches {
		out.parts = append(out.parts, strings.Split(p, "/"))
	}
	if len(m.Conditions) > 0 {
		var cs []*condition
		if err := json.Unmarshal(m.Conditions, &cs); err != nil {
			return nil, fmt.Errorf("the conditions of the ruleset in %s: %w", dir, err)
		}
		for _, c := range cs {
			parts := strings.Split(c.Match, "/")
			if err := c.check(len(parts)); err != nil {
				return nil, fmt.Errorf("the conditions of the ruleset in %s: %w", dir, err)
			}
			out.conditions = append(out.conditions, matched{c, parts, c.key(), c.looksUp()})
		}
	}
	return out, nil
}

// Matches are the patterns that cover a file, for context.matches, and of those that have
// a condition the ones where it holds. The policies name a pattern by its whole text and a
// condition by its digest, so one of another version of the rules fits none of them. A
// condition that looks up documents isn't among them: see Lookup.
func (m *Matcher) Matches(r Request) []any {
	path := r.path()
	out := []any{}
	for i, p := range m.parts {
		if fits(p, path) {
			out = append(out, m.patterns[i])
		}
	}
	for _, c := range m.conditions {
		if !c.looks && fits(c.parts, path) && c.holds(c.parts, path, r) {
			out = append(out, c.key)
		}
	}
	return out
}

func isWild(part string) bool {
	return strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}")
}

// isMany says whether a part of a pattern can be several parts of a path.
func isMany(part string) bool {
	return isWild(part) && (strings.HasSuffix(part, anyParts) || strings.HasSuffix(part, someParts))
}

// fits says whether the pattern covers the whole path. Its time is at most the product of the
// two lengths, however many wildcards there are: anybody can ask for any name.
func fits(pattern, path []string) bool {
	// at[i] says whether the pattern so far covers the first i parts.
	at := make([]bool, len(path)+1)
	at[0] = true
	for _, p := range pattern {
		wild := isWild(p)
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
