package firestore

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// TestFormQuotedLiteralPatternsTranslated checks that matches() accepts RE2
// \Q quoting, including a \Q that runs to the end of the pattern with no \E,
// matches the whole text, honors !, and still refuses missing or non-text
// values.
func TestFormQuotedLiteralPatternsTranslated(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	field := formRandWord(rng)
	lit := fmt.Sprintf("q%x", rng.Uint32())
	meta := lit + ".x"

	cases := []struct {
		name  string
		pat   string
		allow []string
		deny  []string
	}{
		{
			name:  "quote_to_end_without_E",
			pat:   `\\Q` + lit,
			allow: []string{lit},
			deny:  []string{"", lit + "x", "x" + lit, lit + ")$", lit + "."},
		},
		{
			name:  "quote_metacharacters_without_E",
			pat:   `\\Q` + meta,
			allow: []string{meta},
			deny:  []string{lit + "yx", lit + "x", meta + "z"},
		},
		{
			name:  "quote_with_E_then_suffix",
			pat:   `\\Q` + meta + `\\E$`,
			allow: []string{meta},
			deny:  []string{lit + "yx", meta + "$"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := formImport(t,
				fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.%s.matches('%s'); }", field, tc.pat),
			)
			if res.Report.Translated != 1 || res.Report.Dropped != 0 || len(res.Report.Issues) != 0 {
				t.Fatalf("pattern %q was not translated:\n%s", tc.pat, res.Report.Markdown())
			}
			neg, negEng := formImport(t,
				fmt.Sprintf("match /items/{id} { allow create: if !request.resource.data.%s.matches('%s'); }", field, tc.pat),
			)
			if neg.Report.Translated != 1 || neg.Report.Dropped != 0 || len(neg.Report.Issues) != 0 {
				t.Fatalf("negated pattern %q was not translated:\n%s", tc.pat, neg.Report.Markdown())
			}
			for _, s := range tc.allow {
				if !formEval(t, res, eng, "create", Op{Path: "items/a", Next: map[string]any{field: s}, UID: "alice"}) {
					t.Errorf("pattern %q refused matching %q", tc.pat, s)
				}
				if formEval(t, neg, negEng, "create", Op{Path: "items/a", Next: map[string]any{field: s}, UID: "alice"}) {
					t.Errorf("!pattern %q allowed matching %q", tc.pat, s)
				}
			}
			for _, s := range tc.deny {
				if formEval(t, res, eng, "create", Op{Path: "items/d", Next: map[string]any{field: s}, UID: "alice"}) {
					t.Errorf("pattern %q allowed non-matching %q", tc.pat, s)
				}
				if !formEval(t, neg, negEng, "create", Op{Path: "items/d", Next: map[string]any{field: s}, UID: "alice"}) {
					t.Errorf("!pattern %q refused non-matching %q", tc.pat, s)
				}
			}
			if formEval(t, res, eng, "create", Op{Path: "items/m", Next: map[string]any{}, UID: "alice"}) {
				t.Fatalf("pattern %q allowed a missing field", tc.pat)
			}
			if formEval(t, neg, negEng, "create", Op{Path: "items/m", Next: map[string]any{}, UID: "alice"}) {
				t.Fatalf("!pattern %q allowed a missing field", tc.pat)
			}
			if formEval(t, res, eng, "create", Op{Path: "items/n", Next: map[string]any{field: int64(1)}, UID: "alice"}) {
				t.Fatalf("pattern %q allowed a non-text field", tc.pat)
			}
			if formEval(t, neg, negEng, "create", Op{Path: "items/n", Next: map[string]any{field: int64(1)}, UID: "alice"}) {
				t.Fatalf("!pattern %q allowed a non-text field", tc.pat)
			}
		})
	}
}
