package firestore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// TestFormUnbalancedParenPatternsRefused verifies that invalid RE2 patterns
// whose unbalanced parentheses would accidentally balance a ^(?:...)$ wrapper
// (such as "a)|(b" or "a)(b") are still rejected as invalid RE2, reported with
// their line number, not counted as translated, and refuse requests (including
// when negated).
func TestFormUnbalancedParenPatternsRefused(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	field := formRandWord(rng)

	cases := []struct {
		name  string
		cond  string
		probe string
	}{
		{"split_alt_unbalanced", fmt.Sprintf("request.resource.data.%s.matches('a)|(b')", field), "a extra"},
		{"split_alt_suffix", fmt.Sprintf("request.resource.data.%s.matches('a)|(b')", field), "extra b"},
		{"adjacent_unbalanced", fmt.Sprintf("request.resource.data.%s.matches('a)(b')", field), "ab"},
		{"negated_unbalanced", fmt.Sprintf("!request.resource.data.%s.matches('a)|(b')", field), "other"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := formImport(t, "match /items/{id} { allow create: if "+tc.cond+"; }")
			if res.Report.Translated != 0 || res.Report.Dropped != 1 {
				t.Fatalf("%s: got translated=%d partial=%d dropped=%d, want 0/0/1\n%s",
					tc.name, res.Report.Translated, res.Report.Partial, res.Report.Dropped, res.Report.Markdown())
			}
			foundLine := false
			for _, is := range res.Report.Issues {
				if is.Line == 4 && strings.TrimSpace(is.Msg) != "" {
					foundLine = true
					break
				}
			}
			if !foundLine {
				t.Fatalf("%s: issues %+v do not report line 4", tc.name, res.Report.Issues)
			}
			if formEval(t, res, eng, "create", Op{Path: "items/1", Next: map[string]any{field: tc.probe}, UID: "alice"}) {
				t.Fatalf("%s: invalid RE2 pattern wrongly allowed %q", tc.name, tc.probe)
			}
		})
	}
}
