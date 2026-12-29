package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const formRulesHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

var formAt = time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)

type formImported struct {
	res *firestore.Result
	rs  *rules.RuleSet
	m   *firestore.Manifest
	src string
}

func formLoadRules(t *testing.T, lines ...string) formImported {
	t.Helper()
	src := formRulesHead + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return formImported{res: res, rs: rs, m: m, src: src}
}

func (fi formImported) requireTranslated(t *testing.T) {
	t.Helper()
	r := fi.res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("expected full translation, got translated=%d partial=%d dropped=%d\n%s\n%s",
			r.Translated, r.Partial, r.Dropped, r.Markdown(), fi.src)
	}
}

func (fi formImported) ask(t *testing.T, c FirestoreCase) bool {
	t.Helper()
	if err := c.Check(); err != nil {
		t.Fatalf("invalid FirestoreCase: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return AskFirestoreRules(ctx, fi.rs, fi.m, c, formAt)
}

func formRandTag(r *rand.Rand) string {
	return fmt.Sprintf("t%x", r.Uint32())
}

// TestFormDemo prints a human-readable before/after demonstration of importing
// a form rule using matches() and trim().size() and evaluating valid and invalid
// submissions.
func TestFormDemo(t *testing.T) {
	imp := formLoadRules(t,
		"match /submissions/{id} {",
		"  allow create: if request.resource.data.email.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$') &&",
		"    request.resource.data.name.trim().size() > 0;",
		"}",
	)

	fmt.Println("rule: allow create: if request.resource.data.email.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$') && request.resource.data.name.trim().size() > 0;")
	fmt.Printf("import: %d translated, %d dropped\n", imp.res.Report.Translated, imp.res.Report.Dropped)

	verdict := func(allow bool) string {
		if allow {
			return "allowed"
		}
		return "refused"
	}
	cases := []struct {
		label string
		data  map[string]any
		want  bool
	}{
		{`email="ada@example.com", name="  Ada  "`, map[string]any{"email": "ada@example.com", "name": "  Ada  "}, true},
		{`email="not-an-email", name="Ada"`, map[string]any{"email": "not-an-email", "name": "Ada"}, false},
		{`email="ada@example.com", name="   \t\n "`, map[string]any{"email": "ada@example.com", "name": "   \t\n "}, false},
		{`email="ada@example.com", name=123`, map[string]any{"email": "ada@example.com", "name": int64(123)}, false},
		{`email=null, name="Ada"`, map[string]any{"email": nil, "name": "Ada"}, false},
	}
	got := make([]bool, len(cases))
	for i, tc := range cases {
		got[i] = imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "submissions/demo", Data: tc.data}},
		})
		fmt.Printf("create %s -> %s\n", tc.label, verdict(got[i]))
	}

	imp.requireTranslated(t)
	for i, tc := range cases {
		if got[i] != tc.want {
			t.Errorf("create %s: got %s, want %s", tc.label, verdict(got[i]), verdict(tc.want))
		}
	}
}

// TestFormRegexPatternsWholeTextAndNegation verifies RE2 features (character
// classes, quantifiers {m,n}, alternation with and without parens, \d/\w/\s,
// (?s) vs default newline handling, (?i)), whole-string matching, negation !,
// and fail-closed behavior for missing and non-text values.
func TestFormRegexPatternsWholeTextAndNegation(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	field := formRandTag(rng)
	tokA := fmt.Sprintf("a%03d", rng.IntN(900)+100)
	tokB := fmt.Sprintf("b%03d", rng.IntN(900)+100)

	patternCases := []struct {
		name  string
		pat   string // Firestore rule string literal content (already escaped for rules source)
		allow []string
		deny  []string
	}{
		{
			name:  "email_char_classes",
			pat:   `^[^@ ]+@[^@ ]+[.][^@ ]+$`,
			allow: []string{tokA + "@example.com", "u+1@sub.domain.org"},
			deny:  []string{"", "noat.com", "a @b.c", "a@b .c", "a@b@c.com", "a@nodot", "a@b.", "@b.c", "a@b.c "},
		},
		{
			name:  "quantifier_bounds_2_to_4",
			pat:   `^[a-z]{2,4}$`,
			allow: []string{"ab", "abc", "abcd"},
			deny:  []string{"", "a", "abcde", "AB", "a1"},
		},
		{
			name:  "alternation_grouped",
			pat:   `(open|closed)`,
			allow: []string{"open", "closed"},
			deny:  []string{"", "opened", "preopen", "closed!", "open|closed", "open\n"},
		},
		{
			name:  "alternation_ungrouped_whole_match",
			pat:   `open|closed`,
			allow: []string{"open", "closed"},
			deny:  []string{"open-extra", "pre-closed", "xopen", "closedx"},
		},
		{
			name:  "digits_and_word_escapes",
			pat:   `^\\d{3}-\\d{2}$`,
			allow: []string{"012-34", fmt.Sprintf("%03d-%02d", rng.IntN(1000), rng.IntN(100))},
			deny:  []string{"12-34", "1234-56", "123-4", "123-456", "abc-de", "012-34\n"},
		},
		{
			name:  "dot_without_s_flag_refuses_newline",
			pat:   `^a.+b$`,
			allow: []string{"axb", "a" + tokA + "b"},
			deny:  []string{"ab", "a\nb", "a" + tokA + "\nb"},
		},
		{
			name:  "dot_with_s_flag_allows_newline",
			pat:   `(?s)^a.+b$`,
			allow: []string{"axb", "a\nb", "a" + tokA + "\n" + tokB + "b"},
			deny:  []string{"ab", "xa\nb", "a\nby"},
		},
		{
			name:  "case_insensitive_flag",
			pat:   `(?i)^[a-z]{2,4}$`,
			allow: []string{"ab", "AbCd", "XY"},
			deny:  []string{"a", "AbCdE", "a1"},
		},
		{
			name:  "whole_string_without_anchors",
			pat:   `[a-z]+`,
			allow: []string{"abc", "z"},
			deny:  []string{"", "1abc", "abc1", "abc\n", "\nabc", "a b"},
		},
	}

	for _, tc := range patternCases {
		t.Run(tc.name, func(t *testing.T) {
			impPos := formLoadRules(t,
				fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.%s.matches('%s'); }", field, tc.pat),
			)
			impPos.requireTranslated(t)
			impNeg := formLoadRules(t,
				fmt.Sprintf("match /items/{id} { allow create: if !request.resource.data.%s.matches('%s'); }", field, tc.pat),
			)
			impNeg.requireTranslated(t)

			for _, s := range tc.allow {
				c := FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/a1", Data: map[string]any{field: s}}}}
				if !impPos.ask(t, c) {
					t.Errorf("pattern %q refused matching %q", tc.pat, s)
				}
				if impNeg.ask(t, c) {
					t.Errorf("!pattern %q allowed matching %q", tc.pat, s)
				}
			}
			for _, s := range tc.deny {
				c := FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/d1", Data: map[string]any{field: s}}}}
				if impPos.ask(t, c) {
					t.Errorf("pattern %q allowed non-matching %q", tc.pat, s)
				}
				if !impNeg.ask(t, c) {
					t.Errorf("!pattern %q refused non-matching %q", tc.pat, s)
				}
			}
		})
	}

	t.Run("missing_and_non_text_refused_with_and_without_bang", func(t *testing.T) {
		nonTexts := []struct {
			name    string
			present bool
			val     any
		}{
			{"missing", false, nil},
			{"null", true, nil},
			{"int", true, int64(42)},
			{"float", true, float64(3.5)},
			{"bool", true, true},
			{"list", true, []any{"abc"}},
			{"map", true, map[string]any{"k": "v"}},
		}
		rulesList := []struct {
			name string
			cond string
		}{
			{"matches_any", fmt.Sprintf("request.resource.data.%s.matches('(?s)^.*$')", field)},
			{"not_matches", fmt.Sprintf("!request.resource.data.%s.matches('^[a-z]+$')", field)},
			{"trim_size_ge_0", fmt.Sprintf("request.resource.data.%s.trim().size() >= 0", field)},
			{"not_trim_size_eq", fmt.Sprintf("!(request.resource.data.%s.trim().size() == 5)", field)},
			{"trim_ne_str", fmt.Sprintf("request.resource.data.%s.trim() != 'x'", field)},
			{"not_trim_matches", fmt.Sprintf("!request.resource.data.%s.trim().matches('^a$')", field)},
		}
		for _, rl := range rulesList {
			imp := formLoadRules(t, "match /items/{id} { allow create: if "+rl.cond+"; }")
			imp.requireTranslated(t)
			for _, nt := range nonTexts {
				doc := map[string]any{"other": "ok"}
				if nt.present {
					doc[field] = nt.val
				}
				if imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/nt", Data: doc}}}) {
					t.Fatalf("%s wrongly allowed non-text %s (%T)", rl.name, nt.name, nt.val)
				}
			}
		}
	})
}

type formLogLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l formLogLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	for _, ti := range l.m.Types {
		if ti.Name != string(uid.Type) || ti.Collection == "" {
			continue
		}
		ev, _, ok, err := l.log.Latest(ctx, ti.Collection+"/"+string(uid.ID))
		if err != nil || !ok {
			return nil, err
		}
		doc, err := ev.Document()
		if err != nil {
			return nil, err
		}
		return &rules.Loaded{
			Attrs:   doc.New,
			Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", cedar.String(ti.Collection))},
		}, nil
	}
	return nil, nil
}

func formHTTPJSON(t *testing.T, srvURL string, claims *Claims, method, path string, body any) (int, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, srvURL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if claims != nil {
		req.Header.Set(PayloadHeader, token(*claims))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestFormAllTextSourcesAtAnyDepth verifies matches() and trim() on new document
// fields, stored document fields, get() document fields (at depth 1, 2, and 3),
// path wildcards and request.resource.id, claims (top-level and nested), and
// request.auth.uid, plus live HTTP Data API requests.
func TestFormAllTextSourcesAtAnyDepth(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	f1, f2, f3 := formRandTag(rng), formRandTag(rng), formRandTag(rng)

	t.Run("new_and_stored_nested_and_trim", func(t *testing.T) {
		imp := formLoadRules(t,
			"match /orgs/{org}/items/{id} {",
			fmt.Sprintf("  allow create: if request.resource.data.%s.%s.%s.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$') &&", f1, f2, f3),
			fmt.Sprintf("    request.resource.data.%s.label.trim().size() >= 2 &&", f1),
			fmt.Sprintf("    request.resource.data.%s.label.trim().size() <= 4 &&", f1),
			fmt.Sprintf("    request.resource.data.%s.label.trim().matches('^[a-z é]+$');", f1),
			fmt.Sprintf("  allow get: if resource.data.%s.status.matches('^(open|closed)$') &&", f1),
			fmt.Sprintf("    resource.data.%s.note.trim() == 'ok' &&", f1),
			fmt.Sprintf("    resource.data.%s.note.trim().matches('^ok$');", f1),
			fmt.Sprintf("  allow update: if resource.data.%s.note.trim().size() > 0 &&", f1),
			fmt.Sprintf("    !request.resource.data.%s.note.trim().matches('^bad$');", f1),
			fmt.Sprintf("  allow delete: if resource.data.%s.note.trim() != '';", f1),
			"}",
		)
		imp.requireTranslated(t)

		mkNew := func(email, label string) map[string]any {
			return map[string]any{
				f1: map[string]any{
					f2:      map[string]any{f3: email},
					"label": label,
				},
			}
		}
		// Valid depth-3 email + trimmed BMP unicode "café" (len 4, at upper bound).
		if !imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i1", Data: mkNew("a@b.co", "  café \t\n")}},
		}) {
			t.Fatal("valid depth-3 email and trimmed 4-char label refused")
		}
		// At lower bound (len 2 after trim) with internal space preserved ("a b" = 3).
		if !imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i2", Data: mkNew("x@y.zz", "\r\n ab \t")}},
		}) {
			t.Fatal("valid 2-char trimmed label refused")
		}
		// Below lower bound (len 1 after trim): refused.
		if imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i3", Data: mkNew("x@y.zz", "  a  ")}},
		}) {
			t.Fatal("1-char trimmed label allowed when >= 2 required")
		}
		// Above upper bound (len 5 after trim): refused.
		if imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i4", Data: mkNew("x@y.zz", " abcde ")}},
		}) {
			t.Fatal("5-char trimmed label allowed when <= 4 required")
		}
		// Whitespace-only label: refused.
		if imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i5", Data: mkNew("x@y.zz", " \t\r\n ")}},
		}) {
			t.Fatal("whitespace-only label allowed")
		}
		// Bad depth-3 email: refused.
		if imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/i6", Data: mkNew("bad email@b.co", " ab ")}},
		}) {
			t.Fatal("bad depth-3 email allowed")
		}

		// Stored doc on get: nested matches + trim == 'ok'.
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/g1": {f1: map[string]any{"status": "open", "note": " \tok\n "}}},
			Get:       "orgs/acme/items/g1",
		}) {
			t.Fatal("valid stored nested doc refused on get")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/g2": {f1: map[string]any{"status": "pending", "note": "ok"}}},
			Get:       "orgs/acme/items/g2",
		}) {
			t.Fatal("invalid stored status allowed on get")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/g3": {f1: map[string]any{"status": "open", "note": "  no  "}}},
			Get:       "orgs/acme/items/g3",
		}) {
			t.Fatal("wrong stored trimmed note allowed on get")
		}

		// Update: stored trimmed note non-empty + new trimmed note != 'bad'.
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/u1": {f1: map[string]any{"note": " hi "}}},
			Writes:    []FirestoreWrite{{Op: "update", Path: "orgs/acme/items/u1", Data: map[string]any{f1: map[string]any{"note": " good "}}}},
		}) {
			t.Fatal("valid update refused")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/u2": {f1: map[string]any{"note": " hi "}}},
			Writes:    []FirestoreWrite{{Op: "update", Path: "orgs/acme/items/u2", Data: map[string]any{f1: map[string]any{"note": "  bad\t"}}}},
		}) {
			t.Fatal("update with trimmed 'bad' allowed by !matches")
		}

		// Delete: stored trimmed note != ''.
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/d1": {f1: map[string]any{"note": " x "}}},
			Writes:    []FirestoreWrite{{Op: "delete", Path: "orgs/acme/items/d1"}},
		}) {
			t.Fatal("delete with non-empty trimmed note refused")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"orgs/acme/items/d2": {f1: map[string]any{"note": " \t\n "}}},
			Writes:    []FirestoreWrite{{Op: "delete", Path: "orgs/acme/items/d2"}},
		}) {
			t.Fatal("delete with whitespace-only note allowed")
		}
	})

	t.Run("get_lookup_at_any_depth", func(t *testing.T) {
		imp := formLoadRules(t,
			"match /orgs/{org}/items/{id} {",
			"  allow create: if get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.enabled == true &&",
			fmt.Sprintf("    get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.%s.matches('^\\\\d{2,4}$') &&", f1, f2),
			fmt.Sprintf("    get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.tag.trim() == 'ok' &&", f1),
			fmt.Sprintf("    get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.tag.trim().matches('^ok$') &&", f1),
			fmt.Sprintf("    get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.tag.trim().size() > 0;", f1),
			"  allow get: if !get(/databases/$(database)/documents/orgs/$(org)/cfg/$(id)).data.status.matches('^(locked|archived)$');",
			"}",
		)
		imp.requireTranslated(t)

		docs := map[string]map[string]any{
			"orgs/acme/cfg/ok":    {"enabled": true, f1: map[string]any{f2: "2026", "tag": " ok "}},
			"orgs/acme/cfg/bad":   {"enabled": true, f1: map[string]any{f2: "12345", "tag": " ok "}},
			"orgs/acme/cfg/ws":    {"enabled": true, f1: map[string]any{f2: "42", "tag": "   "}},
			"orgs/acme/cfg/num":   {"enabled": true, f1: map[string]any{f2: int64(42), "tag": " ok "}},
			"orgs/acme/cfg/flat":  {"enabled": true, f1: "not-a-map"},
			"orgs/acme/cfg/empty": {"enabled": true, f1: map[string]any{}},
			"orgs/acme/cfg/nof":   {"enabled": true},
			"orgs/acme/cfg/open":  {"status": "open"},
			"orgs/acme/cfg/lock":  {"status": "locked"},
			"orgs/acme/cfg/nstr":  {"status": int64(1)},
			"orgs/acme/items/g1":  {"v": 1},
		}
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: docs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/c1", Data: map[string]any{"cfgId": "ok"}}},
		}) {
			t.Fatal("valid nested get() matches+trim refused")
		}
		for _, cfgID := range []string{"bad", "ws", "num", "flat", "empty", "nof", "missing", "ok/slash"} {
			if imp.ask(t, FirestoreCase{
				UID:       "alice",
				Documents: docs,
				Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/c2", Data: map[string]any{"cfgId": cfgID}}},
			}) {
				t.Fatalf("get() cfgId=%s wrongly allowed", cfgID)
			}
		}
		// Negated get() matches: "open" allowed, "locked" refused, non-string and missing doc refused!
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Get: "orgs/acme/items/open"}) {
			t.Fatal("!get().status.matches('^(locked|archived)$') refused status='open'")
		}
		for _, itemID := range []string{"lock", "nstr", "nope"} {
			if imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Get: "orgs/acme/items/" + itemID}) {
				t.Fatalf("!get().status.matches('^(locked|archived)$') wrongly allowed cfg %s", itemID)
			}
		}
		// get() of the document being created fails closed even under !.
		impSelf := formLoadRules(t,
			"match /items/{id} { allow create: if !get(/databases/$(database)/documents/items/$(id)).data.s.matches('^x$'); }",
		)
		impSelf.requireTranslated(t)
		if impSelf.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/s1", Data: map[string]any{"s": "y"}}}}) {
			t.Fatal("!get() of doc being created wrongly allowed")
		}
	})

	t.Run("path_wildcards_claims_and_uid", func(t *testing.T) {
		imp := formLoadRules(t,
			"match /orgs/{org}/items/{id} {",
			"  allow create: if org.matches('^[a-z]{2,4}$') &&",
			"    org.trim().matches('^[a-z]{2,4}$') &&",
			"    id.matches('^item-\\\\d{2,3}$') &&",
			"    request.resource.id.trim().size() >= 7 &&",
			"    request.auth.uid.matches('^u-[a-z]{2,5}$') &&",
			"    request.auth.uid.trim().size() >= 4 &&",
			fmt.Sprintf("    request.auth.token.%s.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$') &&", f1),
			fmt.Sprintf("    request.auth.token.%s.%s.trim().size() >= 5 &&", f2, f3),
			fmt.Sprintf("    request.auth.token.%s.%s.trim().matches('^(admin|editor)$');", f2, f3),
			"}",
		)
		imp.requireTranslated(t)

		goodClaims := map[string]any{
			f1: "ada@example.com",
			f2: map[string]any{f3: "  editor\t"},
		}
		if !imp.ask(t, FirestoreCase{
			UID:    "u-ada",
			Claims: goodClaims,
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/item-42", Data: map[string]any{}}},
		}) {
			t.Fatal("valid path/uid/claims refused")
		}
		// Bad org wildcard (length 5 > 4).
		if imp.ask(t, FirestoreCase{
			UID:    "u-ada",
			Claims: goodClaims,
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acmex/items/item-42", Data: map[string]any{}}},
		}) {
			t.Fatal("org wildcard > 4 chars allowed")
		}
		// Bad id wildcard (4 digits > 3).
		if imp.ask(t, FirestoreCase{
			UID:    "u-ada",
			Claims: goodClaims,
			Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/item-1234", Data: map[string]any{}}},
		}) {
			t.Fatal("id wildcard with 4 digits allowed")
		}
		// Bad uid / guest.
		for _, uid := range []string{"", "u-1", "u-abcdef"} {
			if imp.ask(t, FirestoreCase{
				UID:    uid,
				Claims: goodClaims,
				Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/item-42", Data: map[string]any{}}},
			}) {
				t.Fatalf("bad uid %q allowed", uid)
			}
		}
		// Bad / missing / non-string claims.
		for _, claims := range []map[string]any{
			nil,
			{f1: "bad", f2: map[string]any{f3: "admin"}},
			{f1: int64(7), f2: map[string]any{f3: "admin"}},
			{f1: "ada@example.com", f2: map[string]any{f3: "  viewer "}},
			{f1: "ada@example.com", f2: map[string]any{f3: true}},
		} {
			if imp.ask(t, FirestoreCase{
				UID:    "u-ada",
				Claims: claims,
				Writes: []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/item-42", Data: map[string]any{}}},
			}) {
				t.Fatalf("bad claims %+v allowed", claims)
			}
		}
		// Negated claim and uid checks still fail closed for guests and non-string claims.
		impNeg := formLoadRules(t,
			fmt.Sprintf("match /c/{id} { allow get: if !request.auth.token.%s.matches('^bad$'); }", f1),
			"match /u/{id} { allow get: if !request.auth.uid.matches('^bad$'); }",
		)
		impNeg.requireTranslated(t)
		if impNeg.ask(t, FirestoreCase{UID: "", Documents: map[string]map[string]any{"c/1": {}}, Get: "c/1"}) {
			t.Fatal("!claim.matches allowed guest")
		}
		if impNeg.ask(t, FirestoreCase{UID: "alice", Claims: map[string]any{f1: int64(1)}, Documents: map[string]map[string]any{"c/1": {}}, Get: "c/1"}) {
			t.Fatal("!claim.matches allowed non-string claim")
		}
		if !impNeg.ask(t, FirestoreCase{UID: "alice", Claims: map[string]any{f1: "good"}, Documents: map[string]map[string]any{"c/1": {}}, Get: "c/1"}) {
			t.Fatal("!claim.matches refused non-matching string claim")
		}
		if impNeg.ask(t, FirestoreCase{UID: "", Documents: map[string]map[string]any{"u/1": {}}, Get: "u/1"}) {
			t.Fatal("!uid.matches allowed guest")
		}
	})

	t.Run("live_http_dataapi_end_to_end", func(t *testing.T) {
		_, js := testenv.NATS(t)
		l := &commitlog.Log{JS: js, Scope: scope}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := l.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}

		imp := formLoadRules(t,
			"match /cfg/{id} { allow create, update: if true; }",
			"match /items/{id} {",
			"  allow create: if request.resource.data.contact.email.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$') &&",
			"    request.resource.data.name.trim().size() > 0 &&",
			"    get(/databases/$(database)/documents/cfg/main).data.mode.matches('^(open|beta)$');",
			"  allow update: if resource.data.name.trim().size() > 0 &&",
			"    request.resource.data.name.trim().size() >= 2;",
			"}",
		)
		imp.requireTranslated(t)

		eng := rules.New(imp.rs)
		eng.Loader = formLogLoader{log: l, m: imp.m}
		api := &API{Log: l, Source: "//test/form", TrustPayloadHeader: true, Rules: eng, Firestore: imp.m}
		srv := httptest.NewServer(api.Handler())
		t.Cleanup(srv.Close)

		alice := &Claims{Sub: "alice"}
		// Seed cfg/main with closed mode: create refused.
		if code, msg := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/cfg/main", map[string]any{"mode": "closed"}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("seed cfg closed: %d %s", code, msg)
		}
		if code, _ := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/items/h1", map[string]any{"contact": map[string]any{"email": "a@b.co"}, "name": "Ada"}); code != http.StatusForbidden {
			t.Fatalf("create with closed mode: status=%d, want 403", code)
		}
		// Switch cfg/main to open.
		if code, msg := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/cfg/main", map[string]any{"mode": "open"}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("seed cfg open: %d %s", code, msg)
		}
		// Bad email refused.
		if code, _ := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/items/h1", map[string]any{"contact": map[string]any{"email": "nope"}, "name": "Ada"}); code != http.StatusForbidden {
			t.Fatalf("create with bad email: status=%d, want 403", code)
		}
		// Whitespace name refused.
		if code, _ := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/items/h1", map[string]any{"contact": map[string]any{"email": "a@b.co"}, "name": " \t\n"}); code != http.StatusForbidden {
			t.Fatalf("create with whitespace name: status=%d, want 403", code)
		}
		// Valid create allowed.
		if code, msg := formHTTPJSON(t, srv.URL, alice, http.MethodPut, "/v1/documents/items/h1", map[string]any{"contact": map[string]any{"email": "a@b.co"}, "name": " Ada "}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("valid create: %d %s", code, msg)
		}
		// PATCH with 1-char trimmed name refused, 2-char allowed.
		if code, _ := formHTTPJSON(t, srv.URL, alice, http.MethodPatch, "/v1/documents/items/h1", map[string]any{"name": " a "}); code != http.StatusForbidden {
			t.Fatalf("patch 1-char trimmed name: status=%d, want 403", code)
		}
		if code, msg := formHTTPJSON(t, srv.URL, alice, http.MethodPatch, "/v1/documents/items/h1", map[string]any{"name": " ab "}); code != http.StatusOK {
			t.Fatalf("patch 2-char trimmed name: %d %s", code, msg)
		}
	})
}

type formPlanRecorder struct {
	*rules.Engine
	last *rules.Plan
}

var errFormPlanned = fmt.Errorf("%w: recorded plan", ErrDenied)

func (p formPlanRecorder) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	got, err := p.Engine.Plan(ctx, r)
	if err != nil {
		return got, err
	}
	*p.last = got
	return got, errFormPlanned
}

// TestFormListQueries verifies that list queries whose rules need matches() or
// trim() on the stored document (or unknown document id) are refused, while
// list queries whose rules check claims, request.auth.uid, or parent path
// wildcards still work.
func TestFormListQueries(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	f := formRandTag(rng)

	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	imp := formLoadRules(t,
		fmt.Sprintf("match /stored_match/{id} { allow read: if resource.data.%s.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$'); }", f),
		fmt.Sprintf("match /stored_not/{id} { allow list: if !resource.data.%s.matches('^[a-z]+$'); }", f),
		fmt.Sprintf("match /stored_trim/{id} { allow list: if resource.data.%s.trim().size() > 0; }", f),
		fmt.Sprintf("match /stored_trim_eq/{id} { allow list: if resource.data.meta.%s.trim() == 'ok'; }", f),
		"match /doc_id/{id} { allow list: if id.matches('^[a-z]{2,4}$'); }",
		fmt.Sprintf("match /by_claim/{id} { allow list: if request.auth.token.%s.matches('^[^@ ]+@[^@ ]+[.][^@ ]+$'); }", f),
		"match /orgs/{org}/items/{id} { allow list: if org.matches('^[a-z]{2,4}$') && request.auth.uid.trim().size() >= 3; }",
	)

	// get() on /stored_match/{id} must still work while list is refused.
	if !imp.ask(t, FirestoreCase{
		UID:       "alice",
		Documents: map[string]map[string]any{"stored_match/1": {f: "a@b.co"}},
		Get:       "stored_match/1",
	}) {
		t.Fatal("allow read get() with valid email on /stored_match/1 was refused")
	}
	if imp.ask(t, FirestoreCase{
		UID:       "alice",
		Documents: map[string]map[string]any{"stored_match/2": {f: "not-email"}},
		Get:       "stored_match/2",
	}) {
		t.Fatal("allow read get() with invalid email on /stored_match/2 was allowed")
	}

	var last rules.Plan
	rec := formPlanRecorder{Engine: rules.New(imp.rs), last: &last}
	api := &API{Log: l, Source: "//test/form-list", TrustPayloadHeader: true, Rules: rec, Firestore: imp.m}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	alice := &Claims{Sub: "alice"}
	query := func(who *Claims, coll string) rules.PlanOutcome {
		t.Helper()
		last = rules.Plan{}
		status, body := formHTTPJSON(t, srv.URL, who, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
		if status != http.StatusForbidden {
			t.Fatalf("query %s by %+v: unexpected status %d (%s)", coll, who, status, body)
		}
		return last.Outcome
	}

	// Stored document checks and unknown doc id must all be refused (PlanDenyAll).
	for _, coll := range []string{"stored_match", "stored_not", "stored_trim", "stored_trim_eq", "doc_id"} {
		if got := query(alice, coll); got != rules.PlanDenyAll {
			t.Errorf("list query on %s: got plan %q, want %q", coll, got, rules.PlanDenyAll)
		}
	}

	// Claim-based list query: allowed when claim matches, refused otherwise.
	for _, tc := range []struct {
		name string
		who  *Claims
		want rules.PlanOutcome
	}{
		{"matching_claim", &Claims{Sub: "u1", Custom: map[string]any{f: "ada@example.com"}}, rules.PlanAllowAll},
		{"bad_claim", &Claims{Sub: "u1", Custom: map[string]any{f: "bad"}}, rules.PlanDenyAll},
		{"non_string_claim", &Claims{Sub: "u1", Custom: map[string]any{f: int64(9)}}, rules.PlanDenyAll},
		{"missing_claim", &Claims{Sub: "u1"}, rules.PlanDenyAll},
		{"guest", nil, rules.PlanDenyAll},
	} {
		if got := query(tc.who, "by_claim"); got != tc.want {
			t.Errorf("list query on by_claim (%s): got %q, want %q", tc.name, got, tc.want)
		}
	}

	// Parent path wildcard + uid trim().size(): allowed when both pass, refused otherwise.
	for _, tc := range []struct {
		name string
		who  *Claims
		coll string
		want rules.PlanOutcome
	}{
		{"both_ok", &Claims{Sub: " ada "}, "orgs/acme/items", rules.PlanAllowAll},
		{"bad_org", &Claims{Sub: "ada"}, "orgs/too-long/items", rules.PlanDenyAll},
		{"short_uid_after_trim", &Claims{Sub: "  ab  "}, "orgs/acme/items", rules.PlanDenyAll},
		{"guest", nil, "orgs/acme/items", rules.PlanDenyAll},
	} {
		if got := query(tc.who, tc.coll); got != tc.want {
			t.Errorf("list query on %s (%s): got %q, want %q", tc.coll, tc.name, got, tc.want)
		}
	}
}

// TestFormClosingEscapesFlagsTrimUnitsAndID closes gaps found during attack:
// word/whitespace escapes (including negated), (?m) multiline flag, Unicode
// whitespace trimming, UTF-16 unit counting for trim().size(), resource.id
// matches(), dynamically generated patterns, and verifying full translation of
// list rules before checking refusal.
func TestFormClosingEscapesFlagsTrimUnitsAndID(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	f := formRandTag(rng)
	tokA := fmt.Sprintf("a%04x", rng.Uint32()&0xffff)
	tokB := fmt.Sprintf("b%04x", rng.Uint32()&0xffff)
	tokC := fmt.Sprintf("c%04x", rng.Uint32()&0xffff)
	pfx := fmt.Sprintf("p%03x", rng.Uint32()&0xfff)
	word := fmt.Sprintf("w%04x", rng.Uint32()&0xffff)

	t.Run("word_and_space_escapes_and_negation", func(t *testing.T) {
		wordPat := fmt.Sprintf(`^%s_\w{2,4}$`, pfx)
		spacePat := fmt.Sprintf(`^%s\s+%s$`, tokA, tokB)
		imp := formLoadRules(t,
			fmt.Sprintf("match /word/{id} { allow create: if request.resource.data.%s.matches('%s'); }", f, strings.ReplaceAll(wordPat, `\`, `\\`)),
			fmt.Sprintf("match /notword/{id} { allow create: if !request.resource.data.%s.matches('%s'); }", f, strings.ReplaceAll(wordPat, `\`, `\\`)),
			fmt.Sprintf("match /space/{id} { allow create: if request.resource.data.%s.matches('%s'); }", f, strings.ReplaceAll(spacePat, `\`, `\\`)),
			fmt.Sprintf("match /notspace/{id} { allow create: if !request.resource.data.%s.matches('%s'); }", f, strings.ReplaceAll(spacePat, `\`, `\\`)),
		)
		imp.requireTranslated(t)
		for _, tc := range []struct {
			name string
			coll string
			next map[string]any
			want bool
		}{
			{"word_ok", "word", map[string]any{f: pfx + "_a9_"}, true},
			{"word_too_short", "word", map[string]any{f: pfx + "_x"}, false},
			{"word_hyphen_bad", "word", map[string]any{f: pfx + "_a-b"}, false},
			{"notword_allows_other", "notword", map[string]any{f: pfx + "_a-b"}, true},
			{"notword_denies_match", "notword", map[string]any{f: pfx + "_ab1"}, false},
			{"notword_non_string_closed", "notword", map[string]any{f: int64(5)}, false},
			{"space_ok", "space", map[string]any{f: tokA + " \t" + tokB}, true},
			{"space_missing", "space", map[string]any{f: tokA + tokB}, false},
			{"space_dash_bad", "space", map[string]any{f: tokA + "-" + tokB}, false},
			{"notspace_allows_other", "notspace", map[string]any{f: tokA + "-" + tokB}, true},
			{"notspace_denies_match", "notspace", map[string]any{f: tokA + " " + tokB}, false},
			{"notspace_missing_closed", "notspace", map[string]any{}, false},
		} {
			if got := imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: tc.coll + "/1", Data: tc.next}}}); got != tc.want {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("multiline_flag", func(t *testing.T) {
		imp := formLoadRules(t,
			fmt.Sprintf("match /ml/{id} { allow create: if request.resource.data.%s.matches('(?m)^%s$\\n^%s$'); }", f, tokA, tokB),
			fmt.Sprintf("match /notml/{id} { allow create: if !request.resource.data.%s.matches('(?m)^%s$\\n^%s$'); }", f, tokA, tokB),
		)
		imp.requireTranslated(t)
		for _, tc := range []struct {
			name string
			coll string
			next map[string]any
			want bool
		}{
			{"ml_ok", "ml", map[string]any{f: tokA + "\n" + tokB}, true},
			{"ml_extra_on_first_line", "ml", map[string]any{f: tokA + "x\n" + tokB}, false},
			{"ml_extra_line", "ml", map[string]any{f: tokA + "\n" + tokB + "\n" + tokC}, false},
			{"ml_space_not_newline", "ml", map[string]any{f: tokA + " " + tokB}, false},
			{"notml_allows_non_match", "notml", map[string]any{f: tokA + " " + tokB}, true},
			{"notml_denies_match", "notml", map[string]any{f: tokA + "\n" + tokB}, false},
			{"notml_null_closed", "notml", map[string]any{f: nil}, false},
		} {
			if got := imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: tc.coll + "/1", Data: tc.next}}}); got != tc.want {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("unicode_trim_and_utf16_size", func(t *testing.T) {
		imp := formLoadRules(t,
			fmt.Sprintf("match /utrim/{id} { allow create: if request.resource.data.%s.trim().size() > 0 && request.resource.data.%s.trim() == '%s'; }", f, f, word),
			fmt.Sprintf("match /usize2/{id} { allow create: if request.resource.data.%s.trim().size() == 2; }", f),
			fmt.Sprintf("match /usize1/{id} { allow create: if request.resource.data.%s.trim().size() == 1; }", f),
			fmt.Sprintf("match /usize_le2/{id} { allow create: if request.resource.data.%s.trim().size() <= 2; }", f),
			fmt.Sprintf("match /usize3/{id} { allow create: if request.resource.data.%s.trim().size() == 3; }", f),
		)
		imp.requireTranslated(t)
		for _, tc := range []struct {
			name string
			coll string
			val  any
			want bool
		}{
			{"nbsp_only_refused", "utrim", "\u00a0", false},
			{"unicode_spaces_only_refused", "utrim", "\u00a0\u2003\u3000", false},
			{"nbsp_padded_word_allowed", "utrim", "\u00a0" + word + "\u00a0", true},
			{"ideographic_padded_word_allowed", "utrim", "\u3000" + word + "\u2003", true},
			{"emoji_counts_as_two_utf16_units", "usize2", " \U0001F600 ", true},
			{"emoji_is_not_one_unit", "usize1", " \U0001F600 ", false},
			{"accented_bmp_char_is_one_unit", "usize1", " é ", true},
			{"emoji_plus_ascii_exceeds_two_units", "usize_le2", "\u00a0\U0001F600a\u00a0", false},
			{"emoji_plus_ascii_is_three_units", "usize3", "\u00a0\U0001F600a\u00a0", true},
		} {
			if got := imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: tc.coll + "/1", Data: map[string]any{f: tc.val}}}}); got != tc.want {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("resource_id_matches", func(t *testing.T) {
		imp := formLoadRules(t,
			fmt.Sprintf("match /resid/{id} { allow get: if resource.id.matches('^%s-[0-9]{2}$'); allow update: if resource.id.matches('^%s-[a-z]{2,3}$'); }", pfx, pfx),
		)
		imp.requireTranslated(t)
		goodGet := "resid/" + pfx + "-42"
		badGet := "resid/" + pfx + "-7"
		goodUpd := "resid/" + pfx + "-ab"
		badUpd := "resid/" + pfx + "-abcd"
		docs := map[string]map[string]any{
			goodGet: {"v": 1},
			badGet:  {"v": 1},
			goodUpd: {"v": 1},
			badUpd:  {"v": 1},
		}
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Get: goodGet}) {
			t.Fatalf("resource.id.matches refused valid get id %s", goodGet)
		}
		if imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Get: badGet}) {
			t.Fatalf("resource.id.matches allowed invalid get id %s", badGet)
		}
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Writes: []FirestoreWrite{{Op: "update", Path: goodUpd, Data: map[string]any{"v": 2}}}}) {
			t.Fatalf("resource.id.matches refused valid update id %s", goodUpd)
		}
		if imp.ask(t, FirestoreCase{UID: "alice", Documents: docs, Writes: []FirestoreWrite{{Op: "update", Path: badUpd, Data: map[string]any{"v": 2}}}}) {
			t.Fatalf("resource.id.matches allowed invalid update id %s", badUpd)
		}
	})

	t.Run("random_patterns_not_whitelisted", func(t *testing.T) {
		lo := 2 + int(rng.Uint32()%2)
		hi := lo + 2
		pat := fmt.Sprintf(`^%s-(%s|%s)-[a-f]{%d,%d}$`, pfx, tokA, tokB, lo, hi)
		imp := formLoadRules(t,
			fmt.Sprintf("match /dynpat/{id} { allow create: if request.resource.data.%s.matches('%s'); }", f, pat),
		)
		imp.requireTranslated(t)
		goodHex := strings.Repeat("a", lo)
		shortHex := strings.Repeat("a", lo-1)
		longHex := strings.Repeat("a", hi+1)
		for _, tc := range []struct {
			name string
			val  string
			want bool
		}{
			{"match_tokA", pfx + "-" + tokA + "-" + goodHex, true},
			{"match_tokB", pfx + "-" + tokB + "-" + strings.Repeat("f", hi), true},
			{"wrong_alt", pfx + "-" + tokC + "-" + goodHex, false},
			{"too_short", pfx + "-" + tokA + "-" + shortHex, false},
			{"too_long", pfx + "-" + tokA + "-" + longHex, false},
			{"bad_char", pfx + "-" + tokA + "-" + strings.Repeat("z", lo), false},
		} {
			if got := imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "dynpat/1", Data: map[string]any{f: tc.val}}}}); got != tc.want {
				t.Errorf("%s (%q against %q): got %v, want %v", tc.name, tc.val, pat, got, tc.want)
			}
		}
	})

	t.Run("list_rules_fully_translated_before_refusal", func(t *testing.T) {
		_, js := testenv.NATS(t)
		l := &commitlog.Log{JS: js, Scope: scope}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		if err := l.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		pat := fmt.Sprintf(`^%s-[0-9]{2}$`, pfx)
		imp := formLoadRules(t,
			fmt.Sprintf("match /c_stored_m/{id} { allow read: if resource.data.%s.matches('%s'); }", f, pat),
			fmt.Sprintf("match /c_stored_t/{id} { allow list: if resource.data.%s.trim().size() > 0; }", f),
			fmt.Sprintf("match /c_stored_nm/{id} { allow list: if !resource.data.%s.matches('%s'); }", f, pat),
			fmt.Sprintf("match /c_resid/{id} { allow list: if resource.id.matches('%s'); }", pat),
			fmt.Sprintf("match /c_claim/{id} { allow list: if request.auth.token.%s.matches('%s'); }", f, pat),
		)
		imp.requireTranslated(t)
		if imp.res.Report.Translated != 5 {
			t.Fatalf("got translated=%d, want 5", imp.res.Report.Translated)
		}
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"c_stored_m/1": {f: pfx + "-12"}}, Get: "c_stored_m/1"}) {
			t.Fatal("get on c_stored_m/1 with valid pattern was refused")
		}
		var last rules.Plan
		rec := formPlanRecorder{Engine: rules.New(imp.rs), last: &last}
		api := &API{Log: l, Source: "//test/form-closing-list", TrustPayloadHeader: true, Rules: rec, Firestore: imp.m}
		srv := httptest.NewServer(api.Handler())
		t.Cleanup(srv.Close)

		query := func(who *Claims, coll string) rules.PlanOutcome {
			t.Helper()
			last = rules.Plan{}
			status, body := formHTTPJSON(t, srv.URL, who, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
			if status != http.StatusForbidden {
				t.Fatalf("query %s: unexpected status %d (%s)", coll, status, body)
			}
			return last.Outcome
		}
		for _, coll := range []string{"c_stored_m", "c_stored_t", "c_stored_nm", "c_resid"} {
			if got := query(&Claims{Sub: "alice"}, coll); got != rules.PlanDenyAll {
				t.Errorf("list query on %s: got %q, want %q", coll, got, rules.PlanDenyAll)
			}
		}
		if got := query(&Claims{Sub: "alice", Custom: map[string]any{f: pfx + "-99"}}, "c_claim"); got != rules.PlanAllowAll {
			t.Errorf("list query on c_claim with matching claim: got %q, want %q", got, rules.PlanAllowAll)
		}
		if got := query(&Claims{Sub: "alice", Custom: map[string]any{f: "bad"}}, "c_claim"); got != rules.PlanDenyAll {
			t.Errorf("list query on c_claim with bad claim: got %q, want %q", got, rules.PlanDenyAll)
		}
	})
}
