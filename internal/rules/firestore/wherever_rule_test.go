package firestore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func whereverTranslate(t *testing.T, body ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(body, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("expected every allow translated cleanly, got %d/%d:\n%s", r.Translated, r.Allows, r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func whereverEval(t *testing.T, res *Result, eng *rules.Engine, who rules.Ref, action string, op Op, mask []string) (bool, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r, rctx, err := res.Manifest.Request(op)
	if err != nil {
		return false, err
	}
	if mask != nil {
		m := make([]any, len(mask))
		for i, f := range mask {
			m[i] = f
		}
		rctx["updateMask"] = m
	}
	d, err := eng.Evaluate(ctx, rules.Request{Subject: who, Action: action, Resource: r, Context: rctx})
	if err != nil {
		return false, err
	}
	return d.Allow, nil
}

func whereverPlanList(t *testing.T, res *Result, eng *rules.Engine, who rules.Ref, coll string, op Op) (rules.Plan, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	typ, rctx, err := res.Manifest.ListAs(coll, op)
	if err != nil {
		return rules.Plan{}, err
	}
	top := strings.SplitN(strings.Trim(coll, "/"), "/", 2)[0]
	return eng.Plan(ctx, rules.PlanRequest{
		Subject:      who,
		Action:       "list",
		ResourceType: typ,
		Context:      rctx,
		Parents:      []rules.Ref{{Type: "Collection", ID: top}},
	})
}

func TestWhereverRuleDepths(t *testing.T) {
	for _, form := range []struct {
		name string
		rule string
		coll string
	}{
		{"single match", `match /{path=**}/items/{item} { allow read: if resource.data.open == true; }`, "items"},
		{"nested match", "match /{anyPath=**} {\n  match /items/{itemID} {\n    allow read: if resource.data.open == true;\n  }\n}", "items"},
		{"hyphen and digit collection with renamed wildcard", `match /{treeRoot=**}/order-items2/{entryID} { allow get, list, delete: if resource.data.open == true; }`, "order-items2"},
	} {
		t.Run(form.name, func(t *testing.T) {
			res, eng := whereverTranslate(t, form.rule)
			paths := []string{
				form.coll + "/a",
				"partners/gold/" + form.coll + "/acme",
				"orgs/o1/partners/gold/" + form.coll + "/acme",
				"regions/eu/orgs/o1/partners/gold/" + form.coll + "/acme",
				form.coll + "/a/" + form.coll + "/b",
				"partners/gold/" + form.coll + "/acme/" + form.coll + "/sub",
				"partners/gold-2.0/" + form.coll + "/acme_1",
				"orgs/org:1/partners/café/" + form.coll + "/it-9",
			}
			for _, p := range paths {
				allowOpen, err := whereverEval(t, res, eng, guest, "get", Op{Path: p, Old: map[string]any{"open": true}}, nil)
				if err != nil || !allowOpen {
					t.Errorf("%s (open=true): allow=%v err=%v, want true", p, allowOpen, err)
				}
				allowClosed, err := whereverEval(t, res, eng, guest, "get", Op{Path: p, Old: map[string]any{"open": false}}, nil)
				if err != nil || allowClosed {
					t.Errorf("%s (open=false): allow=%v err=%v, want false", p, allowClosed, err)
				}
			}
		})
	}
}

func TestWhereverRuleBoundaries(t *testing.T) {
	res, eng := whereverTranslate(t, `match /{scope=**}/items/{item} { allow read; }`)

	// Positive anchor at depth 2 so the rule is active.
	if allow, err := whereverEval(t, res, eng, guest, "get", Op{Path: "partners/gold/items/acme", Old: map[string]any{}}, nil); err != nil || !allow {
		t.Fatalf("partners/gold/items/acme: allow=%v err=%v, want true", allow, err)
	}

	// Must cover no other collection and no collection inside an items document.
	denied := []string{
		"other/a",
		"items2/a",
		"my_items/a",
		"partners/gold/other/acme",
		"orgs/o1/partners/gold/other/acme",
		"items/a/notes/n1",
		"partners/gold/items/acme/notes/n1",
		"orgs/o1/partners/gold/items/acme/notes/n1",
		"items/a/notes/n1/replies/r1",
		"other/items",
		"other/items/sub/d1",
		"partners/items/other/acme",
	}
	for _, p := range denied {
		allow, err := whereverEval(t, res, eng, guest, "get", Op{Path: p, Old: map[string]any{}}, nil)
		if allow {
			t.Errorf("%s: allowed, want refused", p)
		}
		if err != nil && !errors.Is(err, ErrNoMatch) {
			t.Errorf("%s: unexpected error %v", p, err)
		}
	}

	// List on other collections or subcollections inside items must also be refused.
	for _, coll := range []string{"other", "partners/gold/other", "items/a/notes", "partners/gold/items/acme/notes"} {
		plan, err := whereverPlanList(t, res, eng, guest, coll, Op{})
		if err == nil && plan.Outcome != rules.PlanDenyAll {
			t.Errorf("list %s: plan=%+v, want denied", coll, plan)
		}
	}
}

func TestWhereverRuleTwoMatches(t *testing.T) {
	t.Run("leading wildcard and fixed subcollections", func(t *testing.T) {
		res, eng := whereverTranslate(t,
			`match /{prefix=**}/order-items/{itemID} {`,
			`  allow get: if resource.data.fromAny == true;`,
			`  allow update: if itemID == 'via-any';`,
			`}`,
			`match /partners/{partnerID}/order-items/{itemID} {`,
			`  allow get: if partnerID == 'gold' && resource.data.fromPartner == true;`,
			`  allow update: if partnerID == 'gold' && itemID == 'via-partner';`,
			`}`,
			`match /orgs/{orgID}/partners/{partnerID}/order-items/{itemID} {`,
			`  allow get: if orgID == 'o1' && partnerID == 'gold' && resource.data.fromOrg == true;`,
			`}`,
			`match /order-items/{itemID} {`,
			`  allow get: if resource.data.fromTop == true;`,
			`}`,
		)

		cases := []struct {
			name   string
			action string
			path   string
			doc    map[string]any
			want   bool
		}{
			{"partner via leading rule", "get", "partners/gold/order-items/acme", map[string]any{"fromAny": true, "fromPartner": false}, true},
			{"partner via partner rule", "get", "partners/gold/order-items/acme", map[string]any{"fromAny": false, "fromPartner": true}, true},
			{"partner via both rules", "get", "partners/gold/order-items/acme", map[string]any{"fromAny": true, "fromPartner": true}, true},
			{"partner via neither rule", "get", "partners/gold/order-items/acme", map[string]any{"fromAny": false, "fromPartner": false}, false},
			{"other partner via leading rule", "get", "partners/silver/order-items/acme", map[string]any{"fromAny": true, "fromPartner": false}, true},
			{"other partner blocked by partnerID check", "get", "partners/silver/order-items/acme", map[string]any{"fromAny": false, "fromPartner": true}, false},
			{"3-level via leading rule", "get", "orgs/o1/partners/gold/order-items/acme", map[string]any{"fromAny": true, "fromOrg": false}, true},
			{"3-level via 6-segment org rule", "get", "orgs/o1/partners/gold/order-items/acme", map[string]any{"fromAny": false, "fromOrg": true}, true},
			{"3-level via neither rule", "get", "orgs/o1/partners/gold/order-items/acme", map[string]any{"fromAny": false, "fromOrg": false}, false},
			{"4-level via leading rule only", "get", "regions/eu/orgs/o1/partners/gold/order-items/acme", map[string]any{"fromAny": true}, true},
			{"4-level ignores org rule", "get", "regions/eu/orgs/o1/partners/gold/order-items/acme", map[string]any{"fromAny": false, "fromOrg": true}, false},
			{"top via leading rule", "get", "order-items/a", map[string]any{"fromAny": true, "fromTop": false}, true},
			{"top via top rule", "get", "order-items/a", map[string]any{"fromAny": false, "fromTop": true}, true},
			{"top via neither rule", "get", "order-items/a", map[string]any{"fromAny": false, "fromTop": false}, false},
			{"partner update via leading", "update", "partners/gold/order-items/via-any", map[string]any{}, true},
			{"partner update via partner", "update", "partners/gold/order-items/via-partner", map[string]any{}, true},
			{"partner update neither", "update", "partners/gold/order-items/nope", map[string]any{}, false},
			{"3-level update via leading", "update", "orgs/o1/partners/gold/order-items/via-any", map[string]any{}, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				op := Op{Path: tc.path, Old: tc.doc}
				var mask []string
				if tc.action == "update" {
					op.Next = tc.doc
					mask = []string{"v"}
				}
				allow, err := whereverEval(t, res, eng, guest, tc.action, op, mask)
				if err != nil {
					t.Fatalf("%s %s: %v", tc.action, tc.path, err)
				}
				if allow != tc.want {
					t.Errorf("%s %s: allow=%v, want %v", tc.action, tc.path, allow, tc.want)
				}
			})
		}
	})

	t.Run("leading wildcard and trailing catch-all", func(t *testing.T) {
		res, eng := whereverTranslate(t,
			`match /{document=**} { allow get: if request.auth.uid == 'root'; }`,
			`match /{path=**}/items/{item} { allow get: if resource.data.open == true; }`,
		)
		root := user("root", nil)
		for _, tc := range []struct {
			name string
			who  rules.Ref
			path string
			open bool
			want bool
		}{
			{"root reads closed deep item", root, "partners/gold/items/acme", false, true},
			{"guest reads open deep item", guest, "partners/gold/items/acme", true, true},
			{"guest cannot read closed deep item", guest, "partners/gold/items/acme", false, false},
			{"root reads other collection", root, "other/x", false, true},
			{"guest cannot read other collection", guest, "other/x", true, false},
		} {
			uid, _ := tc.who.Properties["uid"].(string)
			allow, err := whereverEval(t, res, eng, tc.who, "get", Op{Path: tc.path, Old: map[string]any{"open": tc.open}, UID: uid}, nil)
			if err != nil || allow != tc.want {
				t.Errorf("%s: allow=%v err=%v, want %v", tc.name, allow, err, tc.want)
			}
		}
	})
}

func TestWhereverRulePathAndNames(t *testing.T) {
	res, eng := whereverTranslate(t,
		`match /{path=**}/items/{item} {`,
		`  allow get: if path == '' && item == 'top-ok';`,
		`  allow get: if path == 'partners/gold' && item == 'two-ok';`,
		`  allow get: if path == 'orgs/o1/partners/gold' && item == 'three-ok';`,
		`  allow get: if path == 'items/a' && item == 'nested-ok';`,
		`  allow get: if path == 'partners/a-b.c' && item == 'odd_id';`,
		`  allow get: if path == 'partners/gold' && resource.id == 'by-res-id';`,
		`  allow list: if path == '' || path == 'partners/gold';`,
		`}`,
		`match /partners/{p}/items/{item} {`,
		`  allow get: if p == 'gold' && item == 'partner-ok';`,
		`}`,
		`match /{prefix=**}/auditLogs/{logID} {`,
		`  allow get: if prefix == 'teams/red' && logID == 'l1';`,
		`}`,
	)

	getCases := []struct {
		path string
		want bool
	}{
		{"items/top-ok", true},
		{"items/two-ok", false},
		{"partners/gold/items/two-ok", true},
		{"partners/gold/items/top-ok", false},
		{"partners/silver/items/two-ok", false},
		{"orgs/o1/partners/gold/items/three-ok", true},
		{"orgs/o2/partners/gold/items/three-ok", false},
		{"partners/gold/items/three-ok", false},
		{"items/a/items/nested-ok", true},
		{"items/b/items/nested-ok", false},
		{"partners/a-b.c/items/odd_id", true},
		{"partners/a-b.d/items/odd_id", false},
		{"partners/gold/items/by-res-id", true},
		{"partners/silver/items/by-res-id", false},
		{"partners/gold/items/partner-ok", true},
		{"partners/silver/items/partner-ok", false},
		{"teams/red/auditLogs/l1", true},
		{"teams/blue/auditLogs/l1", false},
	}
	for _, tc := range getCases {
		allow, err := whereverEval(t, res, eng, guest, "get", Op{Path: tc.path, Old: map[string]any{}}, nil)
		if err != nil {
			t.Fatalf("get %s: %v", tc.path, err)
		}
		if allow != tc.want {
			t.Errorf("get %s: allow=%v, want %v", tc.path, allow, tc.want)
		}
	}

	listCases := []struct {
		coll string
		want rules.PlanOutcome
	}{
		{"items", rules.PlanAllowAll},
		{"partners/gold/items", rules.PlanAllowAll},
		{"partners/silver/items", rules.PlanDenyAll},
		{"orgs/o1/partners/gold/items", rules.PlanDenyAll},
	}
	for _, tc := range listCases {
		plan, err := whereverPlanList(t, res, eng, guest, tc.coll, Op{})
		if err != nil {
			t.Fatalf("list %s: %v", tc.coll, err)
		}
		if plan.Outcome != tc.want {
			t.Errorf("list %s: outcome=%q, want %q", tc.coll, plan.Outcome, tc.want)
		}
	}
}

func TestWhereverRuleWritesAndList(t *testing.T) {
	res, eng := whereverTranslate(t,
		`match /{path=**}/items/{item} {`,
		`  allow get, list: if request.auth != null && resource.data.owner == request.auth.uid;`,
		`  allow create: if request.auth != null && request.resource.data.owner == request.auth.uid && item != 'blocked';`,
		`  allow update: if request.auth != null && resource.data.owner == request.auth.uid && request.resource.data.owner == resource.data.owner;`,
		`  allow delete: if request.auth != null && request.auth.uid == 'admin';`,
		`}`,
	)
	alice := user("alice", nil)
	bob := user("bob", nil)
	admin := user("admin", nil)

	colls := []string{"items", "partners/gold/items", "orgs/o1/partners/gold/items"}
	for _, coll := range colls {
		t.Run(coll, func(t *testing.T) {
			docPath := coll + "/doc1"
			// Create
			if ok, err := whereverEval(t, res, eng, alice, "create", Op{Path: docPath, Next: map[string]any{"owner": "alice"}, UID: "alice"}, nil); err != nil || !ok {
				t.Errorf("create by owner: ok=%v err=%v, want true", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, bob, "create", Op{Path: docPath, Next: map[string]any{"owner": "alice"}, UID: "bob"}, nil); err != nil || ok {
				t.Errorf("create for another owner: ok=%v err=%v, want false", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, alice, "create", Op{Path: coll + "/blocked", Next: map[string]any{"owner": "alice"}, UID: "alice"}, nil); err != nil || ok {
				t.Errorf("create blocked id: ok=%v err=%v, want false", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, guest, "create", Op{Path: docPath, Next: map[string]any{"owner": ""}}, nil); err != nil || ok {
				t.Errorf("create by guest: ok=%v err=%v, want false", ok, err)
			}

			// Get
			if ok, err := whereverEval(t, res, eng, alice, "get", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, UID: "alice"}, nil); err != nil || !ok {
				t.Errorf("get by owner: ok=%v err=%v, want true", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, bob, "get", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, UID: "bob"}, nil); err != nil || ok {
				t.Errorf("get by non-owner: ok=%v err=%v, want false", ok, err)
			}

			// Update
			if ok, err := whereverEval(t, res, eng, alice, "update", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, Next: map[string]any{"owner": "alice", "v": 2}, UID: "alice"}, []string{"v"}); err != nil || !ok {
				t.Errorf("update by owner: ok=%v err=%v, want true", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, alice, "update", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, Next: map[string]any{"owner": "bob"}, UID: "alice"}, []string{"owner"}); err != nil || ok {
				t.Errorf("update changing owner: ok=%v err=%v, want false", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, bob, "update", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, Next: map[string]any{"owner": "alice"}, UID: "bob"}, []string{"v"}); err != nil || ok {
				t.Errorf("update by non-owner: ok=%v err=%v, want false", ok, err)
			}

			// Delete
			if ok, err := whereverEval(t, res, eng, admin, "delete", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, UID: "admin"}, nil); err != nil || !ok {
				t.Errorf("delete by admin: ok=%v err=%v, want true", ok, err)
			}
			if ok, err := whereverEval(t, res, eng, alice, "delete", Op{Path: docPath, Old: map[string]any{"owner": "alice"}, UID: "alice"}, nil); err != nil || ok {
				t.Errorf("delete by non-admin: ok=%v err=%v, want false", ok, err)
			}

			// List plan
			plan, err := whereverPlanList(t, res, eng, alice, coll, Op{UID: "alice"})
			if err != nil {
				t.Fatalf("list by alice: %v", err)
			}
			if plan.Outcome != rules.PlanConditional || len(plan.Permits) != 1 || plan.Permits[0].Filter == nil {
				t.Errorf("list by alice: plan=%+v, want conditional filter", plan)
			}
			guestPlan, err := whereverPlanList(t, res, eng, guest, coll, Op{})
			if err != nil {
				t.Fatalf("list by guest: %v", err)
			}
			if guestPlan.Outcome != rules.PlanDenyAll {
				t.Errorf("list by guest: outcome=%q, want deny_all", guestPlan.Outcome)
			}
		})
	}

	// Verify read vs write separation at depth 2.
	rwRes, rwEng := whereverTranslate(t,
		`match /{path=**}/readonly/{id} { allow read; }`,
		`match /{path=**}/writeonly/{id} { allow write; }`,
	)
	if ok, err := whereverEval(t, rwRes, rwEng, guest, "get", Op{Path: "a/b/readonly/x", Old: map[string]any{}}, nil); err != nil || !ok {
		t.Errorf("readonly get: ok=%v err=%v, want true", ok, err)
	}
	if ok, err := whereverEval(t, rwRes, rwEng, guest, "create", Op{Path: "a/b/readonly/x", Next: map[string]any{}}, nil); err != nil || ok {
		t.Errorf("readonly create: ok=%v err=%v, want false", ok, err)
	}
	if ok, err := whereverEval(t, rwRes, rwEng, guest, "create", Op{Path: "a/b/writeonly/x", Next: map[string]any{}}, nil); err != nil || !ok {
		t.Errorf("writeonly create: ok=%v err=%v, want true", ok, err)
	}
	if ok, err := whereverEval(t, rwRes, rwEng, guest, "get", Op{Path: "a/b/writeonly/x", Old: map[string]any{}}, nil); err != nil || ok {
		t.Errorf("writeonly get: ok=%v err=%v, want false", ok, err)
	}
}

func TestWhereverRuleExistingBehaviorStays(t *testing.T) {
	res, eng := whereverTranslate(t,
		`match /users/{uid} {`,
		`  allow get: if request.auth.uid == uid;`,
		`  match /notes/{note} { allow get: if request.auth.uid == uid; }`,
		`}`,
		`match /public/{doc=**} { allow get; }`,
		`match /{path=**}/items/{item} { allow get; }`,
	)
	alice := user("alice", nil)
	bob := user("bob", nil)

	// Leading wildcard works at depth 2 (fails on base).
	if ok, err := whereverEval(t, res, eng, guest, "get", Op{Path: "partners/gold/items/acme", Old: map[string]any{}}, nil); err != nil || !ok {
		t.Fatalf("partners/gold/items/acme: ok=%v err=%v, want true", ok, err)
	}
	// Fixed-depth rules still apply only at their exact depth.
	if ok, err := whereverEval(t, res, eng, alice, "get", Op{Path: "users/alice", Old: map[string]any{}, UID: "alice"}, nil); err != nil || !ok {
		t.Errorf("users/alice by alice: ok=%v err=%v, want true", ok, err)
	}
	if ok, err := whereverEval(t, res, eng, bob, "get", Op{Path: "users/alice", Old: map[string]any{}, UID: "bob"}, nil); err != nil || ok {
		t.Errorf("users/alice by bob: ok=%v err=%v, want false", ok, err)
	}
	if ok, err := whereverEval(t, res, eng, alice, "get", Op{Path: "users/alice/notes/n1", Old: map[string]any{}, UID: "alice"}, nil); err != nil || !ok {
		t.Errorf("users/alice/notes/n1 by alice: ok=%v err=%v, want true", ok, err)
	}
	if ok, _ := whereverEval(t, res, eng, alice, "get", Op{Path: "orgs/o1/users/alice", Old: map[string]any{}, UID: "alice"}, nil); ok {
		t.Errorf("orgs/o1/users/alice: allowed, want refused")
	}
	// Trailing recursive wildcard still covers subtrees.
	for _, p := range []string{"public/a", "public/a/sub/b"} {
		if ok, err := whereverEval(t, res, eng, guest, "get", Op{Path: p, Old: map[string]any{}}, nil); err != nil || !ok {
			t.Errorf("%s: ok=%v err=%v, want true", p, ok, err)
		}
	}

	// Leading =** wildcard is still not a string for slicing or + joins (must stay untranslated and fail closed).
	badSrc := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		"    match /{path=**}/items/{item} { allow get: if path[0:2] == 'pa'; }\n" +
		"  }\n}\n"
	badRes, err := Translate(badSrc, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate badSrc: %v", err)
	}
	if len(badRes.Report.Issues) == 0 {
		t.Errorf("expected path[0:2] on =** wildcard to report an issue")
	}
}
