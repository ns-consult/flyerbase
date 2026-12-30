package firestore_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func findNamesAndNumbersTranslate(t *testing.T, rulesBody string) *firestore.Result {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + rulesBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	if _, err := rules.LoadDir(dir); err != nil {
		t.Fatalf("translated ruleset failed to load: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	return res
}

func findNamesAndNumbersRequireFull(t *testing.T, res *firestore.Result) {
	t.Helper()
	r := res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("expected full translation (%d/%d), got translated=%d partial=%d dropped=%d\n%s",
			r.Allows, r.Allows, r.Translated, r.Partial, r.Dropped, r.Markdown())
	}
}

func findNamesAndNumbersHasIssueAt(res *firestore.Result, line int) bool {
	for _, is := range res.Report.Issues {
		if is.Line == line {
			return true
		}
	}
	return false
}

// TestFindNamesAndNumbersImportMixedLists verifies that rules looking for texts
// and whole numbers in one list (via in, hasAny, hasAll, hasOnly, separate or
// combined, in either order, through functions/let, across claims, stored/new
// document fields, and get() document fields) import cleanly and validate.
func TestFindNamesAndNumbersImportMixedLists(t *testing.T) {
	n1 := rand.IntN(400) + 10
	n2 := -(rand.IntN(400) + 10)
	s1 := fmt.Sprintf("perm:view:%d", rand.IntN(9000)+1000)
	s2 := fmt.Sprintf("perm:edit:%d", rand.IntN(9000)+1000)
	claim := fmt.Sprintf("p_%d", rand.IntN(9000)+1000)
	field := fmt.Sprintf("f_%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    function hasPerm(p) {
      return p in request.auth.token.%[1]s;
    }
    function hasCombo(xs, name, num) {
      let ys = xs;
      return ys.hasAny([name, num]);
    }
    match /by_claim/{id} {
      allow read: if '%[3]s' in request.auth.token.%[1]s || %[5]d in request.auth.token.%[1]s;
      allow create: if %[6]d in request.auth.token.%[1]s || '%[4]s' in request.auth.token.%[1]s;
      allow update: if request.auth.token.%[1]s.hasAny(['%[3]s', %[5]d]) && request.auth.token.%[1]s.hasAll([%[5]d, '%[3]s']);
      allow delete: if request.auth.token.%[1]s.hasOnly(['%[3]s', 0, %[6]d]);
    }
    match /by_fn/{id} {
      allow get: if hasPerm('%[3]s') || hasPerm(%[5]d);
      allow update: if hasCombo(request.auth.token.org.%[1]s, '%[4]s', %[6]d);
    }
    match /by_doc/{id} {
      allow get: if '%[3]s' in resource.data.%[2]s || %[5]d in resource.data.%[2]s;
      allow create: if request.resource.data.%[2]s.hasAny(['%[3]s', %[5]d]) && request.resource.data.%[2]s.hasOnly(['%[3]s', '%[4]s', %[5]d, %[6]d]);
      allow update: if resource.data.%[2]s.hasAll([%[5]d, '%[3]s']) && %[6]d in request.resource.data.%[2]s;
      allow delete: if !('%[4]s' in resource.data.%[2]s) && !(%[6]d in resource.data.%[2]s);
    }
    match /by_get/{id} {
      allow get: if '%[3]s' in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.%[2]s
                 || %[5]d in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.%[2]s;
      allow create: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.%[2]s.hasAny(['%[3]s', %[5]d]);
      allow update: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.%[2]s.hasAll([%[5]d, '%[4]s']);
      allow delete: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.%[2]s.hasOnly(['%[3]s', %[5]d]);
    }
`, claim, field, s1, s2, n1, n2)

	res := findNamesAndNumbersTranslate(t, rulesBody)
	findNamesAndNumbersRequireFull(t, res)
}

// TestFindNamesAndNumbersOtherRuleListsUnchanged verifies that while texts and
// whole numbers in one list translate cleanly, rule lists mixing other types
// (booleans, null, fractions) are still reported with their line and fail
// closed, and homogeneous lists of booleans or fractions still translate.
func TestFindNamesAndNumbersOtherRuleListsUnchanged(t *testing.T) {
	s1 := fmt.Sprintf("tag_%d", rand.IntN(9000)+1000)
	n1 := rand.IntN(400) + 10

	// 1. Mixed text + whole number must translate cleanly.
	mixedRes := findNamesAndNumbersTranslate(t, fmt.Sprintf(`
    match /ok/{id} {
      allow get: if '%s' in request.auth.token.p || %d in request.auth.token.p;
      allow update: if request.auth.token.p.hasAny(['%s', %d]);
    }`, s1, n1, s1, n1))
	findNamesAndNumbersRequireFull(t, mixedRes)

	// 2. Homogeneous boolean and fractional lists must still translate cleanly and evaluate as today.
	homoRes := findNamesAndNumbersTranslate(t, `
    match /bools/{id} {
      allow get: if true in resource.data.flags;
    }
    match /fracs/{id} {
      allow get: if 1.5 in resource.data.scores || resource.data.scores.hasAny([1.5, 2.5]);
    }`)
	findNamesAndNumbersRequireFull(t, homoRes)
	homoDir := t.TempDir()
	if err := homoRes.WriteDir(homoDir); err != nil {
		t.Fatal(err)
	}
	homoRS, err := rules.LoadDir(homoDir)
	if err != nil {
		t.Fatal(err)
	}
	homoEng := rules.New(homoRS)
	evalDoc := func(path string, doc map[string]any) bool {
		t.Helper()
		ref, rctx, err := homoRes.Manifest.Request(firestore.Op{Path: path, Old: doc})
		if err != nil {
			t.Fatal(err)
		}
		d, err := homoEng.Evaluate(t.Context(), rules.Request{
			Subject:  rules.Ref{Type: "Guest", ID: "anon", Properties: map[string]any{}},
			Action:   "get",
			Resource: ref,
			Context:  rctx,
		})
		if err != nil {
			t.Fatal(err)
		}
		return d.Allow
	}
	if !evalDoc("bools/1", map[string]any{"flags": []any{true}}) || evalDoc("bools/1", map[string]any{"flags": []any{false}}) {
		t.Fatal("homogeneous boolean list evaluation changed")
	}
	if !evalDoc("fracs/1", map[string]any{"scores": []any{2.5}}) || evalDoc("fracs/1", map[string]any{"scores": []any{9.5}}) {
		t.Fatal("homogeneous fractional list evaluation changed")
	}

	// 3. Rule lists with anything other than texts and whole numbers must still be reported and fail closed.
	rejected := []struct {
		name string
		expr string
	}{
		{"hasAny_text_bool", fmt.Sprintf("request.auth.token.p.hasAny(['%s', true])", s1)},
		{"hasAny_text_null", fmt.Sprintf("request.auth.token.p.hasAny(['%s', null])", s1)},
		{"hasAny_text_frac", fmt.Sprintf("request.auth.token.p.hasAny(['%s', 1.5])", s1)},
		{"hasAll_int_bool", fmt.Sprintf("request.auth.token.p.hasAll([%d, false])", n1)},
		{"hasOnly_int_null", fmt.Sprintf("request.auth.token.p.hasOnly([%d, null])", n1)},
		{"hasOnly_text_frac", fmt.Sprintf("resource.data.p.hasOnly(['%s', 2.5])", s1)},
		{"in_text_or_bool", fmt.Sprintf("'%s' in request.auth.token.p || true in request.auth.token.p", s1)},
		{"in_text_or_frac", fmt.Sprintf("'%s' in resource.data.p || 1.5 in resource.data.p", s1)},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			// Line 1: rules_version, 2: service, 3: match db, 4: match /bad/{id}, 5: allow get
			body := "    match /bad/{id} {\n      allow get: if " + tc.expr + ";\n    }"
			res := findNamesAndNumbersTranslate(t, body)
			if !findNamesAndNumbersHasIssueAt(res, 5) {
				t.Fatalf("%s: expected issue on line 5, got report:\n%s", tc.name, res.Report.Markdown())
			}
			if res.Report.Translated != 0 {
				t.Fatalf("%s: expected Translated=0, got %+v", tc.name, res.Report)
			}
			if tc.name == "in_text_or_bool" || tc.name == "in_text_or_frac" {
				dir := t.TempDir()
				if err := res.WriteDir(dir); err != nil {
					t.Fatal(err)
				}
				rs, err := rules.LoadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				eng := rules.New(rs)
				var ref rules.Ref
				var rctx map[string]any
				var subj rules.Ref
				if tc.name == "in_text_or_bool" {
					ref, rctx, err = res.Manifest.Request(firestore.Op{Path: "bad/1", Old: map[string]any{}, Token: map[string]any{"p": []any{true}}})
					subj = rules.Ref{Type: "User", ID: "u1", Properties: map[string]any{"uid": "u1", "token": res.Manifest.ShapeToken(map[string]any{"p": []any{true}})}}
				} else {
					ref, rctx, err = res.Manifest.Request(firestore.Op{Path: "bad/1", Old: map[string]any{"p": []any{1.5}}})
					subj = rules.Ref{Type: "Guest", ID: "anon", Properties: map[string]any{}}
				}
				if err != nil {
					t.Fatal(err)
				}
				d, err := eng.Evaluate(t.Context(), rules.Request{Subject: subj, Action: "get", Resource: ref, Context: rctx})
				if err != nil {
					t.Fatal(err)
				}
				if d.Allow {
					t.Fatalf("%s: untranslated branch must fail closed, got allow=true", tc.name)
				}
			}
		})
	}
}
