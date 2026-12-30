package firestore_test

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func extraEval(t *testing.T, rulesBody string, op firestore.Op, action string) bool {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + rulesBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if r := res.Report; r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("not fully translated:\n%s", r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatal(err)
	}
	subj := rules.Ref{Type: "Guest", ID: "anon", Properties: map[string]any{}}
	if op.UID != "" {
		tok := res.Manifest.ShapeToken(op.Token)
		if tok == nil {
			tok = map[string]any{}
		}
		subj = rules.Ref{Type: "User", ID: op.UID, Properties: map[string]any{"uid": op.UID, "token": tok}}
	}
	d, err := rules.New(rs).Evaluate(t.Context(), rules.Request{
		Subject: subj, Action: action, Resource: ref, Context: rctx,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d.Allow
}

func TestFindNamesAndNumbersTextFormsDoNotMatchInts(t *testing.T) {
	body := `
    match /n/{id} {
      allow get: if 7 in resource.data.p;
      allow update: if '7' in resource.data.p;
    }`
	if extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{"p": []any{"07"}}}, "get") {
		t.Fatal("text '07' matched number 7")
	}
	if extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{"p": []any{"7.0"}}}, "get") {
		t.Fatal("text '7.0' matched number 7")
	}
	if extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{"p": []any{7}}}, "update") {
		t.Fatal("number 7 matched text '7'")
	}
	if !extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{"p": []any{7.0}}}, "get") {
		t.Fatal("float 7.0 should equal int 7")
	}
}

func TestFindNamesAndNumbersNestedDocumentAndMapFields(t *testing.T) {
	body := `
    match /n/{id} {
      allow get: if 'orders:view' in resource.data.meta.perms || 7 in resource.data.meta.perms;
      allow update: if resource.data.meta.perms.hasAll(['orders:view', 7]);
    }`
	doc := map[string]any{"meta": map[string]any{"perms": []any{"orders:view", 7.0, true}}}
	if !extraEval(t, body, firestore.Op{Path: "n/1", Old: doc}, "get") {
		t.Fatal("nested mixed list missed name or number")
	}
	if !extraEval(t, body, firestore.Op{Path: "n/1", Old: doc}, "update") {
		t.Fatal("nested hasAll missed mixed values")
	}
	if extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{"meta": map[string]any{"perms": []any{"7"}}}}, "get") {
		t.Fatal("nested text '7' matched number 7")
	}
}

func TestFindNamesAndNumbersHasAllEmptyMissingClaimFailsClosed(t *testing.T) {
	body := `
    match /n/{id} {
      allow get: if request.auth.token.p.hasAll([]);
      allow update: if !request.auth.token.p.hasAll([]);
    }`
	missing := firestore.Op{Path: "n/1", Old: map[string]any{}, UID: "u", Token: map[string]any{}}
	if extraEval(t, body, missing, "get") {
		t.Fatal("hasAll([]) on a missing claim must fail closed")
	}
	if extraEval(t, body, missing, "update") {
		t.Fatal("!hasAll([]) on a missing claim must fail closed")
	}
	empty := firestore.Op{Path: "n/1", Old: map[string]any{}, UID: "u", Token: map[string]any{"p": []any{}}}
	if !extraEval(t, body, empty, "get") {
		t.Fatal("hasAll([]) on an empty list should be true")
	}
}

func TestFindNamesAndNumbersMapInChecksKeysNotValues(t *testing.T) {
	body := `
    match /n/{id} {
      allow get: if 'orders:view' in request.auth.token.roles;
    }`
	if extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{}, UID: "u", Token: map[string]any{"roles": map[string]any{"other": "orders:view"}}}, "get") {
		t.Fatal("map in matched a value, not a key")
	}
	if !extraEval(t, body, firestore.Op{Path: "n/1", Old: map[string]any{}, UID: "u", Token: map[string]any{"roles": map[string]any{"orders:view": false}}}, "get") {
		t.Fatal("map in missed a key whose value is false")
	}
}

func TestFindNamesAndNumbersMissingGetListRefuses(t *testing.T) {
	body := `
    match /n/{id} {
      allow list: if 7 in get(/databases/$(database)/documents/roles/r).data.p;
    }`
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	typ, ctx, err := res.Manifest.ListAs("n", firestore.Op{Read: func(string) (map[string]any, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := rules.New(rs).Plan(t.Context(), rules.PlanRequest{
		Subject: rules.Ref{Type: "Guest", ID: "anon", Properties: map[string]any{}},
		Action:  "list", ResourceType: typ, Context: ctx,
		Unknown: res.Manifest.UnknownLookups(typ, ctx), Fitted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Outcome == rules.PlanAllowAll {
		t.Fatal("list query with a missing get() list leaked allow-all")
	}
}
