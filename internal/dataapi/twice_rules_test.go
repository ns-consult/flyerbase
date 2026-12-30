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

const twiceRulesHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

var twiceAt = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

type twiceImported struct {
	res *firestore.Result
	rs  *rules.RuleSet
	m   *firestore.Manifest
	src string
}

func twiceLoadRules(t *testing.T, lines ...string) twiceImported {
	t.Helper()
	src := twiceRulesHead + strings.Join(lines, "\n") + "\n  }\n}\n"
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
	return twiceImported{res: res, rs: rs, m: m, src: src}
}

func (ti twiceImported) requireTranslated(t *testing.T) {
	t.Helper()
	r := ti.res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("expected full translation, got translated=%d partial=%d dropped=%d\n%s\n%s",
			r.Translated, r.Partial, r.Dropped, r.Markdown(), ti.src)
	}
}

func (ti twiceImported) ask(t *testing.T, c FirestoreCase) bool {
	t.Helper()
	if err := c.Check(); err != nil {
		t.Fatalf("invalid FirestoreCase: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return AskFirestoreRules(ctx, ti.rs, ti.m, c, twiceAt)
}

func twiceCmpInt(a, b int, op string) bool {
	switch op {
	case "==":
		return a == b
	case "!=":
		return a != b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	}
	panic("unknown op: " + op)
}

func twiceRandWord(r *rand.Rand) string {
	return fmt.Sprintf("w%x", r.Uint64())
}

// TestTwiceDemo prints a human-readable before/after demonstration of importing
// a duplicate-list check and evaluating valid, empty, repeated, mixed-type, and
// non-list inputs.
func TestTwiceDemo(t *testing.T) {
	ruleLine := "match /items/{id} { allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size(); }"
	imp := twiceLoadRules(t, ruleLine)

	fmt.Println("rule: allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size();")
	fmt.Printf("import: %d translated, %d dropped\n", imp.res.Report.Translated, imp.res.Report.Dropped)

	verdict := func(allow bool) string {
		if allow {
			return "allowed"
		}
		return "refused"
	}
	cases := []struct {
		label string
		tags  any
		want  bool
	}{
		{`["a", "b"]`, []any{"a", "b"}, true},
		{`[]`, []any{}, true},
		{`["a", "a"]`, []any{"a", "a"}, false},
		{`[1, "1"]`, []any{int64(1), "1"}, true},
		{`"ab"`, "ab", false},
	}
	got := make([]bool, len(cases))
	for i, tc := range cases {
		got[i] = imp.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "items/demo", Data: map[string]any{"tags": tc.tags}}},
		})
		fmt.Printf("create tags=%s -> %s\n", tc.label, verdict(got[i]))
	}

	imp.requireTranslated(t)
	for i, tc := range cases {
		if got[i] != tc.want {
			t.Errorf("create tags=%s: got %s, want %s", tc.label, verdict(got[i]), verdict(tc.want))
		}
	}
}

// TestTwiceAllSixComparisonsAndNumbers verifies toSet().size() on either side
// of all six comparison operators, both against size() and against numbers,
// as well as through helper functions, let bindings, bracket access, and negation.
func TestTwiceAllSixComparisonsAndNumbers(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	x, y, z := twiceRandWord(rng), twiceRandWord(rng), twiceRandWord(rng)
	field := fmt.Sprintf("list_%x", rng.Uint32())
	otherField := fmt.Sprintf("alt_%x", rng.Uint32())

	type twiceListSample struct {
		name string
		vals []any
		size int
		uniq int
	}
	samples := []twiceListSample{
		{"empty", []any{}, 0, 0},
		{"one", []any{x}, 1, 1},
		{"two_uniq", []any{x, y}, 2, 2},
		{"two_dup", []any{x, x}, 2, 1},
		{"three_all_dup", []any{x, x, x}, 3, 1},
		{"three_two_uniq", []any{x, y, x}, 3, 2},
		{"three_uniq", []any{x, y, z}, 3, 3},
		{"four_three_uniq", []any{x, y, z, y}, 4, 3},
	}
	ops := []string{"==", "!=", "<", "<=", ">", ">="}

	// 1. field.size() OP field.toSet().size() and field.toSet().size() OP field.size()
	for _, op := range ops {
		for _, setLeft := range []bool{false, true} {
			cond := fmt.Sprintf("request.resource.data.%s.size() %s request.resource.data.%s.toSet().size()", field, op, field)
			if setLeft {
				cond = fmt.Sprintf("request.resource.data.%s.toSet().size() %s request.resource.data.%s.size()", field, op, field)
			}
			imp := twiceLoadRules(t, "match /items/{id} { allow create: if "+cond+"; }")
			imp.requireTranslated(t)
			for _, s := range samples {
				lhs, rhs := s.size, s.uniq
				if setLeft {
					lhs, rhs = s.uniq, s.size
				}
				want := twiceCmpInt(lhs, rhs, op)
				got := imp.ask(t, FirestoreCase{
					UID:    "alice",
					Writes: []FirestoreWrite{{Op: "create", Path: "items/c1", Data: map[string]any{field: s.vals}}},
				})
				if got != want {
					t.Fatalf("%s with %s (len=%d, uniq=%d): got %v, want %v", cond, s.name, s.size, s.uniq, got, want)
				}
			}
		}
	}

	// 2. field.toSet().size() OP N and N OP field.toSet().size() across limits -1, 0, 1, 2
	for _, n := range []int{-1, 0, 1, 2} {
		for _, op := range ops {
			for _, setLeft := range []bool{true, false} {
				cond := fmt.Sprintf("request.resource.data.%s.toSet().size() %s %d", field, op, n)
				if !setLeft {
					cond = fmt.Sprintf("%d %s request.resource.data.%s.toSet().size()", n, op, field)
				}
				imp := twiceLoadRules(t, "match /items/{id} { allow create: if "+cond+"; }")
				imp.requireTranslated(t)
				for _, s := range samples {
					lhs, rhs := s.uniq, n
					if !setLeft {
						lhs, rhs = n, s.uniq
					}
					want := twiceCmpInt(lhs, rhs, op)
					got := imp.ask(t, FirestoreCase{
						UID:    "alice",
						Writes: []FirestoreWrite{{Op: "create", Path: "items/n1", Data: map[string]any{field: s.vals}}},
					})
					if got != want {
						t.Fatalf("%s with %s (len=%d, uniq=%d): got %v, want %v", cond, s.name, s.size, s.uniq, got, want)
					}
				}
			}
		}
	}

	// 3. Larger randomized distinct count limit (4..8) with duplicates on both sides.
	t.Run("larger_random_limit", func(t *testing.T) {
		limit := 4 + rng.IntN(5) // 4..8
		uniqVals := make([]any, limit+1)
		for i := range uniqVals {
			uniqVals[i] = twiceRandWord(rng)
		}
		below := append(append([]any{}, uniqVals[:limit-1]...), uniqVals[0], uniqVals[1], uniqVals[0]) // len > limit, uniq = limit-1
		exact := append(append([]any{}, uniqVals[:limit]...), uniqVals[0], uniqVals[1])                // len > limit, uniq = limit
		above := append([]any{}, uniqVals...)                                                          // uniq = limit+1

		imp := twiceLoadRules(t, fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.%s.toSet().size() <= %d && %d <= request.resource.data.%s.toSet().size(); }", field, limit, limit, field))
		imp.requireTranslated(t)
		if imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/l1", Data: map[string]any{field: below}}}}) {
			t.Fatalf("expected uniq=%d to fail == %d", limit-1, limit)
		}
		if !imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/l2", Data: map[string]any{field: exact}}}}) {
			t.Fatalf("expected uniq=%d (with duplicates) to pass == %d", limit, limit)
		}
		if imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/l3", Data: map[string]any{field: above}}}}) {
			t.Fatalf("expected uniq=%d to fail == %d", limit+1, limit)
		}
	})

	// 4. Comparing two different list fields, plus helper function, let, bracket, and negation.
	t.Run("two_fields_and_forms", func(t *testing.T) {
		imp := twiceLoadRules(t,
			"function twiceUnique(xs) { let u = xs.toSet(); return xs.size() == u.size(); }",
			"match /items/{id} {",
			fmt.Sprintf("  allow create: if twiceUnique(request.resource.data['%s']) &&", field),
			fmt.Sprintf("    !(request.resource.data.%s.toSet().size() != request.resource.data.%s.toSet().size());", field, otherField),
			"}",
		)
		imp.requireTranslated(t)
		if !imp.ask(t, FirestoreCase{
			UID: "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "items/f1", Data: map[string]any{
				field:      []any{x, y},
				otherField: []any{z, y, z},
			}}},
		}) {
			t.Fatal("expected matching distinct counts to be allowed")
		}
		if imp.ask(t, FirestoreCase{
			UID: "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "items/f2", Data: map[string]any{
				field:      []any{x, x},
				otherField: []any{z},
			}}},
		}) {
			t.Fatal("expected duplicate tags to be refused")
		}
		if imp.ask(t, FirestoreCase{
			UID: "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "items/f3", Data: map[string]any{
				field:      []any{x, y},
				otherField: []any{z, z},
			}}},
		}) {
			t.Fatal("expected mismatched distinct counts to be refused")
		}
	})
}

type twiceLogLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l twiceLogLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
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

func twiceHTTPJSON(t *testing.T, srvURL, uid, method, path string, body any) int {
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
	if uid != "" {
		req.Header.Set("X-Flyerbase-User", uid)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// TestTwiceDocumentSources verifies toSet().size() on lists in the new document,
// the stored document, and documents read via get() — both through AskFirestoreRules
// and through live HTTP Data API requests.
func TestTwiceDocumentSources(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a, b, c := twiceRandWord(rng), twiceRandWord(rng), twiceRandWord(rng)

	t.Run("stored_and_new_doc", func(t *testing.T) {
		imp := twiceLoadRules(t,
			"match /items/{id} {",
			"  allow get: if resource.data.tags.size() == resource.data.tags.toSet().size();",
			"  allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size();",
			"  allow update: if resource.data.tags.toSet().size() < request.resource.data.tags.toSet().size() &&",
			"    request.resource.data.tags.size() == request.resource.data.tags.toSet().size();",
			"  allow delete: if resource.data.tags.toSet().size() <= 1;",
			"}",
		)
		imp.requireTranslated(t)

		// Stored doc on get: unique allowed, empty allowed, duplicate refused.
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/g1": {"tags": []any{a, b}}}, Get: "items/g1"}) {
			t.Fatal("stored unique list refused on get")
		}
		if !imp.ask(t, FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/g2": {"tags": []any{}}}, Get: "items/g2"}) {
			t.Fatal("stored empty list refused on get")
		}
		if imp.ask(t, FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/g3": {"tags": []any{a, a}}}, Get: "items/g3"}) {
			t.Fatal("stored duplicate list allowed on get")
		}

		// Update: stored [a, a] (uniq 1) -> next [a, b] (uniq 2, unique): allowed.
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"items/u1": {"tags": []any{a, a}, "title": "old"}},
			Writes:    []FirestoreWrite{{Op: "update", Path: "items/u1", Data: map[string]any{"tags": []any{a, b}}}},
		}) {
			t.Fatal("update increasing distinct count from 1 to 2 was refused")
		}
		// Partial update touching only title keeps tags=[a, a]: refused.
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"items/u2": {"tags": []any{a, a}, "title": "old"}},
			Writes:    []FirestoreWrite{{Op: "update", Path: "items/u2", Data: map[string]any{"title": "new"}}},
		}) {
			t.Fatal("partial update preserving duplicate tags was allowed")
		}
		// Update from stored [a, b] (uniq 2) to next [a, b] (uniq 2): not strictly greater, refused.
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"items/u3": {"tags": []any{a, b}}},
			Writes:    []FirestoreWrite{{Op: "update", Path: "items/u3", Data: map[string]any{"tags": []any{a, b}}}},
		}) {
			t.Fatal("update with equal distinct count was allowed by <")
		}

		// Delete: stored [a, a] (uniq 1 <= 1) allowed, [a, b] (uniq 2 <= 1) refused.
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"items/d1": {"tags": []any{a, a}}},
			Writes:    []FirestoreWrite{{Op: "delete", Path: "items/d1"}},
		}) {
			t.Fatal("delete with stored uniq=1 <= 1 was refused")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"items/d2": {"tags": []any{a, b}}},
			Writes:    []FirestoreWrite{{Op: "delete", Path: "items/d2"}},
		}) {
			t.Fatal("delete with stored uniq=2 <= 1 was allowed")
		}

		// Missing sides fail closed: resource.data on create, request.resource.data on delete.
		impWrite := twiceLoadRules(t,
			"match /a/{id} { allow create: if resource.data.tags.toSet().size() != 9; }",
			"match /b/{id} { allow delete: if request.resource.data.tags.toSet().size() != 9; }",
		)
		impWrite.requireTranslated(t)
		if impWrite.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "a/1", Data: map[string]any{"tags": []any{a}}}}}) {
			t.Fatal("resource.data.tags.toSet().size() != 9 allowed on create")
		}
		if impWrite.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: map[string]map[string]any{"b/1": {"tags": []any{a}}},
			Writes:    []FirestoreWrite{{Op: "delete", Path: "b/1"}},
		}) {
			t.Fatal("request.resource.data.tags.toSet().size() != 9 allowed on delete")
		}
	})

	t.Run("get_lookup_all_ops_and_paths", func(t *testing.T) {
		ops := []string{"==", "!=", "<", "<=", ">", ">="}
		for _, op := range ops {
			for _, setLeft := range []bool{false, true} {
				cond := fmt.Sprintf("get(/databases/$(database)/documents/cfg/$(id)).data.tags.size() %s get(/databases/$(database)/documents/cfg/$(id)).data.tags.toSet().size()", op)
				if setLeft {
					cond = fmt.Sprintf("get(/databases/$(database)/documents/cfg/$(id)).data.tags.toSet().size() %s get(/databases/$(database)/documents/cfg/$(id)).data.tags.size()", op)
				}
				imp := twiceLoadRules(t, "match /items/{id} { allow get: if "+cond+"; }")
				imp.requireTranslated(t)

				for _, sample := range []struct {
					vals []any
					sz   int
					uniq int
				}{
					{[]any{}, 0, 0},
					{[]any{a, b}, 2, 2},
					{[]any{a, a}, 2, 1},
					{[]any{a, b, a}, 3, 2},
				} {
					lhs, rhs := sample.sz, sample.uniq
					if setLeft {
						lhs, rhs = sample.uniq, sample.sz
					}
					want := twiceCmpInt(lhs, rhs, op)
					got := imp.ask(t, FirestoreCase{
						UID: "alice",
						Documents: map[string]map[string]any{
							"items/k1": {"ok": true},
							"cfg/k1":   {"tags": sample.vals},
						},
						Get: "items/k1",
					})
					if got != want {
						t.Fatalf("%s with %v: got %v, want %v", cond, sample.vals, got, want)
					}
				}
				// Missing get() document must always be refused, even for !=.
				if imp.ask(t, FirestoreCase{
					UID:       "alice",
					Documents: map[string]map[string]any{"items/missing": {"ok": true}},
					Get:       "items/missing",
				}) {
					t.Fatalf("%s allowed when get() document is missing", cond)
				}
			}
		}

		// get() against a number (both sides), with uid and field in path, and cross-comparing with request.resource.data.
		imp := twiceLoadRules(t,
			"match /items/{id} {",
			"  allow create: if 2 <= get(/databases/$(database)/documents/users/$(request.auth.uid)).data.tags.toSet().size() &&",
			"    request.resource.data.tags.toSet().size() <= get(/databases/$(database)/documents/cfg/$(request.resource.data.cfgId)).data.tags.toSet().size();",
			"}",
		)
		imp.requireTranslated(t)
		docs := map[string]map[string]any{
			"users/alice": {"tags": []any{a, b, a}}, // uniq 2
			"users/bob":   {"tags": []any{a, a, a}}, // uniq 1
			"cfg/c1":      {"tags": []any{a, b, a}}, // uniq 2
		}
		if !imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: docs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "items/i1", Data: map[string]any{"cfgId": "c1", "tags": []any{a, c, c}}}},
		}) {
			t.Fatal("get() with uid and field path refused valid create")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "bob",
			Documents: docs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "items/i2", Data: map[string]any{"cfgId": "c1", "tags": []any{a}}}},
		}) {
			t.Fatal("get() allowed bob whose user tags have only 1 distinct value (< 2)")
		}
		if imp.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: docs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "items/i3", Data: map[string]any{"cfgId": "c1", "tags": []any{a, b, c}}}},
		}) {
			t.Fatal("get() allowed create whose distinct tags (3) exceed cfg distinct tags (2)")
		}

		// get() of the document being created must fail closed (does not exist yet).
		impSelf := twiceLoadRules(t,
			"match /items/{id} { allow create: if get(/databases/$(database)/documents/items/$(id)).data.tags.toSet().size() >= 0; }",
		)
		impSelf.requireTranslated(t)
		if impSelf.ask(t, FirestoreCase{
			UID:    "alice",
			Writes: []FirestoreWrite{{Op: "create", Path: "items/new1", Data: map[string]any{"tags": []any{a}}}},
		}) {
			t.Fatal("get() of the document being created wrongly saw the new document")
		}

		// Subcollection path (4 segments), combined regular field + toSet().size() on same get() doc,
		// invalid lookup path segments (missing or with slash), and getAfter() alongside toSet().size().
		subField := fmt.Sprintf("picks_%x", rng.Uint32())
		impSub := twiceLoadRules(t,
			fmt.Sprintf("match /orgs/{org}/items/{id} { allow create: if get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.enabled == true && get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.size() == get(/databases/$(database)/documents/orgs/$(org)/cfg/$(request.resource.data.cfgId)).data.%s.toSet().size() && getAfter(/databases/$(database)/documents/orgs/$(org)/items/$(id)).data.ready == true && request.resource.data.%s.size() == request.resource.data.%s.toSet().size(); }", subField, subField, subField, subField),
		)
		impSub.requireTranslated(t)
		subDocs := map[string]map[string]any{
			"orgs/acme/cfg/ok":  {"enabled": true, subField: []any{a, b}},
			"orgs/acme/cfg/dup": {"enabled": true, subField: []any{a, a}},
			"orgs/acme/cfg/off": {"enabled": false, subField: []any{a, b}},
		}
		if !impSub.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: subDocs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/s1", Data: map[string]any{"cfgId": "ok", "ready": true, subField: []any{a, c}}}},
		}) {
			t.Fatal("subcollection create with enabled unique cfg and getAfter refused")
		}
		if impSub.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: subDocs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/s2", Data: map[string]any{"cfgId": "dup", "ready": true, subField: []any{a, c}}}},
		}) {
			t.Fatal("subcollection create with duplicate cfg list allowed")
		}
		if impSub.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: subDocs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/s3", Data: map[string]any{"cfgId": "off", "ready": true, subField: []any{a, c}}}},
		}) {
			t.Fatal("subcollection create with enabled=false cfg allowed")
		}
		// Missing cfgId or slash in cfgId must fail closed.
		if impSub.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: subDocs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/s4", Data: map[string]any{"ready": true, subField: []any{a, c}}}},
		}) {
			t.Fatal("subcollection create with missing cfgId allowed")
		}
		if impSub.ask(t, FirestoreCase{
			UID:       "alice",
			Documents: subDocs,
			Writes:    []FirestoreWrite{{Op: "create", Path: "orgs/acme/items/s5", Data: map[string]any{"cfgId": "ok/extra", "ready": true, subField: []any{a, c}}}},
		}) {
			t.Fatal("subcollection create with slash in cfgId allowed")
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

		imp := twiceLoadRules(t,
			"match /cfg/{id} { allow create, update: if true; }",
			"match /items/{id} {",
			"  allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size() &&",
			"    get(/databases/$(database)/documents/cfg/main).data.tags.size() == get(/databases/$(database)/documents/cfg/main).data.tags.toSet().size() &&",
			"    get(/databases/$(database)/documents/cfg/main).data.tags.toSet().size() >= 2;",
			"  allow update: if resource.data.tags.size() == resource.data.tags.toSet().size() &&",
			"    request.resource.data.tags.size() == request.resource.data.tags.toSet().size();",
			"  allow delete: if resource.data.tags.toSet().size() == 2;",
			"}",
		)
		imp.requireTranslated(t)

		eng := rules.New(imp.rs)
		eng.Loader = twiceLogLoader{log: l, m: imp.m}
		api := &API{Log: l, Source: "//test/twice", TrustPayloadHeader: true, Rules: eng, Firestore: imp.m}
		srv := httptest.NewServer(api.Handler())
		t.Cleanup(srv.Close)

		// Seed cfg/main with duplicates first: create of items/h1 must be refused.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/cfg/main", map[string]any{"tags": []any{a, a}}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("seed cfg/main dup status = %d", code)
		}
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/items/h1", map[string]any{"tags": []any{a, b}}); code != http.StatusForbidden {
			t.Fatalf("create with duplicate cfg/main: status = %d, want 403", code)
		}

		// Fix cfg/main to unique 2-element list (including 1 beside "1").
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/cfg/main", map[string]any{"tags": []any{1, "1"}}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("update cfg/main unique status = %d", code)
		}
		// Duplicate item tags still refused.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/items/h1", map[string]any{"tags": []any{a, a}}); code != http.StatusForbidden {
			t.Fatalf("create with duplicate item tags: status = %d, want 403", code)
		}
		// Non-list item tags refused.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/items/h1", map[string]any{"tags": twiceRandWord(rng)}); code != http.StatusForbidden {
			t.Fatalf("create with string tags: status = %d, want 403", code)
		}
		// Unique mixed-type list [1, "1"] allowed.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/items/h1", map[string]any{"tags": []any{1, "1"}}); code != http.StatusOK && code != http.StatusCreated {
			t.Fatalf("create with [1, \"1\"]: status = %d, want 200/201", code)
		}
		// PATCH with duplicate tags refused; PATCH with unique tags allowed.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPatch, "/v1/documents/items/h1", map[string]any{"tags": []any{a, a}}); code != http.StatusForbidden {
			t.Fatalf("patch duplicate tags: status = %d, want 403", code)
		}
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPatch, "/v1/documents/items/h1", map[string]any{"tags": []any{a, b}}); code != http.StatusOK {
			t.Fatalf("patch unique tags: status = %d, want 200", code)
		}
		// DELETE allowed because stored tags [a, b] have distinct count 2.
		if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodDelete, "/v1/documents/items/h1", nil); code != http.StatusOK && code != http.StatusNoContent {
			t.Fatalf("delete stored unique doc: status = %d, want 200/204", code)
		}
	})
}

// TestTwiceFirestoreEqualityAndNonLists checks Firestore value equality inside
// toSet() (such as 1 vs "1", 1 vs 1.0, booleans, null, nested lists/maps, odd
// characters, and large int64s) and verifies that non-lists are always refused.
func TestTwiceFirestoreEqualityAndNonLists(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	s1, s2 := twiceRandWord(rng), twiceRandWord(rng)
	nlField := fmt.Sprintf("vals_%x", rng.Uint32())

	t.Run("firestore_value_equality", func(t *testing.T) {
		impEq := twiceLoadRules(t,
			"match /items/{id} { allow create: if request.resource.data.tags.size() == request.resource.data.tags.toSet().size(); }",
		)
		impEq.requireTranslated(t)

		impSet := func(n int) twiceImported {
			ti := twiceLoadRules(t,
				fmt.Sprintf("match /items/{id} { allow create: if request.resource.data.tags.toSet().size() == %d; }", n),
			)
			ti.requireTranslated(t)
			return ti
		}
		imp1, imp2, imp3 := impSet(1), impSet(2), impSet(3)

		cases := []struct {
			name string
			vals []any
			uniq int
		}{
			{"int_and_string_1", []any{int64(1), "1"}, 2},
			{"float_and_string_1", []any{float64(1), "1"}, 2},
			{"int_and_whole_float", []any{int64(1), float64(1.0)}, 1},
			{"float_fractions_same", []any{float64(1.5), float64(1.5)}, 1},
			{"float_fractions_diff", []any{float64(1.5), float64(2.5)}, 2},
			{"int_and_fraction", []any{int64(1), float64(1.5)}, 2},
			{"bool_and_string_true", []any{true, "true"}, 2},
			{"bool_and_int_1", []any{true, int64(1)}, 2},
			{"bool_false_and_int_0", []any{false, int64(0)}, 2},
			{"bool_dup", []any{true, true}, 1},
			{"null_and_string_null", []any{nil, "null"}, 2},
			{"null_and_false", []any{nil, false}, 2},
			{"null_dup", []any{nil, nil}, 1},
			{"empty_and_space", []any{"", " "}, 2},
			{"empty_strings_dup", []any{"", ""}, 1},
			{"comma_and_prefix_strings", []any{"s:1", "n:1", int64(1)}, 3},
			{"comma_split_trap", []any{s1 + "," + s2, s1, s2}, 3},
			{"unicode_dup", []any{"héllo🔥", "héllo🔥"}, 1},
			{"newline_escape_trap", []any{"a\nb", `a\nb`}, 2},
			{"large_int64_distinct", []any{int64(1 << 53), int64(1<<53 + 1)}, 2},
			{"large_int64_dup", []any{int64(1<<53 + 1), int64(1<<53 + 1)}, 1},
			{"nested_list_dup", []any{[]any{s1, int64(1)}, []any{s1, int64(1)}}, 1},
			{"nested_list_order", []any{[]any{s1, int64(1)}, []any{int64(1), s1}}, 2},
			{"nested_list_type", []any{[]any{s1, int64(1)}, []any{s1, "1"}}, 2},
			{"nested_map_key_order", []any{map[string]any{"a": int64(1), "b": s1}, map[string]any{"b": s1, "a": int64(1)}}, 1},
			{"nested_map_value_type", []any{map[string]any{"a": int64(1)}, map[string]any{"a": "1"}}, 2},
		}

		for _, tc := range cases {
			wantNoDup := len(tc.vals) == tc.uniq
			gotNoDup := impEq.ask(t, FirestoreCase{
				UID:    "alice",
				Writes: []FirestoreWrite{{Op: "create", Path: "items/e1", Data: map[string]any{"tags": tc.vals}}},
			})
			if gotNoDup != wantNoDup {
				t.Errorf("%s: size()==toSet().size() got %v, want %v (len=%d, uniq=%d)", tc.name, gotNoDup, wantNoDup, len(tc.vals), tc.uniq)
			}
			for n, impN := range map[int]twiceImported{1: imp1, 2: imp2, 3: imp3} {
				gotN := impN.ask(t, FirestoreCase{
					UID:    "alice",
					Writes: []FirestoreWrite{{Op: "create", Path: "items/e2", Data: map[string]any{"tags": tc.vals}}},
				})
				if gotN != (tc.uniq == n) {
					t.Errorf("%s: toSet().size()==%d got %v, want %v (uniq=%d)", tc.name, n, gotN, tc.uniq == n, tc.uniq)
				}
			}
		}

		// Also verify [1, "1"] works in resource.data and get().data.
		impStored := twiceLoadRules(t,
			"match /items/{id} { allow get: if resource.data.tags.size() == resource.data.tags.toSet().size() && get(/databases/$(database)/documents/cfg/main).data.tags.toSet().size() == 2; }",
		)
		impStored.requireTranslated(t)
		if !impStored.ask(t, FirestoreCase{
			UID: "alice",
			Documents: map[string]map[string]any{
				"items/m1": {"tags": []any{int64(1), "1"}},
				"cfg/main": {"tags": []any{int64(1), "1"}},
			},
			Get: "items/m1",
		}) {
			t.Fatal("stored/get() [1, \"1\"] refused")
		}
		if impStored.ask(t, FirestoreCase{
			UID: "alice",
			Documents: map[string]map[string]any{
				"items/m1": {"tags": []any{int64(1), float64(1.0)}},
				"cfg/main": {"tags": []any{int64(1), "1"}},
			},
			Get: "items/m1",
		}) {
			t.Fatal("stored [1, 1.0] allowed as unique")
		}
	})

	t.Run("non_lists_refused_everywhere", func(t *testing.T) {
		nonLists := []struct {
			name    string
			present bool
			val     any
		}{
			{"string", true, twiceRandWord(rng)},
			{"empty_string", true, ""},
			{"map", true, map[string]any{"a": int64(1), "b": int64(2)}},
			{"empty_map", true, map[string]any{}},
			{"int", true, int64(2)},
			{"zero", true, int64(0)},
			{"bool_true", true, true},
			{"bool_false", true, false},
			{"null", true, nil},
			{"missing", false, nil},
		}

		// Test across all 3 sources and operators that would wrongly succeed if
		// an error turned into 0 or false-negated-to-true.
		conds := []struct {
			name string
			expr func(target string) string
		}{
			{"eq_size", func(x string) string { return x + ".size() == " + x + ".toSet().size()" }},
			{"eq_zero", func(x string) string { return x + ".toSet().size() == 0" }},
			{"ne_five", func(x string) string { return x + ".toSet().size() != 5" }},
			{"le_five", func(x string) string { return x + ".toSet().size() <= 5" }},
			{"lt_five", func(x string) string { return x + ".toSet().size() < 5" }},
			{"ge_zero", func(x string) string { return x + ".toSet().size() >= 0" }},
			{"gt_neg1", func(x string) string { return x + ".toSet().size() > -1" }},
			{"negated_eq", func(x string) string { return "!(" + x + ".toSet().size() == 5)" }},
		}

		for _, cond := range conds {
			impNew := twiceLoadRules(t, "match /items/{id} { allow create: if "+cond.expr("request.resource.data."+nlField)+"; }")
			impNew.requireTranslated(t)
			impOld := twiceLoadRules(t, "match /items/{id} { allow get: if "+cond.expr("resource.data."+nlField)+"; }")
			impOld.requireTranslated(t)
			impGet := twiceLoadRules(t, "match /items/{id} { allow get: if "+cond.expr("get(/databases/$(database)/documents/cfg/main).data."+nlField)+"; }")
			impGet.requireTranslated(t)

			for _, nl := range nonLists {
				doc := map[string]any{"other": "ok"}
				if nl.present {
					doc[nlField] = nl.val
				}
				if impNew.ask(t, FirestoreCase{
					UID:    "alice",
					Writes: []FirestoreWrite{{Op: "create", Path: "items/nl1", Data: doc}},
				}) {
					t.Fatalf("new doc %s (%s) was wrongly allowed", nl.name, cond.name)
				}
				if impOld.ask(t, FirestoreCase{
					UID:       "alice",
					Documents: map[string]map[string]any{"items/nl2": doc},
					Get:       "items/nl2",
				}) {
					t.Fatalf("stored doc %s (%s) was wrongly allowed", nl.name, cond.name)
				}
				if impGet.ask(t, FirestoreCase{
					UID: "alice",
					Documents: map[string]map[string]any{
						"items/nl3": {"ok": true},
						"cfg/main":  doc,
					},
					Get: "items/nl3",
				}) {
					t.Fatalf("get() doc %s (%s) was wrongly allowed", nl.name, cond.name)
				}
			}
		}
	})
}
