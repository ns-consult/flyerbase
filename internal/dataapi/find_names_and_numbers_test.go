package dataapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

var findNamesAndNumbersAt = time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)

type findNamesAndNumbersEnv struct {
	t   *testing.T
	res *firestore.Result
	rs  *rules.RuleSet
	m   *firestore.Manifest
	src string
}

func findNamesAndNumbersLoad(t *testing.T, rulesBody string) findNamesAndNumbersEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + rulesBody + "\n  }\n}\n"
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
	return findNamesAndNumbersEnv{t: t, res: res, rs: rs, m: m, src: src}
}

func (e findNamesAndNumbersEnv) requireFull() {
	e.t.Helper()
	r := e.res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		e.t.Fatalf("rules not translated in full (%d/%d):\n%s\n%s", r.Translated, r.Allows, r.Markdown(), e.src)
	}
}

// decide calls API.decideFirestore directly so that ErrBadInput (HTTP 400) is
// caught distinctly from ErrDenied (HTTP 403).
func (e findNamesAndNumbersEnv) decide(action, path, uid string, claims map[string]any, docs map[string]map[string]any, old, next map[string]any) bool {
	e.t.Helper()
	eng := rules.New(e.rs)
	eng.Loader = newCaseLoader(e.m, docs)
	eng.Now = func() time.Time { return findNamesAndNumbersAt }
	a := &API{Rules: eng, Firestore: e.m}
	p := Principal{AuthType: event.AuthUnauthenticated}
	if uid != "" {
		p = Principal{AuthType: event.AuthUser, ID: uid, UID: uid, Token: claims}
	}
	ctx := context.WithValue(e.t.Context(), storedKey{}, docs)
	_, err := a.decideFirestore(ctx, p, action, path, old, next, nil)
	if err == nil {
		return true
	}
	if errors.Is(err, ErrBadInput) {
		e.t.Fatalf("%s %s (uid=%q): got ErrBadInput %v (must never reject with 400)", action, path, uid, err)
	}
	if !errors.Is(err, ErrDenied) {
		e.t.Fatalf("%s %s (uid=%q): unexpected error %v", action, path, uid, err)
	}
	return false
}

func (e findNamesAndNumbersEnv) ask(c FirestoreCase) bool {
	e.t.Helper()
	if err := c.Check(); err != nil {
		e.t.Fatalf("invalid FirestoreCase: %v", err)
	}
	return AskFirestoreRules(e.t.Context(), e.rs, e.m, c, findNamesAndNumbersAt)
}

func (e findNamesAndNumbersEnv) plan(coll, uid string, claims map[string]any) (rulesFilter, error) {
	e.t.Helper()
	eng := rules.New(e.rs)
	eng.Now = func() time.Time { return findNamesAndNumbersAt }
	a := &API{Rules: eng, Firestore: e.m}
	p := Principal{AuthType: event.AuthUnauthenticated}
	if uid != "" {
		p = Principal{AuthType: event.AuthUser, ID: uid, UID: uid, Token: claims}
	}
	return a.planFilter(e.t.Context(), eng, p, coll, 0)
}

// TestFindNamesAndNumbersDemo prints a deterministic before/after demonstration
// of importing and evaluating a rule that looks for both names and whole numbers
// in one permissions claim.
func TestFindNamesAndNumbersDemo(t *testing.T) {
	const rulesBody = `
    match /orders/{id} {
      allow read: if 'orders:view' in request.auth.token.permissions
                  || 7 in request.auth.token.permissions;
      allow update: if request.auth.token.permissions.hasAny(['orders:view', 7]);
      allow delete: if request.auth.token.permissions.hasOnly(['orders:view', 7]);
    }
`
	env := findNamesAndNumbersLoad(t, rulesBody)
	fmt.Println("rule: allow read: if 'orders:view' in request.auth.token.permissions || 7 in request.auth.token.permissions;")
	fmt.Printf("import: %d translated, %d dropped\n", env.res.Report.Translated, env.res.Report.Dropped)
	for _, is := range env.res.Report.Issues {
		fmt.Printf("issue (line %d): %s\n", is.Line, is.Msg)
	}

	verdict := func(ok bool) string {
		if ok {
			return "allowed"
		}
		return "refused"
	}

	docs := map[string]map[string]any{"orders/o1": {"note": "v1"}}
	getCase := func(perms any) bool {
		return env.ask(FirestoreCase{UID: "alice", Claims: map[string]any{"permissions": perms}, Documents: docs, Get: "orders/o1"})
	}
	updCase := func(perms any) bool {
		return env.ask(FirestoreCase{UID: "alice", Claims: map[string]any{"permissions": perms}, Documents: docs,
			Writes: []FirestoreWrite{{Op: "update", Path: "orders/o1", Data: map[string]any{"note": "v2"}}}})
	}
	delCase := func(perms any) bool {
		return env.ask(FirestoreCase{UID: "alice", Claims: map[string]any{"permissions": perms}, Documents: docs,
			Writes: []FirestoreWrite{{Op: "delete", Path: "orders/o1"}}})
	}

	gName := getCase([]any{"orders:view"})
	gNum := getCase([]any{7})
	gTextNum := getCase([]any{"7"})
	gMap := getCase(map[string]any{"orders:view": true})
	uMixed := updCase([]any{7, true})
	dExtra := delCase([]any{"orders:view", 7, true})
	dExact := delCase([]any{"orders:view", 7})
	rf, listErr := env.plan("orders", "alice", map[string]any{"permissions": []any{7}})
	lNum := listErr == nil && rf.pred == nil

	fmt.Printf("GET orders/o1 permissions=['orders:view'] -> %s\n", verdict(gName))
	fmt.Printf("GET orders/o1 permissions=[7] -> %s\n", verdict(gNum))
	fmt.Printf("GET orders/o1 permissions=['7'] -> %s\n", verdict(gTextNum))
	fmt.Printf("GET orders/o1 permissions={'orders:view': true} -> %s\n", verdict(gMap))
	fmt.Printf("PATCH orders/o1 hasAny(['orders:view', 7]) with [7, true] -> %s\n", verdict(uMixed))
	fmt.Printf("DELETE orders/o1 hasOnly(['orders:view', 7]) with ['orders:view', 7, true] -> %s\n", verdict(dExtra))
	fmt.Printf("DELETE orders/o1 hasOnly(['orders:view', 7]) with ['orders:view', 7] -> %s\n", verdict(dExact))
	fmt.Printf("LIST orders permissions=[7] -> %s\n", verdict(lNum))

	if r := env.res.Report; r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("rules not translated in full (%d/%d)", r.Translated, r.Allows)
	}
	if !gName || !gNum || gTextNum || !gMap || !uMixed || dExtra || !dExact || !lNum {
		t.Fatalf("unexpected verdicts: gName=%v gNum=%v gTextNum=%v gMap=%v uMixed=%v dExtra=%v dExact=%v lNum=%v",
			gName, gNum, gTextNum, gMap, uMixed, dExtra, dExact, lNum)
	}
}

// TestFindNamesAndNumbersAllOpsAndTargets tests in, hasAny, hasAll, hasOnly
// (and their negations) with mixed text and whole-number queries across claims
// (top-level and nested), resource.data, request.resource.data, and get().data.
func TestFindNamesAndNumbersAllOpsAndTargets(t *testing.T) {
	p1 := fmt.Sprintf("perm:a:%d", rand.IntN(9000)+1000)
	p2 := fmt.Sprintf("perm:b:%d", rand.IntN(9000)+1000)
	otherStr := fmt.Sprintf("perm:other:%d", rand.IntN(9000)+1000)
	n1 := rand.IntN(500) + 10
	n2 := -(rand.IntN(500) + 10)
	otherNum := n1 + 77
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)
	bigInt := int64(9007199254740993) // 2^53 + 1

	rulesBody := fmt.Sprintf(`
    match /c_in/{id} {
      allow get: if '%[1]s' in request.auth.token.perms || %[4]d in request.auth.token.perms;
      allow update: if !('%[1]s' in request.auth.token.perms) && !(%[4]d in request.auth.token.perms);
      allow delete: if %[5]d in request.auth.token.perms || '%[2]s' in request.auth.token.perms;
    }
    match /c_ops/{id} {
      allow get: if request.auth.token.perms.hasAny(['%[1]s', %[4]d]);
      allow create: if request.auth.token.perms.hasAll([%[4]d, '%[1]s']);
      allow update: if request.auth.token.perms.hasOnly(['%[1]s', %[4]d]);
      allow delete: if !request.auth.token.perms.hasOnly(['%[1]s', %[4]d]);
    }
    match /c_ops_neg/{id} {
      allow get: if !request.auth.token.perms.hasAny(['%[1]s', %[4]d]);
      allow update: if !request.auth.token.perms.hasAll([%[4]d, '%[1]s']);
    }
    match /c_pure_int/{id} {
      allow get: if %[4]d in request.auth.token.codes;
      allow create: if request.auth.token.codes.hasAny([%[4]d, %[5]d]);
      allow update: if request.auth.token.codes.hasAll([%[4]d, %[5]d]);
      allow delete: if request.auth.token.codes.hasOnly([%[4]d, %[5]d]);
    }
    match /c_nested/{id} {
      allow get: if '%[1]s' in request.auth.token.org.perms || %[4]d in request.auth.token.org.perms;
      allow update: if request.auth.token.org.perms.hasOnly(['%[1]s', %[4]d]);
    }
    match /doc_old/{id} {
      allow read: if '%[1]s' in resource.data.tags || %[4]d in resource.data.tags;
      allow update: if resource.data.tags.hasAll(['%[1]s', %[4]d]);
      allow delete: if resource.data.tags.hasOnly(['%[1]s', %[4]d]);
    }
    match /doc_old_any/{id} {
      allow get: if resource.data.tags.hasAny([%[4]d, '%[1]s']);
      allow update: if !resource.data.tags.hasAny([%[4]d, '%[1]s']);
      allow delete: if !resource.data.tags.hasOnly(['%[1]s', %[4]d]);
    }
    match /doc_old_big/{id} {
      allow get: if %[7]d in resource.data.tags || '%[1]s' in resource.data.tags;
    }
    match /doc_new/{id} {
      allow create: if '%[1]s' in request.resource.data.tags || %[4]d in request.resource.data.tags;
      allow update: if request.resource.data.tags.hasAll(['%[1]s', %[4]d]) && request.resource.data.tags.hasOnly(['%[1]s', %[4]d, 0]);
    }
    match /doc_new_any/{id} {
      allow create: if request.resource.data.tags.hasAny(['%[1]s', %[4]d]);
      allow update: if !request.resource.data.tags.hasOnly(['%[1]s', %[4]d]);
    }
    match /doc_pure_str/{id} {
      allow get: if '%[1]s' in resource.data.labels;
      allow create: if request.resource.data.labels.hasOnly(['%[1]s']);
      allow update: if resource.data.labels.hasAll(['%[1]s', '%[2]s']);
    }
    match /roles/{uid} {
      allow get: if '%[1]s' in resource.data.perms || %[4]d in resource.data.perms;
    }
    match /by_get/{id} {
      allow get: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.active == true
                 && ('%[1]s' in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms
                     || %[4]d in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms);
      allow create: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms.hasAny(['%[1]s', %[4]d]);
      allow update: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms.hasAll([%[4]d, '%[1]s']);
      allow delete: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms.hasOnly(['%[1]s', %[4]d]);
    }
    match /by_get_neg/{id} {
      allow get: if !get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms.hasOnly(['%[1]s', %[4]d]);
      allow update: if !('%[1]s' in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms)
                    && !(%[4]d in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.perms);
    }
    match /split_rules/{id} {
      allow get: if '%[1]s' in resource.data.mix;
      allow create: if %[4]d in request.resource.data.mix;
      allow update: if '%[1]s' in request.auth.token.split;
      allow delete: if %[4]d in request.auth.token.split;
    }
`, p1, p2, otherStr, n1, n2, otherNum, bigInt)

	env := findNamesAndNumbersLoad(t, rulesBody)
	env.requireFull()

	type listCase struct {
		name      string
		val       any
		inOr      bool // p1 in L || n1 in L
		notInBoth bool // !(p1 in L) && !(n1 in L)
		hasAny    bool // hasAny([p1, n1])
		hasAll    bool // hasAll([p1, n1])
		hasOnly   bool // hasOnly([p1, n1])
		notOnly   bool // !hasOnly([p1, n1])
	}
	cases := []listCase{
		{"only_text", []any{p1}, true, false, true, false, true, false},
		{"only_int", []any{n1}, true, false, true, false, true, false},
		{"only_whole_float", []any{float64(n1)}, true, false, true, false, true, false},
		{"both", []any{p1, n1}, true, false, true, true, true, false},
		{"both_dups", []any{n1, p1, p1, n1}, true, false, true, true, true, false},
		{"empty", []any{}, false, true, false, false, true, false},
		{"other_text", []any{otherStr}, false, true, false, false, false, true},
		{"other_int", []any{otherNum}, false, true, false, false, false, true},
		{"both_plus_extra_str", []any{p1, n1, otherStr}, true, false, true, true, false, true},
		{"both_plus_extra_int", []any{p1, n1, otherNum}, true, false, true, true, false, true},
		{"both_plus_bool_true", []any{p1, n1, true}, true, false, true, true, false, true},
		{"both_plus_bool_false", []any{p1, n1, false}, true, false, true, true, false, true},
		{"both_plus_null", []any{p1, n1, nil}, true, false, true, true, false, true},
		{"both_plus_fraction", []any{p1, n1, float64(n1) + 0.5}, true, false, true, true, false, true},
		{"both_plus_map", []any{p1, n1, map[string]any{"k": 1}}, true, false, true, true, false, true},
		{"both_plus_nested_list", []any{p1, n1, []any{p1}}, true, false, true, true, false, true},
		{"only_int_plus_bool", []any{n1, true}, true, false, true, false, false, true},
		{"only_text_plus_null", []any{p1, nil}, true, false, true, false, false, true},
		{"only_bool", []any{true}, false, true, false, false, false, true},
		{"only_null", []any{nil}, false, true, false, false, false, true},
		{"only_fraction", []any{float64(n1) + 0.5}, false, true, false, false, false, true},
	}

	baseDoc := map[string]any{"v": 1}
	for _, tc := range cases {
		// 1. Claim target (top-level).
		cl := map[string]any{"perms": tc.val}
		if got := env.decide("get", "c_in/1", uid, cl, nil, baseDoc, nil); got != tc.inOr {
			t.Errorf("claim inOr/%s: got %v, want %v", tc.name, got, tc.inOr)
		}
		if got := env.decide("update", "c_in/1", uid, cl, nil, baseDoc, baseDoc); got != tc.notInBoth {
			t.Errorf("claim !in/%s: got %v, want %v", tc.name, got, tc.notInBoth)
		}
		if got := env.decide("get", "c_ops/1", uid, cl, nil, baseDoc, nil); got != tc.hasAny {
			t.Errorf("claim hasAny/%s: got %v, want %v", tc.name, got, tc.hasAny)
		}
		if got := env.decide("create", "c_ops/1", uid, cl, nil, nil, baseDoc); got != tc.hasAll {
			t.Errorf("claim hasAll/%s: got %v, want %v", tc.name, got, tc.hasAll)
		}
		if got := env.decide("update", "c_ops/1", uid, cl, nil, baseDoc, baseDoc); got != tc.hasOnly {
			t.Errorf("claim hasOnly/%s: got %v, want %v", tc.name, got, tc.hasOnly)
		}
		if got := env.decide("delete", "c_ops/1", uid, cl, nil, baseDoc, nil); got != tc.notOnly {
			t.Errorf("claim !hasOnly/%s: got %v, want %v", tc.name, got, tc.notOnly)
		}
		if got := env.decide("get", "c_ops_neg/1", uid, cl, nil, baseDoc, nil); got != !tc.hasAny {
			t.Errorf("claim !hasAny/%s: got %v, want %v", tc.name, got, !tc.hasAny)
		}
		if got := env.decide("update", "c_ops_neg/1", uid, cl, nil, baseDoc, baseDoc); got != !tc.hasAll {
			t.Errorf("claim !hasAll/%s: got %v, want %v", tc.name, got, !tc.hasAll)
		}

		// 2. Nested claim target.
		nested := map[string]any{"org": map[string]any{"perms": tc.val}}
		if got := env.decide("get", "c_nested/1", uid, nested, nil, baseDoc, nil); got != tc.inOr {
			t.Errorf("nested claim inOr/%s: got %v, want %v", tc.name, got, tc.inOr)
		}
		if got := env.decide("update", "c_nested/1", uid, nested, nil, baseDoc, baseDoc); got != tc.hasOnly {
			t.Errorf("nested claim hasOnly/%s: got %v, want %v", tc.name, got, tc.hasOnly)
		}

		// 3. Stored document field (resource.data).
		docWith := map[string]any{"tags": tc.val}
		if got := env.decide("get", "doc_old/1", uid, nil, nil, docWith, nil); got != tc.inOr {
			t.Errorf("resource.data inOr/%s: got %v, want %v", tc.name, got, tc.inOr)
		}
		if got := env.decide("update", "doc_old/1", uid, nil, nil, docWith, docWith); got != tc.hasAll {
			t.Errorf("resource.data hasAll/%s: got %v, want %v", tc.name, got, tc.hasAll)
		}
		if got := env.decide("delete", "doc_old/1", uid, nil, nil, docWith, nil); got != tc.hasOnly {
			t.Errorf("resource.data hasOnly/%s: got %v, want %v", tc.name, got, tc.hasOnly)
		}
		if got := env.decide("get", "doc_old_any/1", uid, nil, nil, docWith, nil); got != tc.hasAny {
			t.Errorf("resource.data hasAny/%s: got %v, want %v", tc.name, got, tc.hasAny)
		}
		if got := env.decide("update", "doc_old_any/1", uid, nil, nil, docWith, docWith); got != !tc.hasAny {
			t.Errorf("resource.data !hasAny/%s: got %v, want %v", tc.name, got, !tc.hasAny)
		}
		if got := env.decide("delete", "doc_old_any/1", uid, nil, nil, docWith, nil); got != tc.notOnly {
			t.Errorf("resource.data !hasOnly/%s: got %v, want %v", tc.name, got, tc.notOnly)
		}

		// 4. Proposed document field (request.resource.data).
		if got := env.decide("create", "doc_new/1", uid, nil, nil, nil, docWith); got != tc.inOr {
			t.Errorf("request.resource.data inOr/%s: got %v, want %v", tc.name, got, tc.inOr)
		}
		if got := env.decide("create", "doc_new_any/1", uid, nil, nil, nil, docWith); got != tc.hasAny {
			t.Errorf("request.resource.data hasAny/%s: got %v, want %v", tc.name, got, tc.hasAny)
		}
		if got := env.decide("update", "doc_new_any/1", uid, nil, nil, baseDoc, docWith); got != tc.notOnly {
			t.Errorf("request.resource.data !hasOnly/%s: got %v, want %v", tc.name, got, tc.notOnly)
		}

		// 5. get() document field (including co-located `active: true` field on the same get() doc).
		docs := map[string]map[string]any{
			"roles/" + uid: {"active": true, "perms": tc.val},
			"by_get/1":     baseDoc,
			"by_get_neg/1": baseDoc,
		}
		if got := env.decide("get", "by_get/1", uid, nil, docs, baseDoc, nil); got != tc.inOr {
			t.Errorf("get().data inOr/%s: got %v, want %v", tc.name, got, tc.inOr)
		}
		if got := env.decide("create", "by_get/2", uid, nil, docs, nil, baseDoc); got != tc.hasAny {
			t.Errorf("get().data hasAny/%s: got %v, want %v", tc.name, got, tc.hasAny)
		}
		if got := env.decide("update", "by_get/1", uid, nil, docs, baseDoc, baseDoc); got != tc.hasAll {
			t.Errorf("get().data hasAll/%s: got %v, want %v", tc.name, got, tc.hasAll)
		}
		if got := env.decide("delete", "by_get/1", uid, nil, docs, baseDoc, nil); got != tc.hasOnly {
			t.Errorf("get().data hasOnly/%s: got %v, want %v", tc.name, got, tc.hasOnly)
		}
		if got := env.decide("get", "by_get_neg/1", uid, nil, docs, baseDoc, nil); got != tc.notOnly {
			t.Errorf("get().data !hasOnly/%s: got %v, want %v", tc.name, got, tc.notOnly)
		}
		if got := env.decide("update", "by_get_neg/1", uid, nil, docs, baseDoc, baseDoc); got != tc.notInBoth {
			t.Errorf("get().data !in/%s: got %v, want %v", tc.name, got, tc.notInBoth)
		}
	}

	// Negative integer and 0 in rules (reversed order int || text, and hasOnly with 0).
	if !env.decide("delete", "c_in/1", uid, map[string]any{"perms": []any{n2}}, nil, baseDoc, nil) {
		t.Error("negative int in claim failed")
	}
	if !env.decide("update", "doc_new/1", uid, nil, nil, baseDoc, map[string]any{"tags": []any{p1, n1, 0}}) {
		t.Error("request.resource.data hasAll+hasOnly with 0 failed")
	}
	if env.decide("update", "doc_new/1", uid, nil, nil, baseDoc, map[string]any{"tags": []any{p1, n1, 0, true}}) {
		t.Error("request.resource.data hasOnly allowed extra bool")
	}

	// Large 64-bit integer past 2^53 stays exact (no float64 rounding).
	if !env.decide("get", "doc_old_big/1", uid, nil, nil, map[string]any{"tags": []any{bigInt}}, nil) {
		t.Error("bigInt in resource.data.tags failed")
	}
	if env.decide("get", "doc_old_big/1", uid, nil, nil, map[string]any{"tags": []any{bigInt - 1}}, nil) {
		t.Error("bigInt-1 falsely matched bigInt")
	}

	// Pure-int rule evaluated against mixed runtime lists (with texts/bools/nulls beside ints).
	if !env.decide("get", "c_pure_int/1", uid, map[string]any{"codes": []any{p1, n1, true}}, nil, baseDoc, nil) {
		t.Error("pure-int `in` missed int in mixed list")
	}
	if !env.decide("create", "c_pure_int/1", uid, map[string]any{"codes": []any{p1, n2, nil}}, nil, nil, baseDoc) {
		t.Error("pure-int hasAny missed negative int in mixed list")
	}
	if !env.decide("update", "c_pure_int/1", uid, map[string]any{"codes": []any{p1, n1, n2, map[string]any{"a": 1}}}, nil, baseDoc, baseDoc) {
		t.Error("pure-int hasAll missed ints in mixed list")
	}
	if env.decide("delete", "c_pure_int/1", uid, map[string]any{"codes": []any{n1, p1}}, nil, baseDoc, nil) {
		t.Error("pure-int hasOnly allowed extra text")
	}
	if !env.decide("delete", "c_pure_int/1", uid, map[string]any{"codes": []any{n1, n2}}, nil, baseDoc, nil) {
		t.Error("pure-int hasOnly refused matching ints")
	}
	if !env.decide("delete", "c_pure_int/1", uid, map[string]any{"codes": []any{}}, nil, baseDoc, nil) {
		t.Error("pure-int hasOnly refused empty list")
	}

	// Pure-string document rule evaluated against mixed runtime lists.
	if !env.decide("get", "doc_pure_str/1", uid, nil, nil, map[string]any{"labels": []any{p1, n1, true}}, nil) {
		t.Error("pure-string resource.data `in` missed string in mixed list")
	}
	if env.decide("create", "doc_pure_str/1", uid, nil, nil, nil, map[string]any{"labels": []any{p1, n1}}) {
		t.Error("pure-string request.resource.data hasOnly allowed extra int")
	}
	if !env.decide("update", "doc_pure_str/1", uid, nil, nil, map[string]any{"labels": []any{p1, p2, nil}}, baseDoc) {
		t.Error("pure-string resource.data hasAll missed strings in mixed list")
	}

	// Separate allow statements using text and int on the same field/claim.
	if !env.decide("get", "split_rules/1", uid, nil, nil, map[string]any{"mix": []any{p1, n1}}, nil) {
		t.Error("split rules text on resource.data failed")
	}
	if !env.decide("create", "split_rules/1", uid, nil, nil, nil, map[string]any{"mix": []any{p1, n1}}) {
		t.Error("split rules int on request.resource.data failed")
	}
	if !env.decide("update", "split_rules/1", uid, map[string]any{"split": []any{p1, n1}}, nil, baseDoc, baseDoc) {
		t.Error("split rules text on claim failed")
	}
	if !env.decide("delete", "split_rules/1", uid, map[string]any{"split": []any{p1, n1}}, nil, baseDoc, nil) {
		t.Error("split rules int on claim failed")
	}

	// Missing get() document must deny both positive and negated rules (no 400).
	missingDocs := map[string]map[string]any{"by_get/1": baseDoc, "by_get_neg/1": baseDoc}
	if env.decide("get", "by_get/1", uid, nil, missingDocs, baseDoc, nil) {
		t.Error("missing get() doc allowed positive rule")
	}
	if env.decide("get", "by_get_neg/1", uid, nil, missingDocs, baseDoc, nil) {
		t.Error("missing get() doc allowed !hasOnly")
	}
	if env.decide("update", "by_get_neg/1", uid, nil, missingDocs, baseDoc, baseDoc) {
		t.Error("missing get() doc allowed !in")
	}
}

// TestFindNamesAndNumbersTypeDistinction verifies that whole numbers and their
// decimal text representations (7 vs '7', 0 vs '0', -n vs '-n') and encoding-like
// strings ('n:7', 's:a', 'i:7', 'o:') never collide across any operator or target.
func TestFindNamesAndNumbersTypeDistinction(t *testing.T) {
	n := rand.IntN(800) + 10
	neg := -(rand.IntN(800) + 10)
	nStr := strconv.Itoa(n)
	negStr := strconv.Itoa(neg)
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /num_only/{id} {
      allow get: if %[1]d in request.auth.token.p;
      allow create: if !(%[1]d in request.auth.token.p);
      allow update: if request.auth.token.p.hasAny([%[1]d, 0, %[2]d]);
      allow delete: if request.auth.token.p.hasOnly([%[1]d]);
    }
    match /str_only/{id} {
      allow get: if '%[3]s' in request.auth.token.p;
      allow create: if !('%[3]s' in request.auth.token.p);
      allow update: if request.auth.token.p.hasAny(['%[3]s', '0', '%[4]s']);
      allow delete: if request.auth.token.p.hasOnly(['%[3]s']);
    }
    match /both_same_digits/{id} {
      allow get: if request.auth.token.p.hasAll([%[1]d, '%[3]s']);
      allow update: if request.auth.token.p.hasOnly([%[1]d, '%[3]s']);
      allow create: if request.resource.data.p.hasAll([%[1]d, '%[3]s']) && request.resource.data.p.hasOnly([%[1]d, '%[3]s']);
      allow delete: if resource.data.p.hasAll([%[1]d, '%[3]s']);
    }
    match /collision_traps/{id} {
      allow get: if %[1]d in request.auth.token.p || 'n:%[3]s' in request.auth.token.p;
      allow create: if request.resource.data.p.hasOnly(['n:%[3]s']);
      allow update: if get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.p.hasOnly([%[1]d]);
    }
`, n, neg, nStr, negStr)

	env := findNamesAndNumbersLoad(t, rulesBody)
	env.requireFull()

	baseDoc := map[string]any{"v": 1}
	// Text '7' must NOT match int 7.
	for _, list := range [][]any{{nStr}, {"0"}, {negStr}, {"n:" + nStr}, {"s:" + nStr}, {"i:" + nStr}, {"o:"}} {
		cl := map[string]any{"p": list}
		if env.decide("get", "num_only/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("int %d matched text list %v", n, list)
		}
		if !env.decide("create", "num_only/1", uid, cl, nil, nil, baseDoc) {
			t.Errorf("!(int %d in %v) should be true", n, list)
		}
		if env.decide("update", "num_only/1", uid, cl, nil, baseDoc, baseDoc) {
			t.Errorf("hasAny([%d, 0, %d]) matched text list %v", n, neg, list)
		}
		if env.decide("delete", "num_only/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("hasOnly([%d]) matched text list %v", n, list)
		}
	}

	// Int 7 must NOT match text '7'.
	for _, list := range [][]any{{n}, {0}, {neg}, {float64(n)}} {
		cl := map[string]any{"p": list}
		if env.decide("get", "str_only/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("text %q matched int list %v", nStr, list)
		}
		if !env.decide("create", "str_only/1", uid, cl, nil, nil, baseDoc) {
			t.Errorf("!(text %q in %v) should be true", nStr, list)
		}
		if env.decide("update", "str_only/1", uid, cl, nil, baseDoc, baseDoc) {
			t.Errorf("hasAny([%q, '0', %q]) matched int list %v", nStr, negStr, list)
		}
		if env.decide("delete", "str_only/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("hasOnly([%q]) matched int list %v", nStr, list)
		}
	}

	// Both [n, "n"] required for hasAll([n, "n"]), and neither alone suffices.
	if env.decide("get", "both_same_digits/1", uid, map[string]any{"p": []any{n}}, nil, baseDoc, nil) {
		t.Error("hasAll([n, 'n']) matched [n] alone")
	}
	if env.decide("get", "both_same_digits/1", uid, map[string]any{"p": []any{nStr}}, nil, baseDoc, nil) {
		t.Error("hasAll([n, 'n']) matched ['n'] alone")
	}
	if !env.decide("get", "both_same_digits/1", uid, map[string]any{"p": []any{n, nStr}}, nil, baseDoc, nil) {
		t.Error("hasAll([n, 'n']) refused [n, 'n']")
	}
	if !env.decide("update", "both_same_digits/1", uid, map[string]any{"p": []any{n, nStr}}, nil, baseDoc, baseDoc) {
		t.Error("hasOnly([n, 'n']) refused [n, 'n']")
	}
	if !env.decide("create", "both_same_digits/1", uid, nil, nil, nil, map[string]any{"p": []any{n, nStr}}) {
		t.Error("request.resource.data hasAll+hasOnly([n, 'n']) refused [n, 'n']")
	}
	if env.decide("create", "both_same_digits/1", uid, nil, nil, nil, map[string]any{"p": []any{n}}) {
		t.Error("request.resource.data hasAll([n, 'n']) allowed [n]")
	}
	if !env.decide("delete", "both_same_digits/1", uid, nil, nil, map[string]any{"p": []any{n, nStr}}, nil) {
		t.Error("resource.data hasAll([n, 'n']) refused [n, 'n']")
	}
	if env.decide("delete", "both_same_digits/1", uid, nil, nil, map[string]any{"p": []any{nStr}}, nil) {
		t.Error("resource.data hasAll([n, 'n']) allowed ['n']")
	}

	// Encoding-prefix traps: "n:<n>" must not collide with int <n>.
	if !env.decide("create", "collision_traps/1", uid, nil, nil, nil, map[string]any{"p": []any{"n:" + nStr}}) {
		t.Error("hasOnly(['n:...']) refused ['n:...']")
	}
	if env.decide("create", "collision_traps/1", uid, nil, nil, nil, map[string]any{"p": []any{n}}) {
		t.Error("hasOnly(['n:...']) allowed int n")
	}
	docsTrap := map[string]map[string]any{"roles/" + uid: {"p": []any{"n:" + nStr}}, "collision_traps/1": baseDoc}
	if env.decide("update", "collision_traps/1", uid, nil, docsTrap, baseDoc, baseDoc) {
		t.Error("get().data hasOnly([n]) allowed ['n:...']")
	}
	docsOk := map[string]map[string]any{"roles/" + uid: {"p": []any{n}}, "collision_traps/1": baseDoc}
	if !env.decide("update", "collision_traps/1", uid, nil, docsOk, baseDoc, baseDoc) {
		t.Error("get().data hasOnly([n]) refused [n]")
	}
}

// TestFindNamesAndNumbersMapKeys verifies that `in` (and `!in`) finds a name
// among the keys of a map across claims, resource.data, request.resource.data,
// and get().data, while whole numbers do not match map keys and list-only
// methods (hasAny, hasAll, hasOnly) fail closed on maps.
func TestFindNamesAndNumbersMapKeys(t *testing.T) {
	k1 := fmt.Sprintf("perm:map:%d", rand.IntN(9000)+1000)
	kOther := fmt.Sprintf("perm:other:%d", rand.IntN(9000)+1000)
	n1 := rand.IntN(500) + 10
	n1Str := strconv.Itoa(n1)
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /claim_map/{id} {
      allow get: if '%[1]s' in request.auth.token.perms || %[2]d in request.auth.token.perms;
      allow update: if !('%[1]s' in request.auth.token.perms);
      allow create: if request.auth.token.perms.hasAny(['%[1]s', %[2]d]);
      allow delete: if !request.auth.token.perms.hasAny(['%[1]s', %[2]d]);
    }
    match /claim_map_listops/{id} {
      allow get: if request.auth.token.perms.hasAll(['%[1]s']);
      allow create: if !request.auth.token.perms.hasAll(['%[1]s']);
      allow update: if request.auth.token.perms.hasOnly(['%[1]s']);
      allow delete: if !request.auth.token.perms.hasOnly(['%[1]s']);
    }
    match /claim_map_num/{id} {
      allow get: if %[2]d in request.auth.token.perms;
    }
    match /claim_nested_map/{id} {
      allow get: if '%[1]s' in request.auth.token.org.perms;
      allow update: if !('%[1]s' in request.auth.token.org.perms);
    }
    match /doc_old_map/{id} {
      allow get: if '%[1]s' in resource.data.roles || %[2]d in resource.data.roles;
      allow update: if !('%[1]s' in resource.data.roles);
      allow delete: if request.auth.uid in resource.data.members;
    }
    match /doc_new_map/{id} {
      allow create: if '%[1]s' in request.resource.data.roles || %[2]d in request.resource.data.roles;
      allow update: if !('%[1]s' in request.resource.data.roles);
    }
    match /get_map/{id} {
      allow get: if '%[1]s' in get(/databases/$(database)/documents/acl/$(id)).data.roles
                 || %[2]d in get(/databases/$(database)/documents/acl/$(id)).data.roles;
      allow update: if !('%[1]s' in get(/databases/$(database)/documents/acl/$(id)).data.roles);
      allow delete: if request.auth.uid in get(/databases/$(database)/documents/acl/$(id)).data.members;
    }
    match /doc_map_listops/{id} {
      allow get: if resource.data.roles.hasAny(['%[1]s', %[2]d]);
      allow update: if !resource.data.roles.hasOnly(['%[1]s', %[2]d]);
    }
`, k1, n1)

	env := findNamesAndNumbersLoad(t, rulesBody)
	env.requireFull()

	baseDoc := map[string]any{"v": 1}

	// Keys present with various value types (including null, false, 0, "", empty list) all match `in`.
	presentMaps := []struct {
		name string
		m    map[string]any
	}{
		{"bool_true", map[string]any{k1: true}},
		{"bool_false", map[string]any{k1: false}},
		{"null_val", map[string]any{k1: nil}},
		{"zero_val", map[string]any{k1: 0}},
		{"empty_str", map[string]any{k1: ""}},
		{"list_val", map[string]any{k1: []any{1}}},
		{"multi_keys", map[string]any{kOther: 1, k1: "ok"}},
	}
	for _, tc := range presentMaps {
		if !env.decide("get", "claim_map/1", uid, map[string]any{"perms": tc.m}, nil, baseDoc, nil) {
			t.Errorf("claim map in/%s: want true", tc.name)
		}
		if env.decide("update", "claim_map/1", uid, map[string]any{"perms": tc.m}, nil, baseDoc, baseDoc) {
			t.Errorf("claim map !in/%s: want false", tc.name)
		}
		if !env.decide("get", "claim_nested_map/1", uid, map[string]any{"org": map[string]any{"perms": tc.m}}, nil, baseDoc, nil) {
			t.Errorf("nested claim map in/%s: want true", tc.name)
		}
		if !env.decide("get", "doc_old_map/1", uid, nil, nil, map[string]any{"roles": tc.m}, nil) {
			t.Errorf("resource.data map in/%s: want true", tc.name)
		}
		if !env.decide("create", "doc_new_map/1", uid, nil, nil, nil, map[string]any{"roles": tc.m}) {
			t.Errorf("request.resource.data map in/%s: want true", tc.name)
		}
		docs := map[string]map[string]any{"acl/1": {"roles": tc.m}, "get_map/1": baseDoc}
		if !env.decide("get", "get_map/1", uid, nil, docs, baseDoc, nil) {
			t.Errorf("get().data map in/%s: want true", tc.name)
		}
	}

	// Absent key and empty map: `in` is false, `!in` is true.
	for _, tc := range []struct {
		name string
		m    map[string]any
	}{
		{"other_key", map[string]any{kOther: true}},
		{"empty_map", map[string]any{}},
		{"stringified_int_key", map[string]any{n1Str: true}},
	} {
		if env.decide("get", "claim_map/1", uid, map[string]any{"perms": tc.m}, nil, baseDoc, nil) {
			t.Errorf("claim map in/%s: want false", tc.name)
		}
		if !env.decide("update", "claim_map/1", uid, map[string]any{"perms": tc.m}, nil, baseDoc, baseDoc) {
			t.Errorf("claim map !in/%s: want true", tc.name)
		}
		if !env.decide("update", "claim_nested_map/1", uid, map[string]any{"org": map[string]any{"perms": tc.m}}, nil, baseDoc, baseDoc) {
			t.Errorf("nested claim map !in/%s: want true", tc.name)
		}
		if env.decide("get", "doc_old_map/1", uid, nil, nil, map[string]any{"roles": tc.m}, nil) {
			t.Errorf("resource.data map in/%s: want false", tc.name)
		}
		if !env.decide("update", "doc_old_map/1", uid, nil, nil, map[string]any{"roles": tc.m}, baseDoc) {
			t.Errorf("resource.data map !in/%s: want true", tc.name)
		}
		if env.decide("create", "doc_new_map/1", uid, nil, nil, nil, map[string]any{"roles": tc.m}) {
			t.Errorf("request.resource.data map in/%s: want false", tc.name)
		}
		if !env.decide("update", "doc_new_map/1", uid, nil, nil, baseDoc, map[string]any{"roles": tc.m}) {
			t.Errorf("request.resource.data map !in/%s: want true", tc.name)
		}
		docs := map[string]map[string]any{"acl/1": {"roles": tc.m}, "get_map/1": baseDoc}
		if env.decide("get", "get_map/1", uid, nil, docs, baseDoc, nil) {
			t.Errorf("get().data map in/%s: want false", tc.name)
		}
		if !env.decide("update", "get_map/1", uid, nil, docs, baseDoc, baseDoc) {
			t.Errorf("get().data map !in/%s: want true", tc.name)
		}
	}

	// Whole number `n in {'n': true}` must be false.
	if env.decide("get", "claim_map_num/1", uid, map[string]any{"perms": map[string]any{n1Str: true}}, nil, baseDoc, nil) {
		t.Errorf("int %d in map {%q: true} must be false", n1, n1Str)
	}

	// Dynamic string key (`request.auth.uid in map`) on resource.data and get().data.
	if !env.decide("delete", "doc_old_map/1", uid, nil, nil, map[string]any{"members": map[string]any{uid: "editor"}}, nil) {
		t.Error("uid in resource.data.members map failed")
	}
	if env.decide("delete", "doc_old_map/1", uid, nil, nil, map[string]any{"members": map[string]any{"other": "editor"}}, nil) {
		t.Error("non-member uid in resource.data.members map allowed")
	}
	aclDocs := map[string]map[string]any{"acl/1": {"members": map[string]any{uid: true}}, "get_map/1": baseDoc}
	if !env.decide("delete", "get_map/1", uid, nil, aclDocs, baseDoc, nil) {
		t.Error("uid in get().data.members map failed")
	}
	aclDocsOther := map[string]map[string]any{"acl/1": {"members": map[string]any{"other": true}}, "get_map/1": baseDoc}
	if env.decide("delete", "get_map/1", uid, nil, aclDocsOther, baseDoc, nil) {
		t.Error("non-member uid in get().data.members map allowed")
	}

	// List methods (hasAny, hasAll, hasOnly and their negations) on a map must ALL say no.
	for _, m := range []map[string]any{{k1: true}, {}} {
		cl := map[string]any{"perms": m}
		if env.decide("create", "claim_map/1", uid, cl, nil, nil, baseDoc) {
			t.Errorf("map.hasAny(%v) must fail closed", m)
		}
		if env.decide("delete", "claim_map/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("!map.hasAny(%v) must fail closed", m)
		}
		if env.decide("get", "claim_map_listops/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("map.hasAll(%v) must fail closed", m)
		}
		if env.decide("create", "claim_map_listops/1", uid, cl, nil, nil, baseDoc) {
			t.Errorf("!map.hasAll(%v) must fail closed", m)
		}
		if env.decide("update", "claim_map_listops/1", uid, cl, nil, baseDoc, baseDoc) {
			t.Errorf("map.hasOnly(%v) must fail closed", m)
		}
		if env.decide("delete", "claim_map_listops/1", uid, cl, nil, baseDoc, nil) {
			t.Errorf("!map.hasOnly(%v) must fail closed", m)
		}
		if env.decide("get", "doc_map_listops/1", uid, nil, nil, map[string]any{"roles": m}, nil) {
			t.Errorf("resource.data map.hasAny(%v) must fail closed", m)
		}
		if env.decide("update", "doc_map_listops/1", uid, nil, nil, map[string]any{"roles": m}, baseDoc) {
			t.Errorf("!resource.data map.hasOnly(%v) must fail closed", m)
		}
	}
}

// TestFindNamesAndNumbersIsolationAndQueries verifies error isolation when a
// claim or field is missing or of another kind (across ||, separate allow rules,
// and unrelated match blocks), helper functions and let bindings, and list query
// planning with mixed claims and maps.
func TestFindNamesAndNumbersIsolationAndQueries(t *testing.T) {
	p1 := fmt.Sprintf("orders:view:%d", rand.IntN(9000)+1000)
	n1 := rand.IntN(500) + 10
	owner := fmt.Sprintf("owner-%d", rand.IntN(9000)+1000)
	other := fmt.Sprintf("other-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    function hasPerm(p) {
      return p in request.auth.token.perms;
    }
    function okMixed(xs) {
      let ys = xs;
      return ys.hasAny(['%[1]s', %[2]d]);
    }
    match /unrelated/{id} {
      allow get: if request.auth != null;
    }
    match /or_right/{id} {
      allow read: if ('%[1]s' in request.auth.token.perms || %[2]d in request.auth.token.perms)
                  || request.auth.uid == resource.data.owner;
      allow update: if okMixed(request.auth.token.perms) || request.auth.uid == resource.data.owner;
      allow delete: if !('%[1]s' in request.auth.token.perms) && !(%[2]d in request.auth.token.perms);
    }
    match /or_left/{id} {
      allow get: if request.auth.uid == resource.data.owner
                 || request.auth.token.perms.hasAll(['%[1]s', %[2]d]);
      allow update: if request.auth.uid == resource.data.owner
                    || request.auth.token.perms.hasOnly(['%[1]s', %[2]d]);
    }
    match /two_rules/{id} {
      allow get: if hasPerm('%[1]s') || hasPerm(%[2]d);
      allow get: if request.auth.uid == resource.data.owner;
    }
    match /nested_or/{id} {
      allow get: if ('%[1]s' in request.auth.token.org.perms || %[2]d in request.auth.token.org.perms)
                 || request.auth.uid == resource.data.owner;
    }
    match /doc_or/{id} {
      allow get: if ('%[1]s' in resource.data.tags || %[2]d in resource.data.tags)
                 || request.auth.uid == resource.data.owner;
      allow create: if request.resource.data.tags.hasAny(['%[1]s', %[2]d])
                    || request.auth.uid == request.resource.data.owner;
    }
    match /list_claim_only/{id} {
      allow read: if '%[1]s' in request.auth.token.perms || %[2]d in request.auth.token.perms;
    }
    match /list_claim_any/{id} {
      allow list: if resource.data.owner == request.auth.uid
                  || request.auth.token.perms.hasAny(['%[1]s', %[2]d]);
    }
    match /list_doc_mixed/{id} {
      allow read: if '%[1]s' in resource.data.tags || %[2]d in resource.data.tags;
    }
`, p1, n1)

	env := findNamesAndNumbersLoad(t, rulesBody)
	env.requireFull()

	ownedDoc := map[string]any{"owner": owner}

	type badForm struct {
		name    string
		present bool
		val     any
	}
	badForms := []badForm{
		{"missing", false, nil},
		{"string", true, p1},
		{"number", true, n1},
		{"bool_true", true, true},
		{"bool_false", true, false},
		{"null", true, nil},
	}

	for _, bf := range badForms {
		cl := map[string]any{}
		nestedInner := map[string]any{"org": map[string]any{}}
		nestedOuter := map[string]any{}
		if bf.present {
			cl["perms"] = bf.val
			nestedInner["org"] = map[string]any{"perms": bf.val}
			nestedOuter["org"] = bf.val
		}

		// Unrelated match block still allows.
		if !env.decide("get", "unrelated/1", other, cl, nil, ownedDoc, nil) {
			t.Errorf("unrelated rule blocked by %s claim", bf.name)
		}
		// || fallback (both orders) allows owner and denies non-owner.
		if !env.decide("get", "or_right/1", owner, cl, nil, ownedDoc, nil) {
			t.Errorf("or_right owner get blocked by %s claim", bf.name)
		}
		if env.decide("get", "or_right/1", other, cl, nil, ownedDoc, nil) {
			t.Errorf("or_right other get allowed by %s claim", bf.name)
		}
		if !env.decide("update", "or_right/1", owner, cl, nil, ownedDoc, ownedDoc) {
			t.Errorf("or_right owner update blocked by %s claim", bf.name)
		}
		if env.decide("delete", "or_right/1", other, cl, nil, ownedDoc, nil) {
			t.Errorf("or_right !in allowed by non-list %s claim", bf.name)
		}
		if !env.decide("get", "or_left/1", owner, cl, nil, ownedDoc, nil) {
			t.Errorf("or_left owner get blocked by %s claim", bf.name)
		}
		if !env.decide("update", "or_left/1", owner, cl, nil, ownedDoc, ownedDoc) {
			t.Errorf("or_left owner update blocked by %s claim", bf.name)
		}
		// Separate allow rule in same match block still allows owner.
		if !env.decide("get", "two_rules/1", owner, cl, nil, ownedDoc, nil) {
			t.Errorf("two_rules owner get blocked by %s claim", bf.name)
		}
		if env.decide("get", "two_rules/1", other, cl, nil, ownedDoc, nil) {
			t.Errorf("two_rules other get allowed by %s claim", bf.name)
		}
		// Nested claim missing/wrong-kind (inner and outer) still allows owner via ||.
		if !env.decide("get", "nested_or/1", owner, nestedInner, nil, ownedDoc, nil) {
			t.Errorf("nested_or inner owner blocked by %s", bf.name)
		}
		if !env.decide("get", "nested_or/1", owner, nestedOuter, nil, ownedDoc, nil) {
			t.Errorf("nested_or outer owner blocked by %s", bf.name)
		}
		if env.decide("get", "nested_or/1", other, nestedInner, nil, ownedDoc, nil) {
			t.Errorf("nested_or inner other allowed by %s", bf.name)
		}

		// Document field missing/wrong-kind still allows owner via ||.
		doc := map[string]any{"owner": owner}
		if bf.present {
			doc["tags"] = bf.val
		}
		if !env.decide("get", "doc_or/1", owner, nil, nil, doc, nil) {
			t.Errorf("doc_or resource.data owner blocked by %s", bf.name)
		}
		if env.decide("get", "doc_or/1", other, nil, nil, doc, nil) {
			t.Errorf("doc_or resource.data other allowed by %s", bf.name)
		}
		if !env.decide("create", "doc_or/2", owner, nil, nil, nil, doc) {
			t.Errorf("doc_or request.resource.data owner blocked by %s", bf.name)
		}
		if env.decide("create", "doc_or/2", other, nil, nil, nil, doc) {
			t.Errorf("doc_or request.resource.data other allowed by %s", bf.name)
		}

		// Query planning with wrong-kind claim: list_claim_only denied; list_claim_any falls back to owner filter!
		if _, err := env.plan("list_claim_only", other, cl); !errors.Is(err, ErrDenied) {
			t.Errorf("list_claim_only with %s claim: err=%v, want ErrDenied", bf.name, err)
		}
		rf, err := env.plan("list_claim_any", owner, cl)
		if err != nil {
			t.Errorf("list_claim_any owner fallback with %s claim: err=%v, want conditional filter", bf.name, err)
		} else if rf.pred == nil {
			t.Errorf("list_claim_any owner fallback with %s claim: pred=nil (unrestricted!), want owner filter", bf.name)
		}
	}

	// Query planning when claim matches: full collection access (pred == nil).
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"text", []any{p1}, true},
		{"int", []any{n1}, true},
		{"mixed_with_extra", []any{n1, true, nil}, true},
		{"map_with_key", map[string]any{p1: 1}, true},
		{"map_other_key", map[string]any{"other": 1}, false},
		{"map_stringified_int", map[string]any{strconv.Itoa(n1): 1}, false},
		{"stringified_int_list", []any{strconv.Itoa(n1)}, false},
	} {
		rf, err := env.plan("list_claim_only", other, map[string]any{"perms": tc.val})
		gotAllowAll := err == nil && rf.pred == nil
		if gotAllowAll != tc.want {
			t.Errorf("list_claim_only/%s: allowAll=%v (err=%v, pred=%v), want %v", tc.name, gotAllowAll, err, rf.pred, tc.want)
		}
	}

	// list_claim_any: list with int or text -> allowAll; map claim -> owner filter (NOT allowAll!).
	for _, val := range []any{[]any{p1}, []any{n1}, []any{n1, nil}} {
		rf, err := env.plan("list_claim_any", other, map[string]any{"perms": val})
		if err != nil || rf.pred != nil {
			t.Errorf("list_claim_any matching %v: err=%v pred=%v, want allowAll", val, err, rf.pred)
		}
	}
	rfMap, err := env.plan("list_claim_any", owner, map[string]any{"perms": map[string]any{p1: 1}})
	if err != nil || rfMap.pred == nil {
		t.Errorf("list_claim_any with map claim: err=%v pred=%v, want owner filter (not allowAll)", err, rfMap.pred)
	}

	// allow read on resource.data: get works, and list query must NEVER allow all documents unfiltered.
	if !env.decide("get", "list_doc_mixed/1", other, nil, nil, map[string]any{"tags": []any{n1}}, nil) {
		t.Error("allow read get on resource.data with int failed")
	}
	if rf, err := env.plan("list_doc_mixed", other, nil); err == nil && rf.pred == nil {
		t.Error("list_doc_mixed returned unconstrained allowAll filter")
	}
}
