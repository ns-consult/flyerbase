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

const twiceHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

// twiceImport translates a rules file whose body starts at line 4, writes it to
// a temporary directory, and loads the resulting Cedar ruleset and manifest.
func twiceImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := twiceHead + strings.Join(lines, "\n") + "\n  }\n}\n"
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

func twiceEval(t *testing.T, res *Result, eng *rules.Engine, action string, op Op) bool {
	t.Helper()
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
		Subject:  user("alice", op.Token),
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if err != nil {
		t.Fatalf("Evaluate(%s, %s): %v", action, op.Path, err)
	}
	return d.Allow
}

func twiceRandToken(r *rand.Rand) string {
	return fmt.Sprintf("v%x", r.Uint64())
}

// TestTwiceUntranslatableDroppedAndReported checks that any use of toSet().size()
// that cannot be translated is dropped and named in the report, and that the
// translator never substitutes the plain list size in its place.
func TestTwiceUntranslatableDroppedAndReported(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	tokA := twiceRandToken(rng)
	tokB := twiceRandToken(rng)

	// Expressions that cannot be translated to a distinct-element count must be
	// dropped, named in Report.Issues with their line number, and deny at runtime.
	mustDrop := []struct {
		name string
		rule string
	}{
		{
			name: "constructed_list_literal_eq_num",
			rule: "match /items/{id} { allow create: if [request.resource.data.a, request.resource.data.b].toSet().size() == 2; }",
		},
		{
			name: "constructed_list_literal_eq_size",
			rule: "match /items/{id} { allow create: if [request.resource.data.a, request.resource.data.b].size() == [request.resource.data.a, request.resource.data.b].toSet().size(); }",
		},
		{
			name: "set_intersection_size",
			rule: "match /items/{id} { allow create: if request.resource.data.tags.toSet().intersection(['x'].toSet()).size() == 1; }",
		},
		{
			name: "set_difference_size",
			rule: "match /items/{id} { allow create: if request.resource.data.tags.toSet().difference(['x'].toSet()).size() == 1; }",
		},
		{
			name: "split_toSet_size",
			rule: "match /items/{id} { allow create: if request.resource.data.raw.split(',').toSet().size() == 2; }",
		},
	}
	for _, tc := range mustDrop {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := twiceImport(t, tc.rule)
			if res.Report.Dropped != 1 || res.Report.Translated != 0 {
				t.Fatalf("got translated=%d partial=%d dropped=%d, want 0/0/1\n%s",
					res.Report.Translated, res.Report.Partial, res.Report.Dropped, res.Report.Markdown())
			}
			if len(res.Report.Issues) == 0 {
				t.Fatalf("expected report issue naming the dropped rule, got none\n%s", res.Report.Markdown())
			}
			hasLine := false
			for _, is := range res.Report.Issues {
				if is.Line == 4 && strings.TrimSpace(is.Msg) != "" {
					hasLine = true
					break
				}
			}
			if !hasLine {
				t.Fatalf("report issues %+v do not name line 4", res.Report.Issues)
			}
			doc := map[string]any{
				"a":    tokA,
				"b":    tokA,
				"raw":  tokA + "," + tokA,
				"tags": []any{tokA, tokA},
			}
			if twiceEval(t, res, eng, "create", Op{Path: "items/d1", Next: doc, UID: "alice"}) {
				t.Fatalf("dropped rule %q allowed request", tc.name)
			}
		})
	}

	// Partial rule: an untranslatable toSet().size() branch of || must become
	// false and be reported while the translatable branch still works.
	t.Run("partial_or_branch", func(t *testing.T) {
		res, eng := twiceImport(t,
			"match /items/{id} { allow create: if request.resource.data.ok == true || [request.resource.data.a, request.resource.data.b].toSet().size() == 2; }",
		)
		if res.Report.Partial != 1 || res.Report.Translated != 0 || len(res.Report.Issues) == 0 {
			t.Fatalf("want partial=1 translated=0 with issues, got %+v\n%s", res.Report, res.Report.Markdown())
		}
		if !twiceEval(t, res, eng, "create", Op{Path: "items/p1", Next: map[string]any{"ok": true, "a": tokA, "b": tokA}, UID: "alice"}) {
			t.Fatal("translatable branch ok==true was refused")
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/p2", Next: map[string]any{"ok": false, "a": tokA, "b": tokB}, UID: "alice"}) {
			t.Fatal("untranslatable branch wrongly allowed request")
		}
	})

	// Never substitute plain size() in place of toSet().size(): for every
	// indirect or edge form below, the translator must either translate it
	// accurately (refusing duplicates and allowing distinct lists) or drop it
	// and report an issue — never count it as translated while letting [a, a] pass.
	neverPlain := []struct {
		name   string
		action string
		lines  []string
		dupOp  Op
		uniqOp Op
	}{
		{
			name:   "double_toSet",
			action: "create",
			lines:  []string{"match /items/{id} { allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().toSet().size(); }"},
			dupOp:  Op{Path: "items/x1", Next: map[string]any{"tags": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x2", Next: map[string]any{"tags": []any{tokA, tokB}}, UID: "alice"},
		},
		{
			name:   "let_binding_toSet",
			action: "create",
			lines: []string{
				"function twiceCheck(doc) {",
				"  let s = doc.tags.toSet();",
				"  return doc.tags.size() == s.size();",
				"}",
				"match /items/{id} { allow create: if twiceCheck(request.resource.data); }",
			},
			dupOp:  Op{Path: "items/x3", Next: map[string]any{"tags": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x4", Next: map[string]any{"tags": []any{tokA, tokB}}, UID: "alice"},
		},
		{
			name:   "helper_takes_set",
			action: "create",
			lines: []string{
				"function twiceLen(xs) { return xs.size(); }",
				"match /items/{id} { allow create: if request.resource.data.tags.size() == twiceLen(request.resource.data.tags.toSet()); }",
			},
			dupOp:  Op{Path: "items/x5", Next: map[string]any{"tags": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x6", Next: map[string]any{"tags": []any{tokA, tokB}}, UID: "alice"},
		},
		{
			name:   "nested_field",
			action: "create",
			lines:  []string{"match /items/{id} { allow create: if request.resource.data.meta.tags.size() == request.resource.data.meta.tags.toSet().size(); }"},
			dupOp:  Op{Path: "items/x7", Next: map[string]any{"meta": map[string]any{"tags": []any{tokA, tokA}}}, UID: "alice"},
			uniqOp: Op{Path: "items/x8", Next: map[string]any{"meta": map[string]any{"tags": []any{tokA, tokB}}}, UID: "alice"},
		},
		{
			name:   "claim_list",
			action: "get",
			lines:  []string{"match /items/{id} { allow get: if request.auth.token.roles.toSet().size() == 2; }"},
			dupOp:  Op{Path: "items/x9", Old: map[string]any{}, Token: map[string]any{"roles": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x10", Old: map[string]any{}, Token: map[string]any{"roles": []any{tokA, tokB}}, UID: "alice"},
		},
		{
			name:   "list_rule_stored_doc",
			action: "list",
			lines:  []string{"match /items/{id} { allow list: if resource.data.tags.size() == resource.data.tags.toSet().size(); }"},
			dupOp:  Op{Path: "items/x11", Old: map[string]any{"tags": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x12", Old: map[string]any{"tags": []any{tokA, tokB}}, UID: "alice"},
		},
		{
			name:   "list_rule_get_doc",
			action: "list",
			lines:  []string{"match /items/{id} { allow list: if get(/databases/$(database)/documents/cfg/main).data.labels.size() == get(/databases/$(database)/documents/cfg/main).data.labels.toSet().size(); }"},
			dupOp:  Op{Path: "items/x11b", Old: map[string]any{}, UID: "alice", Read: func(string) (map[string]any, error) { return map[string]any{"labels": []any{tokA, tokA}}, nil }},
			uniqOp: Op{Path: "items/x12b", Old: map[string]any{}, UID: "alice", Read: func(string) (map[string]any, error) { return map[string]any{"labels": []any{tokA, tokB}}, nil }},
		},
		{
			name:   "getAfter_doc",
			action: "create",
			lines:  []string{"match /items/{id} { allow create: if getAfter(/databases/$(database)/documents/items/$(id)).data.tags.size() == getAfter(/databases/$(database)/documents/items/$(id)).data.tags.toSet().size(); }"},
			dupOp:  Op{Path: "items/x13", Next: map[string]any{"tags": []any{tokA, tokA}}, UID: "alice"},
			uniqOp: Op{Path: "items/x14", Next: map[string]any{"tags": []any{tokA, tokB}}, UID: "alice"},
		},
	}
	for _, tc := range neverPlain {
		t.Run(tc.name, func(t *testing.T) {
			res, eng := twiceImport(t, tc.lines...)
			if res.Report.Dropped > 0 {
				if len(res.Report.Issues) == 0 {
					t.Fatalf("dropped rule has no report issue:\n%s", res.Report.Markdown())
				}
				if twiceEval(t, res, eng, tc.action, tc.dupOp) {
					t.Fatalf("dropped rule %q allowed duplicate list", tc.name)
				}
				return
			}
			// If translated instead of dropped, it must actually enforce set size.
			if twiceEval(t, res, eng, tc.action, tc.dupOp) {
				t.Fatalf("rule %q was counted as translated but allowed duplicate list (substituted plain size?)\n%s\n%s",
					tc.name, res.Policies, res.Report.Markdown())
			}
			if !twiceEval(t, res, eng, tc.action, tc.uniqOp) {
				t.Fatalf("translated rule %q refused unique list\n%s", tc.name, res.Policies)
			}
		})
	}
}

// TestTwiceDocsAndExistingBehavior checks that existing size() and toSet()
// membership rules keep working unchanged, and that docs/rules-firestore.md
// instructs users to import again if their rules use toSet() with size().
func TestTwiceDocsAndExistingBehavior(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a := twiceRandToken(rng)
	b := twiceRandToken(rng)
	c := twiceRandToken(rng)

	t.Run("plain_sizes_unchanged", func(t *testing.T) {
		res, eng := twiceImport(t,
			"match /items/{id} {",
			"  allow create: if id.size() == 4 &&",
			"    request.resource.data.name.size() <= 4 &&",
			"    request.resource.data.meta.size() == 2 &&",
			"    request.resource.data.tags.size() == 3 &&",
			"    request.resource.data.size() == 3;",
			"}",
		)
		if res.Report.Translated != 1 || len(res.Report.Issues) != 0 {
			t.Fatalf("plain size() rules failed to translate: %s", res.Report.Markdown())
		}
		// Plain list size() == 3 must still allow duplicates like [a, a, a].
		good := map[string]any{
			"name": "abcd",
			"meta": map[string]any{"k1": 1, "k2": 2},
			"tags": []any{a, a, a},
		}
		if !twiceEval(t, res, eng, "create", Op{Path: "items/abcd", Next: good, UID: "alice"}) {
			t.Fatal("plain list size() == 3 refused a 3-element list with repeats")
		}
		badLen := map[string]any{
			"name": "abcde",
			"meta": map[string]any{"k1": 1, "k2": 2},
			"tags": []any{a, a, a},
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/abcd", Next: badLen, UID: "alice"}) {
			t.Fatal("plain string size() <= 4 allowed 5-character string")
		}
		badList := map[string]any{
			"name": "abcd",
			"meta": map[string]any{"k1": 1, "k2": 2},
			"tags": []any{a, a},
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/abcd", Next: badList, UID: "alice"}) {
			t.Fatal("plain list size() == 3 allowed 2-element list")
		}
	})

	t.Run("toSet_membership_unchanged", func(t *testing.T) {
		res, eng := twiceImport(t,
			fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.tags.toSet().hasOnly(['%s', '%s']) && request.resource.data.tags.toSet().hasAny(['%s']) && '%s' in request.resource.data.tags.toSet(); }", a, b, a, a),
		)
		if res.Report.Translated != 1 || len(res.Report.Issues) != 0 {
			t.Fatalf("toSet() membership rules failed to translate: %s", res.Report.Markdown())
		}
		// Without .size(), [a, a].toSet().hasOnly([a, b]) is still true in Firestore.
		if !twiceEval(t, res, eng, "create", Op{Path: "items/m1", Next: map[string]any{"tags": []any{a, a}}, UID: "alice"}) {
			t.Fatal("toSet().hasOnly() refused valid repeated elements")
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/m2", Next: map[string]any{"tags": []any{a, c}}, UID: "alice"}) {
			t.Fatal("toSet().hasOnly() allowed disallowed element")
		}
	})

	t.Run("toSet_size_combined_with_hasOnly", func(t *testing.T) {
		res, eng := twiceImport(t,
			fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size() && request.resource.data.tags.toSet().hasOnly(['%s', '%s']); }", a, b),
		)
		if res.Report.Translated != 1 || len(res.Report.Issues) != 0 {
			t.Fatalf("combined toSet().size() and hasOnly() failed to translate: %s", res.Report.Markdown())
		}
		if !twiceEval(t, res, eng, "create", Op{Path: "items/c1", Next: map[string]any{"tags": []any{a, b}}, UID: "alice"}) {
			t.Fatal("allowed unique subset was refused")
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/c2", Next: map[string]any{"tags": []any{a, a}}, UID: "alice"}) {
			t.Fatal("duplicate subset was allowed")
		}
		if twiceEval(t, res, eng, "create", Op{Path: "items/c3", Next: map[string]any{"tags": []any{a, c}}, UID: "alice"}) {
			t.Fatal("disallowed element was allowed")
		}
	})

	t.Run("docs_say_import_again", func(t *testing.T) {
		raw, err := os.ReadFile("../../../docs/rules-firestore.md")
		if err != nil {
			t.Fatal(err)
		}
		page := string(raw)
		reImportAgain := regexp.MustCompile(`(?i)(import[^.\n]{0,80}again|re-?import)`)
		found := false
		for _, para := range strings.Split(page, "\n\n") {
			if strings.Contains(para, "toSet") && strings.Contains(para, "size") && reImportAgain.MatchString(para) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("docs/rules-firestore.md has no paragraph telling users to import again when their rules use toSet() with size()")
		}
	})
}
