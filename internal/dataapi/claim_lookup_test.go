package dataapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func claimLookupDataRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func claimLookupImportData(t *testing.T, lines ...string) (*rules.RuleSet, *firestore.Manifest) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("import translated %d of %d allows, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rs, m
}

type claimLookupCountingLoader struct {
	inner caseLoader
	loads map[string]int
}

func (c *claimLookupCountingLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	if coll, ok := c.inner.collections[string(uid.Type)]; ok {
		c.loads[coll+"/"+string(uid.ID)]++
	}
	return c.inner.Load(ctx, uid)
}

// TestClaimLookupDataAPI exercises the Data API's Firestore rules enforcement
// (AskFirestoreRules, decideFirestore, planned list filters, self-lookup on
// create, delegated agents, and single-read deduplication) for claim, nested
// claim, nested document field, and map.get() path segments.
func TestClaimLookupDataAPI(t *testing.T) {
	u1 := claimLookupDataRand("u")
	tGood := claimLookupDataRand("ten")
	tDef := claimLookupDataRand("def")
	tMiss := claimLookupDataRand("miss")
	tNew := claimLookupDataRand("new")
	subPath := tGood + "/nested/doc"
	now := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)

	rs, m := claimLookupImportData(t,
		`match /tenants/{id} {`,
		`  allow create: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));`,
		`  allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));`,
		`}`,
		`match /items/{id} {`,
		`  allow read: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));`,
		`  allow create: if get(/databases/$(database)/documents/tenants/$(request.resource.data.meta.tenantId)).data.active == true;`,
		`  allow update: if get(/databases/$(database)/documents/tenants/$(resource.data.meta.tenantId)).data.active == true && exists(/databases/$(database)/documents/tenants/$(request.auth.token.job.id));`,
		`  allow delete: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));`,
		`}`,
		fmt.Sprintf(`match /fallback/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', '%s'))); allow delete: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', '%s'))); }`, tDef, tDef),
		fmt.Sprintf(`match /docfallback/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(resource.data.meta.get('tenantId', '%s'))); allow list: if !exists(/databases/$(database)/documents/tenants/$(resource.data.meta.get('tenantId', '%s'))); }`, tDef, tMiss),
		`match /multi/{id} {`,
		`  allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)) && resource.data.open == true;`,
		`  allow get: if get(/databases/$(database)/documents/tenants/$(request.auth.token.job.id)).data.active == true;`,
		`  allow get: if get(/databases/$(database)/documents/tenants/$(resource.data.meta.tenantId)).data.plan == 'pro';`,
		`  allow get: if get(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', 'none'))).data.tier == 2;`,
		`}`,
	)

	baseDocs := map[string]map[string]any{
		"tenants/" + tGood:   {"active": true, "plan": "pro", "tier": 1},
		"tenants/" + tDef:    {"active": true, "plan": "free", "tier": 1},
		"tenants/" + subPath: {"active": true, "plan": "pro", "tier": 2},
		"tenants/<nil>":      {"active": true, "plan": "pro", "tier": 2},
		"items/i1":           {"meta": map[string]any{"tenantId": tGood}},
		"fallback/f1":        {"v": 1},
		"docfallback/df1":    {"meta": map[string]any{}},
		"docfallback/df2":    {"meta": map[string]any{"tenantId": 42}},
		"docfallback/df3":    {"meta": "not-a-map"},
		"multi/m1":           {"open": false, "meta": map[string]any{"tenantId": tGood}},
	}

	ask := func(c FirestoreCase) bool {
		t.Helper()
		if err := c.Check(); err != nil {
			t.Fatalf("invalid case: %v", err)
		}
		return AskFirestoreRules(t.Context(), rs, m, c, now)
	}

	// 1. Get / delete with valid, missing, and invalid (number/null/empty/slash) claim.
	if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": tGood}, Documents: baseDocs, Get: "items/i1"}) {
		t.Error("items get with valid tenant claim denied, want allow")
	}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{}, Documents: baseDocs, Get: "items/i1"}) {
		t.Error("items get with missing tenant claim allowed, want deny")
	}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{}, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "items/i1"}}}) {
		t.Error("items delete (!exists) with missing tenant claim allowed, want deny")
	}
	if ask(FirestoreCase{UID: "", Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "items/i1"}}}) {
		t.Error("items delete (!exists) for guest allowed, want deny")
	}
	for _, bad := range []any{42, nil, "", subPath, "a/b"} {
		if ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": bad}, Documents: baseDocs, Get: "items/i1"}) {
			t.Errorf("items get with invalid claim %#v allowed, want deny", bad)
		}
		if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": bad}, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "items/i1"}}}) {
			t.Errorf("items delete (!exists) with invalid claim %#v denied, want allow", bad)
		}
	}

	// Spaces around another's name are part of the name, and a list is an error.
	for _, bad := range []any{" " + tGood + " ", ".", []any{tGood}} {
		if ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": bad}, Documents: baseDocs, Get: "items/i1"}) {
			t.Errorf("items get with claim %#v allowed, want deny", bad)
		}
	}
	if ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": []any{tGood}}, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "items/i1"}}}) {
		t.Error("items delete (!exists) with a list as the claim allowed, want deny")
	}

	// 2. Create & update using nested request.resource.data, nested resource.data, and nested claim.
	if !ask(FirestoreCase{
		UID: u1, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "create", Path: "items/i2", Data: map[string]any{"meta": map[string]any{"tenantId": tGood}}}},
	}) {
		t.Error("items create with active nested request.resource.data.meta.tenantId denied, want allow")
	}
	if ask(FirestoreCase{
		UID: u1, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "create", Path: "items/i2", Data: map[string]any{"meta": map[string]any{"tenantId": subPath}}}},
	}) {
		t.Error("items create with slash in nested doc field reached deeper doc, want deny")
	}
	if !ask(FirestoreCase{
		UID: u1, Claims: map[string]any{"job": map[string]any{"id": tGood}}, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "update", Path: "items/i1", Data: map[string]any{"note": "ok"}}},
	}) {
		t.Error("items update with active nested doc field and existing nested claim denied, want allow")
	}
	if ask(FirestoreCase{
		UID: u1, Claims: map[string]any{"job": map[string]any{"id": tMiss}}, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "update", Path: "items/i1", Data: map[string]any{"note": "ok"}}},
	}) {
		t.Error("items update with missing job doc allowed, want deny")
	}

	// 3. Self-lookup on create: !exists(/tenants/$(claim)) creating tenants/<claim> must allow.
	if !ask(FirestoreCase{
		UID: u1, Claims: map[string]any{"tenantId": tNew}, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "create", Path: "tenants/" + tNew, Data: map[string]any{"active": true}}},
	}) {
		t.Error("create tenant with !exists(self via claim) denied, want allow")
	}
	if ask(FirestoreCase{
		UID: u1, Claims: map[string]any{"tenantId": tGood}, Documents: baseDocs,
		Writes: []FirestoreWrite{{Op: "create", Path: "tenants/" + tNew, Data: map[string]any{"active": true}}},
	}) {
		t.Error("create tenant when claim names existing tenant allowed on !exists, want deny")
	}

	// 4. map.get() fallback on claims and nested document maps.
	if !ask(FirestoreCase{UID: u1, Claims: nil, Documents: baseDocs, Get: "fallback/f1"}) {
		t.Error("fallback get with nil claims denied, want allow via default")
	}
	if ask(FirestoreCase{UID: "", Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "fallback/f1"}}}) {
		t.Error("fallback delete (!exists) for guest allowed, want deny")
	}
	for _, bad := range []any{42, nil, "", subPath} {
		if ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": bad}, Documents: baseDocs, Get: "fallback/f1"}) {
			t.Errorf("fallback get with present invalid claim %#v allowed (fell back to default?), want deny", bad)
		}
		if !ask(FirestoreCase{UID: u1, Claims: map[string]any{"tenantId": bad}, Documents: baseDocs, Writes: []FirestoreWrite{{Op: "delete", Path: "fallback/f1"}}}) {
			t.Errorf("fallback delete (!exists) with present invalid claim %#v denied, want allow", bad)
		}
	}
	if !ask(FirestoreCase{UID: u1, Documents: baseDocs, Get: "docfallback/df1"}) {
		t.Error("docfallback get with empty meta map denied, want allow via default")
	}
	if ask(FirestoreCase{UID: u1, Documents: baseDocs, Get: "docfallback/df2"}) {
		t.Error("docfallback get with numeric meta.tenantId allowed (fell back to default?), want deny")
	}
	if ask(FirestoreCase{UID: u1, Documents: baseDocs, Get: "docfallback/df3"}) {
		t.Error("docfallback get with non-map meta allowed, want deny")
	}

	// 5. Delegated agent must NOT get the agent's own claims for token lookups.
	eng := rules.New(rs)
	cl := &claimLookupCountingLoader{inner: newCaseLoader(m, baseDocs), loads: map[string]int{}}
	eng.Loader = cl
	eng.Now = func() time.Time { return now }
	api := &API{Rules: eng, Firestore: m}
	ctx := context.WithValue(t.Context(), storedKey{}, baseDocs)

	agent := Principal{AuthType: event.AuthAgent, ID: "bot", OnBehalfOf: u1, Token: map[string]any{"tenantId": tGood}}
	if _, err := api.decideFirestore(ctx, agent, "get", "items/i1", baseDocs["items/i1"], nil, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent with own tenantId claim on items/i1: err = %v, want ErrDenied", err)
	}
	if _, err := api.decideFirestore(ctx, agent, "get", "fallback/f1", baseDocs["fallback/f1"], nil, nil); !errors.Is(err, ErrDenied) {
		t.Errorf("delegated agent on fallback/f1 (token.get): err = %v, want ErrDenied", err)
	}

	// 6. Read-once-per-request through decideFirestore across 4 rules asking for the same document.
	userSame := Principal{
		AuthType: event.AuthUser, ID: u1, UID: u1,
		Token: map[string]any{"tenantId": tGood, "job": map[string]any{"id": tGood}},
	}
	cl.loads = map[string]int{}
	if _, err := api.decideFirestore(ctx, userSame, "get", "multi/m1", baseDocs["multi/m1"], nil, nil); err != nil {
		t.Fatalf("decideFirestore multi/m1 (existing): %v", err)
	}
	if got := cl.loads["tenants/"+tGood]; got != 1 {
		t.Errorf("decideFirestore multi/m1 (existing): loaded tenants/%s %d times, want 1", tGood, got)
	}

	userMiss := Principal{
		AuthType: event.AuthUser, ID: u1, UID: u1,
		Token: map[string]any{"tenantId": tMiss, "job": map[string]any{"id": tMiss}},
	}
	docMiss := map[string]any{"open": false, "meta": map[string]any{"tenantId": tMiss}}
	cl.loads = map[string]int{}
	if _, err := api.decideFirestore(ctx, userMiss, "get", "multi/m1", docMiss, nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("decideFirestore multi/m1 (missing): err = %v, want ErrDenied", err)
	}
	if got := cl.loads["tenants/"+tMiss]; got != 1 {
		t.Errorf("decideFirestore multi/m1 (missing): loaded tenants/%s %d times, want 1", tMiss, got)
	}

	// 7. Data API list planning with shaped token and unknown lookups.
	planColl := func(p Principal, coll string) (rulesFilter, error) {
		op := firestore.Op{UID: fsUID(p), Token: fsToken(p), Read: func(path string) (map[string]any, error) { return baseDocs[path], nil }}
		req, err := api.Firestore.PlanQuery(coll, op)
		if err != nil {
			return rulesFilter{}, err
		}
		req.Subject = api.withShapedToken(p).Ref()
		req.Parents = []rules.Ref{{Type: "Collection", ID: coll}}
		return planned(t.Context(), eng, req, coll)
	}
	if _, err := planColl(Principal{AuthType: event.AuthUser, ID: u1, UID: u1, Token: map[string]any{"tenantId": tGood}}, "items"); err != nil {
		t.Errorf("plan items with existing tenant claim: %v, want allow", err)
	}
	if _, err := planColl(Principal{AuthType: event.AuthUser, ID: u1, UID: u1, Token: map[string]any{"tenantId": 42}}, "items"); !errors.Is(err, ErrDenied) {
		t.Errorf("plan items with numeric tenant claim: %v, want ErrDenied", err)
	}
	if _, err := planColl(Principal{AuthType: event.AuthUser, ID: u1, UID: u1}, "docfallback"); !errors.Is(err, ErrDenied) {
		t.Errorf("plan docfallback (!exists(resource.data.meta.get(...))): %v, want ErrDenied", err)
	}
}
