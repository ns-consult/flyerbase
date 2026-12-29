package firestore

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestWhereverRuleBesideLookupToMatchedCollection checks that a leading-wildcard
// rule still decides documents at top level and deeper when a later rule looks up
// a document in that matched collection with get().
func TestWhereverRuleBesideLookupToMatchedCollection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookup    string
		allowPath string
		listColl  string
	}{
		{
			name:      "top-level lookup",
			lookup:    "get(/databases/$(database)/documents/items/$(order)).data.ok == true",
			allowPath: "items/i1",
			listColl:  "items",
		},
		{
			name:      "nested lookup",
			lookup:    "get(/databases/$(database)/documents/partners/gold/items/$(order)).data.ok == true",
			allowPath: "partners/gold/items/i1",
			listColl:  "partners/gold/items",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
				"    match /{path=**}/items/{item} {\n" +
				"      allow read: if resource.data.open == true;\n" +
				"    }\n" +
				"    match /orders/{order} {\n" +
				"      allow read: if " + tc.lookup + ";\n" +
				"    }\n" +
				"  }\n}\n"
			res, err := Translate(src, DefaultOptions())
			if err != nil {
				t.Fatalf("Translate: %v", err)
			}
			dir := t.TempDir()
			if err := res.WriteDir(dir); err != nil {
				t.Fatalf("WriteDir: %v", err)
			}
			rs, err := rules.LoadDir(dir)
			if err != nil {
				t.Fatalf("LoadDir: %v", err)
			}
			m, err := LoadManifest(dir)
			if err != nil {
				t.Fatalf("LoadManifest: %v", err)
			}
			res.Manifest = m
			eng := rules.New(rs)

			if ok, err := whereverEval(t, res, eng, guest, "get", Op{Path: tc.allowPath, Old: map[string]any{"open": true}}, nil); err != nil || !ok {
				t.Errorf("get %s (open=true): allow=%v err=%v, want true, nil", tc.allowPath, ok, err)
			}
			if ok, err := whereverEval(t, res, eng, guest, "get", Op{Path: tc.allowPath, Old: map[string]any{"open": false}}, nil); err != nil || ok {
				t.Errorf("get %s (open=false): allow=%v err=%v, want false, nil", tc.allowPath, ok, err)
			}
			plan, err := whereverPlanList(t, res, eng, guest, tc.listColl, Op{})
			if err != nil {
				t.Errorf("list %s: %v", tc.listColl, err)
			} else if plan.Outcome != rules.PlanConditional {
				t.Errorf("list %s: outcome=%q, want conditional", tc.listColl, plan.Outcome)
			}
		})
	}
}
