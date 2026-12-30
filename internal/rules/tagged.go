package rules

import (
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go/types"
)

// taggedFilterValue is a tagged list element {"v": "n:7"} as the value the
// document stores, so a query filter can look for 7 rather than the tag.
func taggedFilterValue(r types.Record) (any, bool) {
	v, ok := r.Get("v")
	if !ok {
		return nil, false
	}
	s, ok := v.(types.String)
	if !ok {
		return nil, false
	}
	return decodeTagged(string(s))
}

func decodeTagged(s string) (any, bool) {
	switch {
	case s == "null":
		return nil, true
	case strings.HasPrefix(s, "s:"):
		return strings.TrimPrefix(s, "s:"), true
	case strings.HasPrefix(s, "b:"):
		return strings.TrimPrefix(s, "b:") == "true", true
	case strings.HasPrefix(s, "n:"):
		n := strings.TrimPrefix(s, "n:")
		if i, err := strconv.ParseInt(n, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(n, 64); err == nil {
			return f, true
		}
	}
	return nil, false
}
