package firestore_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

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

// TestFindNamesAndNumbersAlone asks each condition in a rules file of its own, so
// that no other rule tells the import the type of a field: about the stored and the
// proposed document, about what get() finds and about a token's claims. The answers
// are those of Google's emulator. Whether 7 is 7.0 inside a list is left open.
func TestFindNamesAndNumbersAlone(t *testing.T) {
	docs := map[string]map[string]any{
		"both":      {"tags": []any{"a", int64(7)}},
		"turned":    {"tags": []any{int64(7), "a"}},
		"text":      {"tags": []any{"a"}},
		"number":    {"tags": []any{int64(7)}},
		"digits":    {"tags": []any{"7"}},
		"digits7":   {"tags": []any{"7", int64(7)}},
		"two":       {"tags": []any{"a", "b"}},
		"nums":      {"tags": []any{int64(7), int64(8)}},
		"more":      {"tags": []any{"a", int64(7), "z"}},
		"more9":     {"tags": []any{"a", int64(7), int64(9)}},
		"half":      {"tags": []any{7.5, "a"}},
		"neg":       {"tags": []any{int64(-3), int64(0)}},
		"withnull":  {"tags": []any{"a", int64(7), nil}},
		"withbool":  {"tags": []any{"a", int64(7), true}},
		"withmap":   {"tags": []any{int64(7), "a", map[string]any{"a": int64(1)}}},
		"withlist":  {"tags": []any{"a", int64(7), []any{"a"}}},
		"twice":     {"tags": []any{"a", "a", int64(7), int64(7)}},
		"enc":       {"tags": []any{"n:7", "s:a"}},
		"empty":     {"tags": []any{}},
		"none":      {"tags": nil},
		"plain":     {"tags": "a"},
		"plain7":    {"tags": int64(7)},
		"truth":     {"tags": true},
		"map":       {"tags": map[string]any{"a": int64(1)}},
		"map7":      {"tags": map[string]any{"7": int64(1)}},
		"mapb":      {"tags": map[string]any{"b": "a"}},
		"nomap":     {"tags": map[string]any{}},
		"blanks":    {"tags": []any{""}},
		"missing":   {},
		"in_both":   {"meta": map[string]any{"tags": []any{"a", int64(7)}}},
		"in_text":   {"meta": map[string]any{"tags": []any{"a"}}},
		"in_number": {"meta": map[string]any{"tags": []any{int64(7)}}},
		"in_digits": {"meta": map[string]any{"tags": []any{"7"}}},
		"in_more":   {"meta": map[string]any{"tags": []any{"a", int64(7), "z"}}},
		"in_empty":  {"meta": map[string]any{"tags": []any{}}},
		"in_none":   {"meta": map[string]any{"tags": nil}},
		"in_plain":  {"meta": map[string]any{"tags": "a"}},
		"in_plain7": {"meta": map[string]any{"tags": int64(7)}},
		"in_map":    {"meta": map[string]any{"tags": map[string]any{"a": int64(1)}}},
		"in_map7":   {"meta": map[string]any{"tags": map[string]any{"7": int64(1)}}},
		"meta_text": {"meta": "a"},
		"one_a":     {"one": "a", "tags": []any{"a", int64(7)}},
		"one_7":     {"one": int64(7), "tags": []any{"a", int64(7)}},
		"one_s7":    {"one": "7", "tags": []any{"a", int64(7)}},
		"one_map":   {"one": "a", "tags": map[string]any{"a": int64(1)}},
		"one_7map":  {"one": int64(7), "tags": map[string]any{"7": int64(1), "a": int64(1)}},
		"one_nmap":  {"one": nil, "tags": map[string]any{"a": int64(1)}},
		"one_null":  {"one": nil, "tags": []any{"a", nil}},
		"one_b":     {"one": "b", "tags": []any{"a", "b"}},
	}
	findNamesAndNumbersAsk(t, docs, []findNamesAndNumbersCase{
		{"'a' in D.tags", "both turned text two more more9 half withnull withbool withmap withlist twice map one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"!('a' in D.tags)", "number digits digits7 nums neg enc empty map7 mapb nomap blanks"},
		{"7 in D.tags", "both turned number digits7 nums more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(7 in D.tags)", "text digits two half neg enc empty blanks one_null one_b"},
		{"'7' in D.tags", "digits digits7 map7 one_7map"},
		{"!('7' in D.tags)", "both turned text number two nums more more9 half neg withnull withbool withmap withlist twice enc empty map mapb nomap blanks one_a one_7 one_s7 one_map one_nmap one_null one_b"},
		{"0 in D.tags", "neg"},
		{"!(0 in D.tags)", "both turned text number digits digits7 two nums more more9 half withnull withbool withmap withlist twice enc empty blanks one_a one_7 one_s7 one_null one_b"},
		{"-3 in D.tags", "neg"},
		{"!(-3 in D.tags)", "both turned text number digits digits7 two nums more more9 half withnull withbool withmap withlist twice enc empty blanks one_a one_7 one_s7 one_null one_b"},
		{"'a' in D.tags || 7 in D.tags", "both turned text number digits7 two nums more more9 half withnull withbool withmap withlist twice map one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"'a' in D.tags && 7 in D.tags", "both turned more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!('a' in D.tags) && !(7 in D.tags)", "digits neg enc empty blanks"},
		{"D.tags.hasAny(['a', 7])", "both turned text number digits7 two nums more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAny(['a', 7]))", "digits neg enc empty blanks"},
		{"D.tags.hasAll(['a', 7])", "both turned more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAll(['a', 7]))", "text number digits digits7 two nums half neg enc empty blanks one_null one_b"},
		{"D.tags.hasOnly(['a', 7])", "both turned text number twice empty one_a one_7 one_s7"},
		{"!(D.tags.hasOnly(['a', 7]))", "digits digits7 two nums more more9 half neg withnull withbool withmap withlist enc blanks one_null one_b"},
		{"D.tags.hasAny([7, 'a'])", "both turned text number digits7 two nums more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAny([7, 'a']))", "digits neg enc empty blanks"},
		{"D.tags.hasAll([7, 'a'])", "both turned more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAll([7, 'a']))", "text number digits digits7 two nums half neg enc empty blanks one_null one_b"},
		{"D.tags.hasOnly([7, 'a'])", "both turned text number twice empty one_a one_7 one_s7"},
		{"!(D.tags.hasOnly([7, 'a']))", "digits digits7 two nums more more9 half neg withnull withbool withmap withlist enc blanks one_null one_b"},
		{"D.tags.hasAny(['7', 7])", "both turned number digits digits7 nums more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAny(['7', 7]))", "text two half neg enc empty blanks one_null one_b"},
		{"D.tags.hasAll(['7', 7])", "digits7"},
		{"!(D.tags.hasAll(['7', 7]))", "both turned text number digits two nums more more9 half neg withnull withbool withmap withlist twice enc empty blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasOnly(['7', 7])", "number digits digits7 empty"},
		{"!(D.tags.hasOnly(['7', 7]))", "both turned text two nums more more9 half neg withnull withbool withmap withlist twice enc blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasAny(['a', 'b'])", "both turned text two more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAny(['a', 'b']))", "number digits digits7 nums neg enc empty blanks"},
		{"D.tags.hasAll(['a', 'b'])", "two one_b"},
		{"!(D.tags.hasAll(['a', 'b']))", "both turned text number digits digits7 nums more more9 half neg withnull withbool withmap withlist twice enc empty blanks one_a one_7 one_s7 one_null"},
		{"D.tags.hasOnly(['a', 'b'])", "text two empty one_b"},
		{"!(D.tags.hasOnly(['a', 'b']))", "both turned number digits digits7 nums more more9 half neg withnull withbool withmap withlist twice enc blanks one_a one_7 one_s7 one_null"},
		{"D.tags.hasAny([7, 8])", "both turned number digits7 nums more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAny([7, 8]))", "text digits two half neg enc empty blanks one_null one_b"},
		{"D.tags.hasAll([7, 8])", "nums"},
		{"!(D.tags.hasAll([7, 8]))", "both turned text number digits digits7 two more more9 half neg withnull withbool withmap withlist twice enc empty blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasOnly([7, 8])", "number nums empty"},
		{"!(D.tags.hasOnly([7, 8]))", "both turned text digits digits7 two more more9 half neg withnull withbool withmap withlist twice enc blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasAny(['a'])", "both turned text two more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAny(['a']))", "number digits digits7 nums neg enc empty blanks"},
		{"D.tags.hasAll(['a'])", "both turned text two more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAll(['a']))", "number digits digits7 nums neg enc empty blanks"},
		{"D.tags.hasOnly(['a'])", "text empty"},
		{"!(D.tags.hasOnly(['a']))", "both turned number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasAny([7])", "both turned number digits7 nums more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAny([7]))", "text digits two half neg enc empty blanks one_null one_b"},
		{"D.tags.hasAll([7])", "both turned number digits7 nums more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"!(D.tags.hasAll([7]))", "text digits two half neg enc empty blanks one_null one_b"},
		{"D.tags.hasOnly([7])", "number empty"},
		{"!(D.tags.hasOnly([7]))", "both turned text digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc blanks one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasAny(['a']) || D.tags.hasAny([7])", "both turned text number digits7 two nums more more9 half withnull withbool withmap withlist twice one_a one_7 one_s7 one_null one_b"},
		{"D.tags.hasAll(['a']) && D.tags.hasAll([7])", "both turned more more9 withnull withbool withmap withlist twice one_a one_7 one_s7"},
		{"D.tags.hasOnly(['a', 7]) && 'a' in D.tags", "both turned text twice one_a one_7 one_s7"},
		{"'a' in D.meta.tags", "in_both in_text in_more in_map"},
		{"!('a' in D.meta.tags)", "in_number in_digits in_empty in_map7"},
		{"7 in D.meta.tags", "in_both in_number in_more"},
		{"!(7 in D.meta.tags)", "in_text in_digits in_empty"},
		{"D.meta.tags.hasAny(['a', 7])", "in_both in_text in_number in_more"},
		{"!(D.meta.tags.hasAny(['a', 7]))", "in_digits in_empty"},
		{"D.meta.tags.hasOnly(['a', 7])", "in_both in_text in_number in_empty"},
		{"!(D.meta.tags.hasOnly(['a', 7]))", "in_digits in_more"},
		{"D.meta.tags.hasAll([7, 'a'])", "in_both in_more"},
		{"!(D.meta.tags.hasAll([7, 'a']))", "in_text in_number in_digits in_empty"},
		{"D.tags in ['a', 7]", "plain plain7"},
		{"!(D.tags in ['a', 7])", "both turned text number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc empty none truth map map7 mapb nomap blanks one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"D.meta.tags in ['a', 7]", "in_plain in_plain7"},
		{"!(D.meta.tags in ['a', 7])", "in_both in_text in_number in_digits in_more in_empty in_none in_map in_map7"},
		{"D.meta.tags in [7, 8]", "in_plain7"},
		{"!(D.meta.tags in [7, 8])", "in_both in_text in_number in_digits in_more in_empty in_none in_plain in_map in_map7"},
		{"D.tags in [7, 8]", "plain7"},
		{"!(D.tags in [7, 8])", "both turned text number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc empty none plain truth map map7 mapb nomap blanks one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"D.tags in ['a', 'b']", "plain"},
		{"!(D.tags in ['a', 'b'])", "both turned text number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc empty none plain7 truth map map7 mapb nomap blanks one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"D.one in D.tags", "one_a one_7 one_map one_null one_b"},
		{"!(D.one in D.tags)", "one_s7"},
		{"D.tags.hasAny([D.one, 7])", "one_a one_7 one_s7 one_null one_b"},
		{"!(D.tags.hasAny([D.one, 7]))", ""},
		{"'' in D.tags", "blanks"},
		{"!('' in D.tags)", "both turned text number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice enc empty map map7 mapb nomap one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"'n:7' in D.tags", "enc"},
		{"!('n:7' in D.tags)", "both turned text number digits digits7 two nums more more9 half neg withnull withbool withmap withlist twice empty map map7 mapb nomap blanks one_a one_7 one_s7 one_map one_7map one_nmap one_null one_b"},
		{"'b' in D.tags", "two mapb one_b"},
		{"!('b' in D.tags)", "both turned text number digits digits7 nums more more9 half neg withnull withbool withmap withlist twice enc empty map map7 nomap blanks one_a one_7 one_s7 one_map one_7map one_nmap one_null"},
	})
}

// TestFindNamesAndNumbersMore asks about longer lists, values that stand twice in a
// rule's list, lists that begin with a value of another kind, names in other
// scripts or with a dot, a quote or a space, and lists two and three maps deep.
// The answers are those of Google's emulator.
func TestFindNamesAndNumbersMore(t *testing.T) {
	docs := map[string]map[string]any{
		"both":          {"tags": []any{"a", int64(7)}},
		"text":          {"tags": []any{"a"}},
		"number":        {"tags": []any{int64(7)}},
		"last":          {"tags": []any{"last"}},
		"nine":          {"tags": []any{int64(9)}},
		"all1":          {"tags": []any{"z1", int64(1), "z2", int64(2), "z3", "last"}},
		"all2":          {"tags": []any{"z1", int64(1), "z2", int64(2), int64(3), int64(9)}},
		"other":         {"tags": []any{"q", int64(5)}},
		"japan":         {"tags": []any{"編集者"}},
		"japan7":        {"tags": []any{"編集者", int64(7)}},
		"japan2":        {"tags": []any{"編集"}},
		"upper":         {"tags": []any{"A", int64(7)}},
		"null_first":    {"tags": []any{nil, "a", int64(9)}},
		"null_mid":      {"tags": []any{"q", nil, "last", int64(7)}},
		"bool_first":    {"tags": []any{true, false, "last", int64(9)}},
		"map_first":     {"tags": []any{map[string]any{"a": int64(1)}, "a", int64(9)}},
		"list_first":    {"tags": []any{[]any{"a", int64(9)}, int64(7), "a"}},
		"half_first":    {"tags": []any{1.5, "last", int64(9)}},
		"long":          {"tags": []any{int64(100), "x1", int64(102), "x3", int64(104), "x5", int64(106), "x7", int64(108), "x9", int64(110), "x11", int64(112), "x13", int64(114), "x15", int64(116), "x17", int64(118), "x19", "last", int64(9)}},
		"longer":        {"tags": []any{int64(100), "x1", int64(102), "x3", int64(104), "x5", int64(106), "x7", int64(108), "x9", int64(110), "x11", int64(112), "x13", int64(114), "x15", int64(116), "x17", int64(118), "x19", int64(100), "x1", int64(102), "x3", int64(104), "x5", int64(106), "x7", int64(108), "x9", int64(110), "x11", int64(112), "x13", int64(114), "x15", int64(116), "x17", int64(118), "x19", "a", int64(7)}},
		"dots":          {"tags": []any{"a.b", "reports.read"}},
		"quote":         {"tags": []any{"it's", "a b"}},
		"big":           {"tags": []any{int64(9007199254740993)}},
		"big_near":      {"tags": []any{int64(9007199254740992)}},
		"empty":         {"tags": []any{}},
		"map_dot":       {"tags": map[string]any{"reports.read": false, "a": int64(1)}},
		"map_nested":    {"tags": map[string]any{"reports": map[string]any{"read": true}}},
		"map_japan":     {"tags": map[string]any{"編集者": int64(1)}},
		"map_null":      {"tags": map[string]any{"last": nil}},
		"map_quote":     {"tags": map[string]any{"it's": int64(1), "a b": int64(2)}},
		"map_upper":     {"tags": map[string]any{"A": int64(1)}},
		"map_many":      {"tags": map[string]any{"k0": int64(0), "k1": int64(1), "k2": int64(2), "k3": int64(3), "k4": int64(4), "k5": int64(5), "k6": int64(6), "k7": int64(7), "k8": int64(8), "k9": int64(9), "k10": int64(10), "k11": int64(11), "last": int64(0)}},
		"missing":       {},
		"deep_both":     {"outer": map[string]any{"inner": map[string]any{"tags": []any{"a", int64(7)}}}},
		"deeper_both":   {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{"a", int64(7)}}}}},
		"deep_text":     {"outer": map[string]any{"inner": map[string]any{"tags": []any{"a"}}}},
		"deeper_text":   {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{"a"}}}}},
		"deep_number":   {"outer": map[string]any{"inner": map[string]any{"tags": []any{int64(7)}}}},
		"deeper_number": {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{int64(7)}}}}},
		"deep_more":     {"outer": map[string]any{"inner": map[string]any{"tags": []any{"a", int64(7), "z"}}}},
		"deeper_more":   {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{"a", int64(7), "z"}}}}},
		"deep_digits":   {"outer": map[string]any{"inner": map[string]any{"tags": []any{"7"}}}},
		"deeper_digits": {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{"7"}}}}},
		"deep_empty":    {"outer": map[string]any{"inner": map[string]any{"tags": []any{}}}},
		"deeper_empty":  {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": []any{}}}}},
		"deep_map":      {"outer": map[string]any{"inner": map[string]any{"tags": map[string]any{"a": int64(1)}}}},
		"deeper_map":    {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": map[string]any{"a": int64(1)}}}}},
		"deep_null":     {"outer": map[string]any{"inner": map[string]any{"tags": nil}}},
		"deeper_null":   {"outer": map[string]any{"inner": map[string]any{"more": map[string]any{"tags": nil}}}},
		"deep_half":     {"outer": map[string]any{"inner": "a"}},
		"deep_none":     {"outer": map[string]any{"tags": []any{"a", int64(7)}}},
	}
	findNamesAndNumbersAsk(t, docs, []findNamesAndNumbersCase{
		{"D.tags.hasAny(['a', 7, 'a'])", "both text number japan7 upper null_first null_mid map_first list_first longer"},
		{"!(D.tags.hasAny(['a', 7, 'a']))", "last nine all1 all2 other japan japan2 bool_first half_first long dots quote big big_near empty"},
		{"D.tags.hasAll(['a', 7, 'a'])", "both list_first longer"},
		{"!(D.tags.hasAll(['a', 7, 'a']))", "text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasOnly(['a', 7, 'a'])", "both text number empty"},
		{"!(D.tags.hasOnly(['a', 7, 'a']))", "last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny([7, 7])", "both number japan7 upper null_mid list_first longer"},
		{"!(D.tags.hasAny([7, 7]))", "text last nine all1 all2 other japan japan2 null_first bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasAll([7, 7])", "both number japan7 upper null_mid list_first longer"},
		{"!(D.tags.hasAll([7, 7]))", "text last nine all1 all2 other japan japan2 null_first bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasOnly([7, 7])", "number empty"},
		{"!(D.tags.hasOnly([7, 7]))", "both text last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny(['a', 'a', 7, 7, 'a', 7])", "both text number japan7 upper null_first null_mid map_first list_first longer"},
		{"!(D.tags.hasAny(['a', 'a', 7, 7, 'a', 7]))", "last nine all1 all2 other japan japan2 bool_first half_first long dots quote big big_near empty"},
		{"D.tags.hasAll(['a', 'a', 7, 7, 'a', 7])", "both list_first longer"},
		{"!(D.tags.hasAll(['a', 'a', 7, 7, 'a', 7]))", "text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasOnly(['a', 'a', 7, 7, 'a', 7])", "both text number empty"},
		{"!(D.tags.hasOnly(['a', 'a', 7, 7, 'a', 7]))", "last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny(['z1', 1, 'z2', 2, 'z3', 'last'])", "last all1 all2 null_mid bool_first half_first long"},
		{"!(D.tags.hasAny(['z1', 1, 'z2', 2, 'z3', 'last']))", "both text number nine other japan japan7 japan2 upper null_first map_first list_first longer dots quote big big_near empty"},
		{"D.tags.hasAll(['z1', 1, 'z2', 2, 'z3', 'last'])", "all1"},
		{"!(D.tags.hasAll(['z1', 1, 'z2', 2, 'z3', 'last']))", "both text number last nine all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly(['z1', 1, 'z2', 2, 'z3', 'last'])", "last all1 empty"},
		{"!(D.tags.hasOnly(['z1', 1, 'z2', 2, 'z3', 'last']))", "both text number nine all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny([1, 'z1', 2, 'z2', 3, 9])", "nine all1 all2 null_first bool_first map_first half_first long"},
		{"!(D.tags.hasAny([1, 'z1', 2, 'z2', 3, 9]))", "both text number last other japan japan7 japan2 upper null_mid list_first longer dots quote big big_near empty"},
		{"D.tags.hasAll([1, 'z1', 2, 'z2', 3, 9])", "all2"},
		{"!(D.tags.hasAll([1, 'z1', 2, 'z2', 3, 9]))", "both text number last nine all1 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly([1, 'z1', 2, 'z2', 3, 9])", "nine all2 empty"},
		{"!(D.tags.hasOnly([1, 'z1', 2, 'z2', 3, 9]))", "both text number last all1 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny(['編集者', 7])", "both number japan japan7 upper null_mid list_first longer"},
		{"!(D.tags.hasAny(['編集者', 7]))", "text last nine all1 all2 other japan2 null_first bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasAll(['編集者', 7])", "japan7"},
		{"!(D.tags.hasAll(['編集者', 7]))", "both text number last nine all1 all2 other japan japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly(['編集者', 7])", "number japan japan7 empty"},
		{"!(D.tags.hasOnly(['編集者', 7]))", "both text last nine all1 all2 other japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny(['A', 7])", "both number japan7 upper null_mid list_first longer"},
		{"!(D.tags.hasAny(['A', 7]))", "text last nine all1 all2 other japan japan2 null_first bool_first map_first half_first long dots quote big big_near empty"},
		{"D.tags.hasAll(['A', 7])", "upper"},
		{"!(D.tags.hasAll(['A', 7]))", "both text number last nine all1 all2 other japan japan7 japan2 null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly(['A', 7])", "number upper empty"},
		{"!(D.tags.hasOnly(['A', 7]))", "both text last nine all1 all2 other japan japan7 japan2 null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny(['a.b', 7])", "both number japan7 upper null_mid list_first longer dots"},
		{"!(D.tags.hasAny(['a.b', 7]))", "text last nine all1 all2 other japan japan2 null_first bool_first map_first half_first long quote big big_near empty"},
		{"D.tags.hasAll(['a.b', 7])", ""},
		{"!(D.tags.hasAll(['a.b', 7]))", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly(['a.b', 7])", "number empty"},
		{"!(D.tags.hasOnly(['a.b', 7]))", "both text last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near"},
		{"D.tags.hasAny([9007199254740993, 'a'])", "both text null_first map_first list_first longer big"},
		{"!(D.tags.hasAny([9007199254740993, 'a']))", "number last nine all1 all2 other japan japan7 japan2 upper null_mid bool_first half_first long dots quote big_near empty"},
		{"D.tags.hasAll([9007199254740993, 'a'])", ""},
		{"!(D.tags.hasAll([9007199254740993, 'a']))", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty"},
		{"D.tags.hasOnly([9007199254740993, 'a'])", "text big empty"},
		{"!(D.tags.hasOnly([9007199254740993, 'a']))", "both number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big_near"},
		{"'last' in D.tags", "last all1 null_mid bool_first half_first long map_null map_many"},
		{"!('last' in D.tags)", "both text number nine all2 other japan japan7 japan2 upper null_first map_first list_first longer dots quote big big_near empty map_dot map_nested map_japan map_quote map_upper"},
		{"9 in D.tags", "nine all2 null_first bool_first map_first half_first long"},
		{"!(9 in D.tags)", "both text number last all1 other japan japan7 japan2 upper null_mid list_first longer dots quote big big_near empty"},
		{"'編集者' in D.tags", "japan japan7 map_japan"},
		{"!('編集者' in D.tags)", "both text number last nine all1 all2 other japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty map_dot map_nested map_null map_quote map_upper map_many"},
		{"'A' in D.tags", "upper map_upper"},
		{"!('A' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty map_dot map_nested map_japan map_null map_quote map_many"},
		{"'reports.read' in D.tags", "dots map_dot"},
		{"!('reports.read' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer quote big big_near empty map_nested map_japan map_null map_quote map_upper map_many"},
		{"'reports' in D.tags", "map_nested"},
		{"!('reports' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty map_dot map_japan map_null map_quote map_upper map_many"},
		{"'read' in D.tags", ""},
		{"!('read' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty map_dot map_nested map_japan map_null map_quote map_upper map_many"},
		{"'a.b' in D.tags", "dots"},
		{"!('a.b' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer quote big big_near empty map_dot map_nested map_japan map_null map_quote map_upper map_many"},
		{"'it\\'s' in D.tags", "quote map_quote"},
		{"!('it\\'s' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots big big_near empty map_dot map_nested map_japan map_null map_upper map_many"},
		{"'a b' in D.tags", "quote map_quote"},
		{"!('a b' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots big big_near empty map_dot map_nested map_japan map_null map_upper map_many"},
		{"9007199254740993 in D.tags", "big"},
		{"!(9007199254740993 in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big_near empty"},
		{"'reports.read' in D.tags && 'a' in D.tags", "map_dot"},
		{"!('reports.read' in D.tags && 'a' in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_first null_mid bool_first map_first list_first half_first long longer dots quote big big_near empty map_nested map_japan map_null map_quote map_upper map_many"},
		{"'a' in D.tags && 9 in D.tags", "null_first map_first"},
		{"!('a' in D.tags && 9 in D.tags)", "both text number last nine all1 all2 other japan japan7 japan2 upper null_mid bool_first list_first half_first long longer dots quote big big_near empty map_nested map_japan map_null map_quote map_upper map_many"},
		{"'a' in D.outer.inner.tags", "deep_both deep_text deep_more deep_map"},
		{"!('a' in D.outer.inner.tags)", "deep_number deep_digits deep_empty"},
		{"7 in D.outer.inner.tags", "deep_both deep_number deep_more"},
		{"!(7 in D.outer.inner.tags)", "deep_text deep_digits deep_empty"},
		{"D.outer.inner.tags.hasAny(['a', 7])", "deep_both deep_text deep_number deep_more"},
		{"!(D.outer.inner.tags.hasAny(['a', 7]))", "deep_digits deep_empty"},
		{"D.outer.inner.tags.hasAll(['a', 7])", "deep_both deep_more"},
		{"!(D.outer.inner.tags.hasAll(['a', 7]))", "deep_text deep_number deep_digits deep_empty"},
		{"D.outer.inner.tags.hasOnly(['a', 7])", "deep_both deep_text deep_number deep_empty"},
		{"!(D.outer.inner.tags.hasOnly(['a', 7]))", "deep_more deep_digits"},
		{"'a' in D.outer.inner.more.tags", "deeper_both deeper_text deeper_more deeper_map"},
		{"!('a' in D.outer.inner.more.tags)", "deeper_number deeper_digits deeper_empty"},
		{"7 in D.outer.inner.more.tags", "deeper_both deeper_number deeper_more"},
		{"!(7 in D.outer.inner.more.tags)", "deeper_text deeper_digits deeper_empty"},
		{"D.outer.inner.more.tags.hasAny(['a', 7])", "deeper_both deeper_text deeper_number deeper_more"},
		{"!(D.outer.inner.more.tags.hasAny(['a', 7]))", "deeper_digits deeper_empty"},
		{"D.outer.inner.more.tags.hasAll(['a', 7])", "deeper_both deeper_more"},
		{"!(D.outer.inner.more.tags.hasAll(['a', 7]))", "deeper_text deeper_number deeper_digits deeper_empty"},
		{"D.outer.inner.more.tags.hasOnly(['a', 7])", "deeper_both deeper_text deeper_number deeper_empty"},
		{"!(D.outer.inner.more.tags.hasOnly(['a', 7]))", "deeper_more deeper_digits"},
	})
}

// findNamesAndNumbersCase is a condition, with D for the document or the token that
// it reads, and the names of the documents that Firestore says yes to.
type findNamesAndNumbersCase struct{ cond, yes string }

// findNamesAndNumbersAsk asks each condition in a rules file of its own, in every
// place that a list can come from.
func findNamesAndNumbersAsk(t *testing.T, docs map[string]map[string]any, cases []findNamesAndNumbersCase) {
	t.Helper()
	for _, tc := range cases {
		for _, data := range []string{
			"resource.data", "request.resource.data", "request.auth.token",
			"get(/databases/$(database)/documents/teams/$(id)).data",
		} {
			action := "get"
			if data == "request.resource.data" {
				action = "create"
			}
			res := findNamesAndNumbersTranslate(t, "match /c/{id} { allow "+action+": if "+
				strings.ReplaceAll(tc.cond, "D.", data+".")+"; }\nmatch /teams/{id} { allow delete; }")
			// These may be reported, and may say no where Firestore says yes.
			unsure := strings.Contains(tc.cond, "D.one") || strings.HasPrefix(tc.cond, "!(D.tags in [") || strings.HasPrefix(tc.cond, "!(D.meta.tags in [")
			if len(res.Report.Issues) != 0 {
				if unsure || strings.HasSuffix(tc.cond, ".tags in ['a', 7]") {
					continue
				}
				t.Errorf("%s of %s isn't translated: %+v", tc.cond, data, res.Report.Issues)
				continue
			}
			eng, m := findNamesAndNumbersEngine(t, res)
			loader := rules.MapLoader{}
			for name, doc := range docs {
				ref, _, err := m.Request(firestore.Op{Path: "teams/" + name, Old: doc})
				if err != nil {
					t.Fatal(err)
				}
				loader[types.NewEntityUID(types.EntityType(ref.Type), types.String(ref.ID))] = rules.Loaded{
					Attrs: doc, Parents: []types.EntityUID{types.NewEntityUID("Collection", "teams")},
				}
			}
			eng.Loader = loader
			allowed := strings.Fields(tc.yes)
			for name, doc := range docs {
				claims := map[string]any{}
				op := firestore.Op{Path: "c/" + name, UID: "ann", Old: map[string]any{}, Read: func(p string) (map[string]any, error) {
					return docs[strings.TrimPrefix(p, "teams/")], nil
				}}
				switch data {
				case "resource.data":
					op.Old = doc
				case "request.resource.data":
					op.Old, op.Next = nil, doc
				case "request.auth.token":
					claims = doc
				}
				op.Token = claims
				ref, rctx, err := m.Request(op)
				if err != nil {
					t.Fatalf("%s of %s with %s: %v", tc.cond, data, name, err)
				}
				d, err := eng.Evaluate(t.Context(), rules.Request{
					Subject: rules.Ref{Type: "User", ID: "ann", Properties: map[string]any{"uid": "ann", "token": m.ShapeToken(claims)}},
					Action:  action, Resource: ref, Context: rctx,
				})
				if err != nil && !rules.IsBadInput(err) {
					t.Fatalf("%s of %s with %s: %v", tc.cond, data, name, err)
				}
				if want := slices.Contains(allowed, name); d.Allow != want && (d.Allow || !unsure) {
					t.Errorf("%s of %s with %s: got %v, want %v", tc.cond, data, name, d.Allow, want)
				}
			}
		}
	}
}

// findNamesAndNumbersEngine loads the rules from a directory, as the rules service does.
func findNamesAndNumbersEngine(t *testing.T, res *firestore.Result) (*rules.Engine, *firestore.Manifest) {
	t.Helper()
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs), m
}
