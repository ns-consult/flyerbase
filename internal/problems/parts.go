package problems

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// MinParts and MaxParts are how few and how many parts an item is made in at once.
const (
	MinParts = 2
	MaxParts = 6
)

// ErrParts marks parts of an item that the desk can't take.
var ErrParts = errors.New("parts")

// Part is one of the tasks that an item is made in which is too big for one change.
type Part struct {
	// Title and Wants are as an item's.
	Title string `json:"title" jsonschema:"the part in a few words"`
	Wants string `json:"wants" jsonschema:"what should be true once the part is done, in a sentence or two, for someone who reads nothing else"`
	// After are the parts that have to be there first, by their numbers in the
	// list, which start at 1. They stand before this one.
	After []int `json:"after,omitempty" jsonschema:"the numbers of the parts before it in this list, from 1, that have to be there first"`
}

// ParseParts reads a file with the parts of an item: a list, each with its title,
// what it wants and which of those before it come first. file names it.
func ParseParts(file string, b []byte) ([]Part, error) {
	var parts []Part
	if err := yaml.UnmarshalStrict(b, &parts); err != nil {
		return nil, fmt.Errorf("%s: %w: want a list of parts, each with a title, what it wants, and after, the numbers of those that come first, if any do: %w", file, ErrParts, err)
	}
	parts, err := CheckParts(parts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return parts, nil
}

// CheckParts are the parts of an item as the desk keeps them, or why it can't.
func CheckParts(parts []Part) ([]Part, error) {
	switch n := len(parts); {
	case n < MinParts:
		return nil, fmt.Errorf("%w: an item is made in %d parts at least", ErrParts, MinParts)
	case n > MaxParts:
		return nil, fmt.Errorf("%w: these are %d, and an item is made in %d at most. Put some together: one that is still too big can be made in parts of its own", ErrParts, n, MaxParts)
	}
	out := make([]Part, 0, len(parts))
	for i, p := range parts {
		it, err := NewItem(p.Title, p.Wants)
		if err != nil {
			return nil, fmt.Errorf("%w: part %d: %w", ErrParts, i+1, err)
		}
		for j, o := range out {
			switch {
			case strings.EqualFold(o.Title, it.Title):
				return nil, fmt.Errorf("%w: parts %d and %d have the same title", ErrParts, j+1, i+1)
			case o.Wants == it.Wants:
				return nil, fmt.Errorf("%w: parts %d and %d ask for the same", ErrParts, j+1, i+1)
			}
		}
		after := slices.Compact(slices.Sorted(slices.Values(p.After)))
		for _, n := range after {
			if n < 1 || n > i {
				return nil, fmt.Errorf("%w: part %d can't come after part %d, only after one that stands before it in the list", ErrParts, i+1, n)
			}
		}
		out = append(out, Part{Title: it.Title, Wants: it.Wants, After: after})
	}
	return out, nil
}
