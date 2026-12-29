package firestore

import (
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const formHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

func formImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := formHead + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate(%s): %v", src, err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func formEval(t *testing.T, res *Result, eng *rules.Engine, action string, op Op) bool {
	t.Helper()
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
		Subject:  user(op.UID, op.Token),
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if err != nil {
		t.Fatalf("Evaluate(%s, %s): %v", action, op.Path, err)
	}
	return d.Allow
}

func formRandWord(r *rand.Rand) string {
	return fmt.Sprintf("f%x", r.Uint32())
}

// TestFormInvalidAndDynamicPatternsReported checks that patterns refused by
// Firestore (invalid RE2 or PCRE-only syntax) and patterns built from fields,
// claims, or wildcards are reported with their line number, not counted as
// translated, and deny requests (including when negated).
func TestFormInvalidAndDynamicPatternsReported(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	field := formRandWord(rng)

	// First prove a valid RE2 pattern IS translated (ensures this test fails on base).
	t.Run("valid_re2_translates", func(t *testing.T) {
		res, eng := formImport(t,
			fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.%s.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$'); }", field),
		)
		if res.Report.Translated != 1 || res.Report.Dropped != 0 || len(res.Report.Issues) != 0 {
			t.Fatalf("valid email pattern was not translated:\n%s", res.Report.Markdown())
		}
		if !formEval(t, res, eng, "create", Op{Path: "items/v1", Next: map[string]any{field: "ada@example.com"}, UID: "alice"}) {
			t.Fatal("valid email was refused")
		}
		if formEval(t, res, eng, "create", Op{Path: "items/v2", Next: map[string]any{field: "bad"}, UID: "alice"}) {
			t.Fatal("invalid email was allowed")
		}
	})

	badCases := []struct {
		name string
		cond string
	}{
		{"unclosed_class", fmt.Sprintf("request.resource.data.%s.matches('[a-z')", field)},
		{"unclosed_group", fmt.Sprintf("request.resource.data.%s.matches('(abc')", field)},
		{"reversed_quantifier", fmt.Sprintf("request.resource.data.%s.matches('a{4,2}')", field)},
		{"dangling_star", fmt.Sprintf("request.resource.data.%s.matches('*abc')", field)},
		{"invalid_flag", fmt.Sprintf("request.resource.data.%s.matches('(?z)abc')", field)},
		{"lookahead_not_re2", fmt.Sprintf("request.resource.data.%s.matches('(?=a)a')", field)},
		{"lookbehind_not_re2", fmt.Sprintf("request.resource.data.%s.matches('(?<=a)b')", field)},
		{"backref_not_re2", fmt.Sprintf("request.resource.data.%s.matches('(a)\\\\1')", field)},
		{"pattern_from_new_field", fmt.Sprintf("request.resource.data.%s.matches(request.resource.data.pat)", field)},
		{"pattern_from_stored_field", fmt.Sprintf("request.resource.data.%s.matches(resource.data.pat)", field)},
		{"pattern_from_claim", fmt.Sprintf("request.resource.data.%s.matches(request.auth.token.pat)", field)},
		{"pattern_from_wildcard", fmt.Sprintf("request.resource.data.%s.matches(id)", field)},
		{"pattern_concat_field", fmt.Sprintf("request.resource.data.%s.matches('^' + request.resource.data.pat + '$')", field)},
		{"pattern_concat_claim", fmt.Sprintf("request.resource.data.%s.matches('^' + request.auth.token.pat)", field)},
		{"negated_invalid_regex", fmt.Sprintf("!request.resource.data.%s.matches('[a-z')", field)},
		{"negated_dynamic_pattern", fmt.Sprintf("!request.resource.data.%s.matches(request.auth.token.pat)", field)},
	}

	for _, tc := range badCases {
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
			op := Op{
				Path:  "items/abc",
				Old:   map[string]any{"pat": "abc"},
				Next:  map[string]any{field: "abc", "pat": "abc"},
				UID:   "alice",
				Token: map[string]any{"pat": "abc"},
			}
			if formEval(t, res, eng, "create", op) {
				t.Fatalf("%s: dropped rule wrongly allowed request", tc.name)
			}
		})
	}

	t.Run("partial_or_with_bad_pattern", func(t *testing.T) {
		res, eng := formImport(t,
			fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.ok == true || request.resource.data.%s.matches('[a-z'); }", field),
		)
		if res.Report.Translated != 0 || res.Report.Partial != 1 || len(res.Report.Issues) == 0 {
			t.Fatalf("want partial=1 translated=0 with issue, got %+v\n%s", res.Report, res.Report.Markdown())
		}
		if !formEval(t, res, eng, "create", Op{Path: "items/p1", Next: map[string]any{"ok": true, field: "a"}, UID: "alice"}) {
			t.Fatal("translatable branch ok==true was refused")
		}
		if formEval(t, res, eng, "create", Op{Path: "items/p2", Next: map[string]any{"ok": false, field: "a"}, UID: "alice"}) {
			t.Fatal("untranslatable bad pattern branch allowed request")
		}
	})

	t.Run("matches_and_trim_on_range_still_dropped", func(t *testing.T) {
		for _, cond := range []string{
			"id[0:2].matches('^[a-z]{2}$')",
			"id[0:2].trim().size() > 0",
		} {
			res, eng := formImport(t, "match /items/{id} { allow get: if "+cond+"; }")
			if res.Report.Translated != 0 || res.Report.Dropped != 1 || len(res.Report.Issues) == 0 {
				t.Fatalf("%s: expected drop and report, got %+v\n%s", cond, res.Report, res.Report.Markdown())
			}
			if formEval(t, res, eng, "get", Op{Path: "items/abcd", Old: map[string]any{}, UID: "alice"}) {
				t.Fatalf("%s: dropped rule allowed request", cond)
			}
		}
	})
}

// TestFormExistingPatternsAndDocs checks that patterns already translated before
// this change keep their exact answers and that docs/rules-firestore.md explains
// the new matches()/trim() support and that list queries needing such an answer
// from the stored document are refused.
func TestFormExistingPatternsAndDocs(t *testing.T) {
	t.Run("existing_like_patterns_preserved", func(t *testing.T) {
		res, eng := formImport(t,
			"match /items/{id} {",
			"  allow create: if request.resource.data.email.matches('.*@example[.]com') &&",
			"    request.resource.data.url.matches('https?://.*') &&",
			"    request.auth.token.email.matches('.*@example[.]com');",
			"}",
		)
		if res.Report.Translated != 1 || res.Report.Dropped != 0 || len(res.Report.Issues) != 0 {
			t.Fatalf("existing patterns failed to translate:\n%s", res.Report.Markdown())
		}
		tokOK := map[string]any{"email": "admin@example.com"}
		tokBad := map[string]any{"email": "admin@other.org"}
		if !formEval(t, res, eng, "create", Op{
			Path:  "items/1",
			Next:  map[string]any{"email": "ada@example.com", "url": "https://flyerbase.dev/x"},
			UID:   "alice",
			Token: tokOK,
		}) {
			t.Fatal("valid https + example.com refused")
		}
		if !formEval(t, res, eng, "create", Op{
			Path:  "items/2",
			Next:  map[string]any{"email": "@example.com", "url": "http://flyerbase.dev"},
			UID:   "alice",
			Token: tokOK,
		}) {
			t.Fatal("valid http + @example.com refused")
		}
		if formEval(t, res, eng, "create", Op{
			Path:  "items/3",
			Next:  map[string]any{"email": "ada@example.com", "url": "ftp://flyerbase.dev"},
			UID:   "alice",
			Token: tokOK,
		}) {
			t.Fatal("ftp:// wrongly allowed by https?://.*")
		}
		if formEval(t, res, eng, "create", Op{
			Path:  "items/4",
			Next:  map[string]any{"email": "ada@example.org", "url": "https://flyerbase.dev"},
			UID:   "alice",
			Token: tokOK,
		}) {
			t.Fatal("wrong email domain wrongly allowed")
		}
		if formEval(t, res, eng, "create", Op{
			Path:  "items/5",
			Next:  map[string]any{"email": "ada@example.com", "url": "https://flyerbase.dev"},
			UID:   "alice",
			Token: tokBad,
		}) {
			t.Fatal("wrong claim email domain wrongly allowed")
		}
	})

	t.Run("docs_explain_matches_trim_and_list_refusal", func(t *testing.T) {
		raw, err := os.ReadFile("../../../docs/rules-firestore.md")
		if err != nil {
			t.Fatal(err)
		}
		page := string(raw)
		if !strings.Contains(page, "trim()") {
			t.Fatal("docs/rules-firestore.md does not document trim()")
		}
		reList := regexp.MustCompile(`(?i)\b(list|quer(y|ies))\b`)
		reRefuse := regexp.MustCompile(`(?i)\b(refus|deni|deny|reject|can't|cannot)\w*`)
		reTarget := regexp.MustCompile(`(?i)(matches|trim|pattern|regular expression)`)
		found := false
		for _, block := range strings.Split(page, "\n\n") {
			if reTarget.MatchString(block) && reList.MatchString(block) && reRefuse.MatchString(block) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("docs/rules-firestore.md does not explain that list queries needing matches()/trim() on the stored document are refused")
		}
	})
}

// TestFormClosingDocsStoredListRefusal verifies that docs/rules-firestore.md
// documents trim() and explicitly states that list queries needing matches()
// or trim() on the stored document are refused.
func TestFormClosingDocsStoredListRefusal(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if !strings.Contains(page, "trim()") {
		t.Fatal("docs/rules-firestore.md does not document trim()")
	}
	reList := regexp.MustCompile(`(?i)\b(list|quer(y|ies))\b`)
	reRefuse := regexp.MustCompile(`(?i)\b(refus|deni|deny|reject|can't|cannot)\w*`)
	reTarget := regexp.MustCompile(`(?i)(matches|trim|pattern|regular expression)`)
	reStored := regexp.MustCompile(`(?i)(stored|resource\.data|document)`)
	for _, block := range strings.Split(page, "\n\n") {
		if reTarget.MatchString(block) && reList.MatchString(block) && reRefuse.MatchString(block) && reStored.MatchString(block) {
			return
		}
	}
	t.Fatal("docs/rules-firestore.md must explicitly state that list queries needing matches() or trim() on the stored document are refused")
}
