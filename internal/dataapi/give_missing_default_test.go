package dataapi

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func giveMissingDefaultLoad(t *testing.T, body string) (*rules.RuleSet, *firestore.Manifest) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	if r := res.Report; r.Translated != r.Allows || len(r.Issues) != 0 {
		t.Fatalf("expected all allows translated (%d/%d):\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs, m
}

// TestGiveMissingDefaultAskFirestore checks imported rules with null defaults,
// empty-map defaults, list-of-names keys, and cross-document comparisons
// end-to-end through AskFirestoreRules (decideFirestore + ShapeToken + caseLoader).
func TestGiveMissingDefaultAskFirestore(t *testing.T) {
	t.Parallel()

	uid := fmt.Sprintf("u_%d", rand.IntN(90000)+10000)
	admin := fmt.Sprintf("adm_%d", rand.IntN(90000)+10000)
	tenant := fmt.Sprintf("t_%d", rand.IntN(90000)+10000)
	otherTenant := fmt.Sprintf("o_%d", rand.IntN(90000)+10000)
	dark := fmt.Sprintf("dark_%d", rand.IntN(90000)+10000)
	light := fmt.Sprintf("light_%d", rand.IntN(90000)+10000)
	freePlan := fmt.Sprintf("free_%d", rand.IntN(90000)+10000)
	proPlan := fmt.Sprintf("pro_%d", rand.IntN(90000)+10000)
	coll := fmt.Sprintf("items_%d", rand.IntN(90000)+10000)
	orgColl := fmt.Sprintf("orgs_%d", rand.IntN(90000)+10000)
	orgDoc := orgColl + "/main"

	body := fmt.Sprintf(`
    match /%s/{id} {
      allow get: if request.auth.token.get('tenantId', null) != null
                 && resource.data.get('options', {}).get('mode', '%s') == '%s';
      allow create: if request.auth.token.get('tenantId', null) == null
                    && request.resource.data.get(['profile', 'plan'], '%s') == '%s';
      allow update: if resource.data.get('org', null) == request.resource.data.get('org', null)
                    && get(/databases/$(database)/documents/%s/main).data.get(['profile', 'plan'], '%s') == '%s';
      allow delete: if request.auth.uid == '%s'
                    || get(/databases/$(database)/documents/%s/main).data.get('options', {}).get('mode', '%s') == '%s';
    }`,
		coll, light, dark,
		freePlan, freePlan,
		orgColl, freePlan, freePlan,
		admin, orgColl, light, dark,
	)

	rs, m := giveMissingDefaultLoad(t, body)
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	docPath := coll + "/d1"

	cases := []struct {
		name string
		c    FirestoreCase
		want bool
	}{
		{
			name: "get with tenant claim and matching dark mode",
			c: FirestoreCase{
				UID:       uid,
				Claims:    map[string]any{"tenantId": tenant},
				Documents: map[string]map[string]any{docPath: {"options": map[string]any{"mode": dark}}},
				Get:       docPath,
			},
			want: true,
		},
		{
			name: "get with numeric tenantId still non-null",
			c: FirestoreCase{
				UID:       uid,
				Claims:    map[string]any{"tenantId": int64(42)},
				Documents: map[string]map[string]any{docPath: {"options": map[string]any{"mode": dark}}},
				Get:       docPath,
			},
			want: true,
		},
		{
			name: "get denied when tenantId missing",
			c: FirestoreCase{
				UID:       uid,
				Claims:    nil,
				Documents: map[string]map[string]any{docPath: {"options": map[string]any{"mode": dark}}},
				Get:       docPath,
			},
			want: false,
		},
		{
			name: "get denied when options is non-map",
			c: FirestoreCase{
				UID:       uid,
				Claims:    map[string]any{"tenantId": tenant},
				Documents: map[string]map[string]any{docPath: {"options": dark}},
				Get:       docPath,
			},
			want: false,
		},
		{
			name: "create allowed with nil claims and non-map profile falling back to free",
			c: FirestoreCase{
				UID:       uid,
				Claims:    nil,
				Documents: map[string]map[string]any{},
				Writes:    []FirestoreWrite{{Op: "create", Path: docPath, Data: map[string]any{"profile": "not-a-map"}}},
			},
			want: true,
		},
		{
			name: "create denied for guest even though claim is absent",
			c: FirestoreCase{
				UID:       "",
				Documents: map[string]map[string]any{},
				Writes:    []FirestoreWrite{{Op: "create", Path: docPath, Data: map[string]any{}}},
			},
			want: false,
		},
		{
			name: "create denied when profile.plan is null (not default)",
			c: FirestoreCase{
				UID:       uid,
				Claims:    map[string]any{},
				Documents: map[string]map[string]any{},
				Writes:    []FirestoreWrite{{Op: "create", Path: docPath, Data: map[string]any{"profile": map[string]any{"plan": nil}}}},
			},
			want: false,
		},
		{
			name: "update allowed when both org missing and lookup doc has non-map profile",
			c: FirestoreCase{
				UID: uid,
				Documents: map[string]map[string]any{
					docPath: {"note": "v1"},
					orgDoc:  {"profile": 99},
				},
				Writes: []FirestoreWrite{{Op: "update", Path: docPath, Data: map[string]any{"note": "v2"}}},
			},
			want: true,
		},
		{
			name: "set overwrite allowed when old org missing and new org explicit null",
			c: FirestoreCase{
				UID: uid,
				Documents: map[string]map[string]any{
					docPath: {"note": "v1"},
					orgDoc:  {},
				},
				Writes: []FirestoreWrite{{Op: "set", Path: docPath, Data: map[string]any{"org": nil}}},
			},
			want: true,
		},
		{
			name: "update denied when org changes from missing to set",
			c: FirestoreCase{
				UID: uid,
				Documents: map[string]map[string]any{
					docPath: {"note": "v1"},
					orgDoc:  {},
				},
				Writes: []FirestoreWrite{{Op: "update", Path: docPath, Data: map[string]any{"org": otherTenant}}},
			},
			want: false,
		},
		{
			name: "update denied when lookup doc has pro plan",
			c: FirestoreCase{
				UID: uid,
				Documents: map[string]map[string]any{
					docPath: {"org": tenant},
					orgDoc:  {"profile": map[string]any{"plan": proPlan}},
				},
				Writes: []FirestoreWrite{{Op: "update", Path: docPath, Data: map[string]any{"org": tenant}}},
			},
			want: false,
		},
		{
			name: "update denied when lookup doc is missing",
			c: FirestoreCase{
				UID:       uid,
				Documents: map[string]map[string]any{docPath: {}},
				Writes:    []FirestoreWrite{{Op: "update", Path: docPath, Data: map[string]any{"note": "v2"}}},
			},
			want: false,
		},
		{
			name: "delete allowed for admin via || even when lookup options is non-map",
			c: FirestoreCase{
				UID: admin,
				Documents: map[string]map[string]any{
					docPath: {},
					orgDoc:  {"options": "not-a-map"},
				},
				Writes: []FirestoreWrite{{Op: "delete", Path: docPath}},
			},
			want: true,
		},
		{
			name: "delete denied for non-admin when lookup options is non-map",
			c: FirestoreCase{
				UID: uid,
				Documents: map[string]map[string]any{
					docPath: {},
					orgDoc:  {"options": "not-a-map"},
				},
				Writes: []FirestoreWrite{{Op: "delete", Path: docPath}},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.c.Check(); err != nil {
				t.Fatalf("invalid test case: %v", err)
			}
			got := AskFirestoreRules(t.Context(), rs, m, tc.c, now)
			if got != tc.want {
				t.Errorf("AskFirestoreRules = %v, want %v", got, tc.want)
			}
		})
	}
}
