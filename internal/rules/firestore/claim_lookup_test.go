package firestore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type claimLookupEnv struct {
	t      *testing.T
	res    *firestore.Result
	rs     *rules.RuleSet
	m      *firestore.Manifest
	docs   map[string]map[string]any
	loader *claimLookupLoader
	eng    *rules.Engine
	src    string
}

type claimLookupLoader struct {
	collections map[string]string
	docs        map[string]map[string]any
	loads       map[string]int
}

func (l *claimLookupLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	path := coll + "/" + string(uid.ID)
	l.loads[path]++
	doc, ok := l.docs[path]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{
		Attrs:   doc,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

func claimLookupRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func newClaimLookupEnv(t *testing.T, allowIssues bool, lines ...string) *claimLookupEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if !allowIssues {
		if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
			t.Fatalf("import translated %d of %d allows, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
		}
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	colls := map[string]string{}
	for _, ti := range m.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	docs := map[string]map[string]any{}
	loader := &claimLookupLoader{collections: colls, docs: docs, loads: map[string]int{}}
	eng := rules.New(rs)
	eng.Loader = loader
	return &claimLookupEnv{t: t, res: res, rs: rs, m: m, docs: docs, loader: loader, eng: eng, src: src}
}

func (e *claimLookupEnv) userRef(uid string, token map[string]any) rules.Ref {
	if uid == "" {
		return rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
	}
	tok := token
	if tok == nil {
		tok = map[string]any{}
	}
	shaped := e.m.ShapeToken(tok)
	return rules.Ref{
		Type: "User",
		ID:   uid,
		Properties: map[string]any{
			"uid":           uid,
			"roles":         []any{},
			"emailVerified": true,
			"token":         shaped,
		},
	}
}

func (e *claimLookupEnv) evalDetailed(action, uid string, token map[string]any, path string, old, next map[string]any) (allow bool, loaderLoads, opReads map[string]int) {
	e.t.Helper()
	e.loader.loads = map[string]int{}
	opReads = map[string]int{}
	op := firestore.Op{
		Path:  path,
		Old:   old,
		Next:  next,
		UID:   uid,
		Token: token,
		Read: func(p string) (map[string]any, error) {
			opReads[p]++
			return e.docs[p], nil
		},
	}
	ref, rctx, err := e.m.Request(op)
	if err != nil {
		e.t.Fatalf("Manifest.Request(%s): %v", path, err)
	}
	d, err := e.eng.Evaluate(context.Background(), rules.Request{
		Subject:  e.userRef(uid, token),
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if err != nil {
		e.t.Fatalf("Engine.Evaluate(%s %s): %v", action, path, err)
	}
	return d.Allow, e.loader.loads, opReads
}

func (e *claimLookupEnv) eval(action, uid string, token map[string]any, path string, old, next map[string]any) (bool, map[string]int) {
	e.t.Helper()
	allow, loads, opReads := e.evalDetailed(action, uid, token, path, old, next)
	total := map[string]int{}
	for k, v := range loads {
		total[k] += v
	}
	for k, v := range opReads {
		total[k] += v
	}
	return allow, total
}

func (e *claimLookupEnv) plan(coll, uid string, token map[string]any, withUnknown bool) (rules.Plan, map[string]int) {
	e.t.Helper()
	e.loader.loads = map[string]int{}
	opReads := map[string]int{}
	op := firestore.Op{
		UID:   uid,
		Token: token,
		Read: func(p string) (map[string]any, error) {
			opReads[p]++
			return e.docs[p], nil
		},
	}
	req, err := e.m.PlanQuery(coll, op)
	if err != nil {
		e.t.Fatalf("Manifest.PlanQuery(%s): %v", coll, err)
	}
	if !withUnknown {
		req.Unknown = nil
	}
	top := strings.SplitN(coll, "/", 2)[0]
	req.Subject = e.userRef(uid, token)
	req.Parents = []rules.Ref{{Type: "Collection", ID: top}}
	p, err := e.eng.Plan(context.Background(), req)
	if err != nil {
		e.t.Fatalf("Engine.Plan(%s): %v", coll, err)
	}
	total := map[string]int{}
	for k, v := range e.loader.loads {
		total[k] += v
	}
	for k, v := range opReads {
		total[k] += v
	}
	return p, total
}

// TestClaimLookupClaimsAndNestedClaims checks that get() and exists() paths
// accept top-level and nested claims (dot and bracket syntax including
// hyphenated claim names, helper functions, let bindings, multi-segment paths,
// and matched or unmatched target collections), keep distinct claims separate,
// and work across get, create, update, delete, and list.
func TestClaimLookupClaimsAndNestedClaims(t *testing.T) {
	u1 := claimLookupRand("u")
	u2 := claimLookupRand("u")
	admin := claimLookupRand("adm")
	tenColl := claimLookupRand("cust")
	tenKey := claimLookupRand("cid")
	tGood := claimLookupRand("ten")
	tInactive := claimLookupRand("ten")
	tMissing := claimLookupRand("ten")
	tOther := claimLookupRand("ten")
	jGood := claimLookupRand("job")
	jMissing := claimLookupRand("job")
	teamGood := claimLookupRand("tm")
	teamMissing := claimLookupRand("tm")
	orgGood := claimLookupRand("org")
	roleID := claimLookupRand("role")

	env := newClaimLookupEnv(t, false,
		fmt.Sprintf(`function hasTenant(tid) { return exists(/databases/$(database)/documents/%s/$(tid)); }`, tenColl),
		`function tenantViaLet() { let j = request.auth.token.job2; return get(/databases/$(database)/documents/jobs/$(j.id2)); }`,
		fmt.Sprintf(`match /%s/{tid} { allow get: if request.auth.uid == tid; }`, tenColl),
		`match /top/{id} {`,
		fmt.Sprintf(`  allow read: if exists(/databases/$(database)/documents/%s/$(request.auth.token.%s));`, tenColl, tenKey),
		fmt.Sprintf(`  allow create: if get(/databases/$(database)/documents/%s/$(request.auth.token.%s)).data.active == true && request.auth.uid in get(/databases/$(database)/documents/%s/$(request.auth.token.%s)).data.members;`, tenColl, tenKey, tenColl, tenKey),
		fmt.Sprintf(`  allow update: if get(/databases/$(database)/documents/%s/$(request.auth.token['tenant-id'])).data.info.tier >= 2;`, tenColl),
		fmt.Sprintf(`  allow delete: if !(get(/databases/$(database)/documents/%s/$(request.auth.token.%s)).data.locked == true);`, tenColl, tenKey),
		`}`,
		fmt.Sprintf(`match /negtop/{id} { allow read: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.%s)); }`, tenColl, tenKey),
		fmt.Sprintf(`match /dblneg/{id} { allow get: if !!exists(/databases/$(database)/documents/%s/$(request.auth.token.%s)); }`, tenColl, tenKey),
		fmt.Sprintf(`match /getnull/{id} { allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.%s)) == null; }`, tenColl, tenKey),
		fmt.Sprintf(`match /getnonnull/{id} { allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.%s)) != null; }`, tenColl, tenKey),
		fmt.Sprintf(`match /getne/{id} { allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.%s)).data.plan != 'banned'; }`, tenColl, tenKey),
		`match /nested2/{id} {`,
		`  allow read: if exists(/databases/$(database)/documents/jobs/$(request.auth.token.job2.id2));`,
		`  allow update: if tenantViaLet().data.level >= 2;`,
		`}`,
		`match /nested2neg/{id} { allow get: if !exists(/databases/$(database)/documents/jobs/$(request.auth.token['job2']['id2'])); }`,
		`match /nested3/{id} { allow get: if get(/databases/$(database)/documents/teams/$(request.auth.token.org9.team.id)).data.open == true; }`,
		`match /multi/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.%s)/members/$(request.auth.uid));`, tenColl, tenKey),
		`  allow create: if exists(/databases/$(database)/documents/orgs/$(request.auth.token.org9.id)/roles/$(id));`,
		`  allow update: if exists(/databases/$(database)/documents/orgs/$(request.auth.token.org9.id)/roles/$(request.auth.token.roleId));`,
		`}`,
		fmt.Sprintf(`match /fnpass/{id} { allow get: if hasTenant(request.auth.token.%s); }`, tenKey),
		`match /distinct/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.first)) && exists(/databases/$(database)/documents/%s/$(request.auth.token.second));`, tenColl, tenColl),
		`  allow update: if exists(/databases/$(database)/documents/jobs/$(request.auth.token.job2.a)) && !exists(/databases/$(database)/documents/jobs/$(request.auth.token.job2.b));`,
		`}`,
		fmt.Sprintf(`match /oradmin/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.%s)) || request.auth.uid == '%s'; }`, tenColl, tenKey, admin),
		fmt.Sprintf(`match /mixeduse/{id} { allow get: if request.auth.token.%s == '%s' && get(/databases/$(database)/documents/%s/$(request.auth.token.%s)).data.active == true; }`, tenKey, tGood, tenColl, tenKey),
	)

	// EntitiesFlag must include the looked-up collections so flyerbase-rules loads them.
	ef := env.m.EntitiesFlag()
	for _, want := range []string{"=" + tenColl, "=jobs", "=teams", "=orgs"} {
		if !strings.Contains(ef, want) {
			t.Errorf("EntitiesFlag() = %q, missing %q", ef, want)
		}
	}

	env.docs[tenColl+"/"+tGood] = map[string]any{
		"active": true, "plan": "pro", "locked": false,
		"members": []any{u1}, "info": map[string]any{"tier": 3},
	}
	env.docs[tenColl+"/"+tInactive] = map[string]any{
		"active": false, "plan": "banned", "locked": true,
		"members": []any{u1}, "info": map[string]any{"tier": 1},
	}
	env.docs[tenColl+"/"+tOther] = map[string]any{"active": true, "plan": "pro"}
	env.docs[tenColl+"/"+tGood+"/members/"+u1] = map[string]any{"ok": true}
	env.docs["jobs/"+jGood] = map[string]any{"level": 3}
	env.docs["teams/"+teamGood] = map[string]any{"open": true}
	env.docs["orgs/"+orgGood+"/roles/"+roleID] = map[string]any{"ok": true}

	doc := map[string]any{"v": 1}
	next := map[string]any{"v": 2}

	// Top-level claim across get, create, update, delete.
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "top/d1", doc, nil); !ok {
		t.Error("top get with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "top/d1", doc, nil); ok {
		t.Error("top get with missing tenant allowed, want deny")
	}
	if ok, _ := env.eval("create", u1, map[string]any{tenKey: tGood}, "top/d2", nil, next); !ok {
		t.Error("top create with active tenant and member uid denied, want allow")
	}
	if ok, _ := env.eval("create", u2, map[string]any{tenKey: tGood}, "top/d2", nil, next); ok {
		t.Error("top create with non-member uid allowed, want deny")
	}
	if ok, _ := env.eval("create", u1, map[string]any{tenKey: tInactive}, "top/d2", nil, next); ok {
		t.Error("top create with inactive tenant allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"tenant-id": tGood}, "top/d1", doc, next); !ok {
		t.Error("top update (bracket hyphenated key + nested lookup field) denied, want allow")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"tenant-id": tInactive}, "top/d1", doc, next); ok {
		t.Error("top update with tier 1 tenant allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{tenKey: tGood}, "top/d1", doc, nil); !ok {
		t.Error("top delete with unlocked tenant denied, want allow")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{tenKey: tInactive}, "top/d1", doc, nil); ok {
		t.Error("top delete with locked tenant allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{tenKey: tMissing}, "top/d1", doc, nil); ok {
		t.Error("top delete with missing tenant allowed on !(get().data.locked == true), want deny")
	}

	// !exists, !!exists, get() == null, get() != null, get().data.plan != 'banned'.
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "negtop/d1", doc, nil); ok {
		t.Error("negtop with existing tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "negtop/d1", doc, nil); !ok {
		t.Error("negtop with missing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "dblneg/d1", doc, nil); !ok {
		t.Error("dblneg with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "dblneg/d1", doc, nil); ok {
		t.Error("dblneg with missing tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "getnull/d1", doc, nil); !ok {
		t.Error("get() == null with missing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "getnull/d1", doc, nil); ok {
		t.Error("get() == null with existing tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "getnonnull/d1", doc, nil); !ok {
		t.Error("get() != null with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "getnonnull/d1", doc, nil); ok {
		t.Error("get() != null with missing tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "getne/d1", doc, nil); !ok {
		t.Error("getne with pro tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tInactive}, "getne/d1", doc, nil); ok {
		t.Error("getne with banned tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "getne/d1", doc, nil); ok {
		t.Error("getne with missing tenant allowed, want deny")
	}

	// Nested claims (2 and 3 levels), bracket syntax, helper functions & let.
	if ok, _ := env.eval("get", u1, map[string]any{"job2": map[string]any{"id2": jGood}}, "nested2/d1", doc, nil); !ok {
		t.Error("nested2 get with existing job denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"job2": map[string]any{"id2": jMissing}}, "nested2/d1", doc, nil); ok {
		t.Error("nested2 get with missing job allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"job2": map[string]any{"id2": jGood}}, "nested2/d1", doc, next); !ok {
		t.Error("nested2 update via let denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"job2": map[string]any{"id2": jMissing}}, "nested2neg/d1", doc, nil); !ok {
		t.Error("nested2neg with missing job denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"job2": map[string]any{"id2": jGood}}, "nested2neg/d1", doc, nil); ok {
		t.Error("nested2neg with existing job allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"org9": map[string]any{"team": map[string]any{"id": teamGood}}}, "nested3/d1", doc, nil); !ok {
		t.Error("nested3 get with existing team denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"org9": map[string]any{"team": map[string]any{"id": teamMissing}}}, "nested3/d1", doc, nil); ok {
		t.Error("nested3 get with missing team allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "fnpass/d1", doc, nil); !ok {
		t.Error("fnpass with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tMissing}, "fnpass/d1", doc, nil); ok {
		t.Error("fnpass with missing tenant allowed, want deny")
	}

	// Multi-segment paths combining claim with uid, path wildcard, or another claim.
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "multi/d1", doc, nil); !ok {
		t.Error("multi get for member denied, want allow")
	}
	if ok, _ := env.eval("get", u2, map[string]any{tenKey: tGood}, "multi/d1", doc, nil); ok {
		t.Error("multi get for non-member allowed, want deny")
	}
	if ok, _ := env.eval("create", u1, map[string]any{"org9": map[string]any{"id": orgGood}}, "multi/"+roleID, nil, next); !ok {
		t.Error("multi create with nested claim and wildcard denied, want allow")
	}
	if ok, _ := env.eval("create", u1, map[string]any{"org9": map[string]any{"id": orgGood}}, "multi/no-role", nil, next); ok {
		t.Error("multi create with missing role doc allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"org9": map[string]any{"id": orgGood}, "roleId": roleID}, "multi/d1", doc, next); !ok {
		t.Error("multi update with two claims in one path denied, want allow")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"org9": map[string]any{"id": orgGood}, "roleId": "nope"}, "multi/d1", doc, next); ok {
		t.Error("multi update with wrong second claim allowed, want deny")
	}

	// Distinct claims in the same rule must not collide.
	if ok, _ := env.eval("get", u1, map[string]any{"first": tGood, "second": tOther}, "distinct/d1", doc, nil); !ok {
		t.Error("distinct claims (both exist) denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"first": tGood, "second": tMissing}, "distinct/d1", doc, nil); ok {
		t.Error("distinct claims (second missing doc) allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"first": tMissing, "second": tGood}, "distinct/d1", doc, nil); ok {
		t.Error("distinct claims (first missing doc) allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"job2": map[string]any{"a": jGood, "b": jMissing}}, "distinct/d1", doc, next); !ok {
		t.Error("distinct nested claims (a exists, b missing) denied, want allow")
	}
	if ok, _ := env.eval("update", u1, map[string]any{"job2": map[string]any{"a": jGood, "b": jGood}}, "distinct/d1", doc, next); ok {
		t.Error("distinct nested claims (both exist) allowed, want deny")
	}

	// Sibling in || and combined direct comparison + lookup on same claim.
	if ok, _ := env.eval("get", admin, map[string]any{}, "oradmin/d1", doc, nil); !ok {
		t.Error("oradmin with missing claim for admin denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "oradmin/d1", doc, nil); ok {
		t.Error("oradmin with missing claim for non-admin allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tGood}, "mixeduse/d1", doc, nil); !ok {
		t.Error("mixeduse with matching active tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{tenKey: tOther}, "mixeduse/d1", doc, nil); ok {
		t.Error("mixeduse with non-matching tenant allowed, want deny")
	}

	// List planning with top-level and nested claims.
	if p, _ := env.plan("top", u1, map[string]any{tenKey: tGood}, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan top with existing tenant = %s, want allow", p.Outcome)
	}
	if p, _ := env.plan("top", u1, map[string]any{tenKey: tMissing}, true); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan top with missing tenant = %s, want deny", p.Outcome)
	}
	if p, _ := env.plan("negtop", u1, map[string]any{tenKey: tMissing}, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan negtop with missing tenant = %s, want allow", p.Outcome)
	}
	if p, _ := env.plan("negtop", u1, map[string]any{tenKey: tGood}, true); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan negtop with existing tenant = %s, want deny", p.Outcome)
	}
	if p, _ := env.plan("nested2", u1, map[string]any{"job2": map[string]any{"id2": jGood}}, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan nested2 with existing job = %s, want allow", p.Outcome)
	}
	if p, _ := env.plan("nested2", u1, map[string]any{}, true); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan nested2 with missing claim = %s, want deny", p.Outcome)
	}
}

// TestClaimLookupNestedDocFields checks nested map fields of resource.data and
// request.resource.data in get() and exists() paths, including helper functions,
// distinct nested fields, missing resource / request.resource, counts/trim on
// looked-up documents, and safe UnknownLookups for list plans.
func TestClaimLookupNestedDocFields(t *testing.T) {
	u1 := claimLookupRand("u")
	tenColl := claimLookupRand("acct")
	tA := claimLookupRand("ten")
	tB := claimLookupRand("ten")
	tMiss := claimLookupRand("ten")
	orgA := claimLookupRand("org")
	itemA := claimLookupRand("itm")

	env := newClaimLookupEnv(t, false,
		fmt.Sprintf(`function docHasTenant(d) { return exists(/databases/$(database)/documents/%s/$(d.meta2.tenantId)); }`, tenColl),
		`match /res2/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(resource.data.meta2.tenantId));`, tenColl),
		fmt.Sprintf(`  allow update: if get(/databases/$(database)/documents/%s/$(resource.data['meta2']['tenant-id'])).data.active == true;`, tenColl),
		fmt.Sprintf(`  allow list: if !exists(/databases/$(database)/documents/%s/$(resource.data.meta2.tenantId));`, tenColl),
		`}`,
		fmt.Sprintf(`match /res2neg/{id} { allow get, create: if !exists(/databases/$(database)/documents/%s/$(resource.data.meta2.tenantId)); }`, tenColl),
		fmt.Sprintf(`match /res3/{id} { allow get: if get(/databases/$(database)/documents/%s/$(resource.data.a.b.c)).data.tier >= 2; }`, tenColl),
		`match /req2/{id} {`,
		fmt.Sprintf(`  allow create, update: if exists(/databases/$(database)/documents/%s/$(request.resource.data.meta2.tenantId));`, tenColl),
		fmt.Sprintf(`  allow get, delete: if !exists(/databases/$(database)/documents/%s/$(request.resource.data.meta2.tenantId));`, tenColl),
		`}`,
		fmt.Sprintf(`match /req3/{id} { allow create: if get(/databases/$(database)/documents/%s/$(request.resource.data.a.b.c)).data.active == true; }`, tenColl),
		`match /both/{id} {`,
		fmt.Sprintf(`  allow update: if exists(/databases/$(database)/documents/%s/$(resource.data.meta2.tenantId)) && exists(/databases/$(database)/documents/%s/$(request.resource.data.meta2.tenantId));`, tenColl, tenColl),
		`}`,
		`match /distinct/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(resource.data.meta2.first)) && !exists(/databases/$(database)/documents/%s/$(resource.data.meta2.second));`, tenColl, tenColl),
		`}`,
		`match /combo/{id} {`,
		`  allow get: if exists(/databases/$(database)/documents/orgs/$(request.auth.token.org.id)/items/$(resource.data.meta2.itemId));`,
		`}`,
		`match /fn/{id} { allow get: if docHasTenant(resource.data); allow create: if docHasTenant(request.resource.data); }`,
		`match /counted/{id} {`,
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(resource.data.meta2.tenantId)).data.tags.toSet().size() == 2 && get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.name.trim() == 'acme';`, tenColl, tenColl),
		`}`,
	)

	env.docs[tenColl+"/"+tA] = map[string]any{"active": true, "tier": 3, "tags": []any{"x", "y", "x"}, "name": " acme "}
	env.docs[tenColl+"/"+tB] = map[string]any{"active": false, "tier": 1, "tags": []any{"x"}, "name": "other"}
	env.docs["orgs/"+orgA+"/items/"+itemA] = map[string]any{"ok": true}

	// 2-level resource.data nested field.
	if ok, _ := env.eval("get", u1, nil, "res2/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, nil); !ok {
		t.Error("res2 get with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, nil, "res2/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, nil); ok {
		t.Error("res2 get with missing tenant allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, nil, "res2/d1", map[string]any{"meta2": map[string]any{"tenant-id": tA}}, map[string]any{"v": 2}); !ok {
		t.Error("res2 update (bracket hyphenated key) with active tenant denied, want allow")
	}
	if ok, _ := env.eval("update", u1, nil, "res2/d1", map[string]any{"meta2": map[string]any{"tenant-id": tB}}, map[string]any{"v": 2}); ok {
		t.Error("res2 update with inactive tenant allowed, want deny")
	}

	// Missing resource (create or missing get) must say no even with !exists.
	if ok, _ := env.eval("get", u1, nil, "res2neg/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, nil); !ok {
		t.Error("res2neg existing doc with missing tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, nil, "res2neg/d1", nil, nil); ok {
		t.Error("res2neg missing resource allowed, want deny")
	}
	if ok, _ := env.eval("create", u1, nil, "res2neg/d1", nil, map[string]any{"meta2": map[string]any{"tenantId": tMiss}}); ok {
		t.Error("res2neg create (resource is null) allowed, want deny")
	}

	// 3-level resource.data nested field.
	if ok, _ := env.eval("get", u1, nil, "res3/d1", map[string]any{"a": map[string]any{"b": map[string]any{"c": tA}}}, nil); !ok {
		t.Error("res3 get with tier 3 denied, want allow")
	}
	if ok, _ := env.eval("get", u1, nil, "res3/d1", map[string]any{"a": map[string]any{"b": map[string]any{"c": tB}}}, nil); ok {
		t.Error("res3 get with tier 1 allowed, want deny")
	}

	// request.resource.data nested fields (2 and 3 levels); absent on get/delete.
	if ok, _ := env.eval("create", u1, nil, "req2/d1", nil, map[string]any{"meta2": map[string]any{"tenantId": tA}}); !ok {
		t.Error("req2 create with existing tenant denied, want allow")
	}
	if ok, _ := env.eval("create", u1, nil, "req2/d1", nil, map[string]any{"meta2": map[string]any{"tenantId": tMiss}}); ok {
		t.Error("req2 create with missing tenant allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, nil, "req2/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, map[string]any{"meta2": map[string]any{"tenantId": tA}}); !ok {
		t.Error("req2 update with existing next tenant denied, want allow")
	}
	if ok, _ := env.eval("get", u1, nil, "req2/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, nil); ok {
		t.Error("req2 get (no request.resource) allowed on !exists, want deny")
	}
	if ok, _ := env.eval("delete", u1, nil, "req2/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, nil); ok {
		t.Error("req2 delete (no request.resource) allowed on !exists, want deny")
	}
	if ok, _ := env.eval("create", u1, nil, "req3/d1", nil, map[string]any{"a": map[string]any{"b": map[string]any{"c": tA}}}); !ok {
		t.Error("req3 create with active tenant denied, want allow")
	}

	// Update distinguishing old vs next nested field.
	if ok, _ := env.eval("update", u1, nil, "both/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, map[string]any{"meta2": map[string]any{"tenantId": tB}}); !ok {
		t.Error("both update (both old and next exist) denied, want allow")
	}
	if ok, _ := env.eval("update", u1, nil, "both/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, map[string]any{"meta2": map[string]any{"tenantId": tMiss}}); ok {
		t.Error("both update (next missing doc) allowed, want deny")
	}
	if ok, _ := env.eval("update", u1, nil, "both/d1", map[string]any{"meta2": map[string]any{"tenantId": tMiss}}, map[string]any{"meta2": map[string]any{"tenantId": tA}}); ok {
		t.Error("both update (old missing doc) allowed, want deny")
	}

	// Distinct nested fields under the same parent map must not collide.
	if ok, _ := env.eval("get", u1, nil, "distinct/d1", map[string]any{"meta2": map[string]any{"first": tA, "second": tMiss}}, nil); !ok {
		t.Error("distinct nested fields (first exists, second missing) denied, want allow")
	}
	if ok, _ := env.eval("get", u1, nil, "distinct/d1", map[string]any{"meta2": map[string]any{"first": tA, "second": tB}}, nil); ok {
		t.Error("distinct nested fields (both exist) allowed, want deny")
	}

	// Combined nested claim + nested doc field in one path.
	if ok, _ := env.eval("get", u1, map[string]any{"org": map[string]any{"id": orgA}}, "combo/d1", map[string]any{"meta2": map[string]any{"itemId": itemA}}, nil); !ok {
		t.Error("combo get with matching nested claim and doc field denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"org": map[string]any{"id": orgA}}, "combo/d1", map[string]any{"meta2": map[string]any{"itemId": "nope"}}, nil); ok {
		t.Error("combo get with wrong itemId allowed, want deny")
	}

	// Helper function accepting resource.data or request.resource.data.
	if ok, _ := env.eval("get", u1, nil, "fn/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, nil); !ok {
		t.Error("fn get denied, want allow")
	}
	if ok, _ := env.eval("create", u1, nil, "fn/d2", nil, map[string]any{"meta2": map[string]any{"tenantId": tA}}); !ok {
		t.Error("fn create denied, want allow")
	}

	// toSet().size() and trim() on documents looked up via claim and nested doc field.
	if ok, _ := env.eval("get", u1, map[string]any{"tenantId": tA}, "counted/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, nil); !ok {
		t.Error("counted get with matching tags distinct size and trimmed name denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"tenantId": tB}, "counted/d1", map[string]any{"meta2": map[string]any{"tenantId": tA}}, nil); ok {
		t.Error("counted get with wrong trimmed name allowed, want deny")
	}

	// List plan with nested resource.data field must mark lookup unknown and never allow all.
	req, err := env.m.PlanQuery("res2", firestore.Op{UID: u1})
	if err != nil {
		t.Fatalf("PlanQuery(res2): %v", err)
	}
	if len(req.Unknown) == 0 {
		t.Errorf("PlanQuery(res2) has nothing unknown, want the lookup marked unknown")
	}
	if p, _ := env.plan("res2", u1, nil, true); p.Outcome == rules.PlanAllowAll {
		t.Errorf("plan res2 with !exists(resource.data.meta2.tenantId) returned allow_all, must not widen counts")
	}
}

// TestClaimLookupMapGetDefault checks map.get('key', 'default') on claims and
// document maps (top-level and 2/3-level nested) inside get() and exists()
// paths: fallback when key is missing, no fallback when key is present with an
// invalid value (even when stringified or default docs exist), error when
// parent is missing or not a map, empty/slash defaults, and distinct defaults.
func TestClaimLookupMapGetDefault(t *testing.T) {
	u1 := claimLookupRand("u")
	tenColl := claimLookupRand("ten")
	tReal := claimLookupRand("real")
	tDef1 := claimLookupRand("def")
	tDef2 := claimLookupRand("def")
	tMiss := claimLookupRand("miss")

	env := newClaimLookupEnv(t, false,
		fmt.Sprintf(`match /cget/{id} { allow read: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))); }`, tenColl, tDef1),
		fmt.Sprintf(`match /cgetneg/{id} { allow read: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))); }`, tenColl, tDef1),
		fmt.Sprintf(`match /cgetval/{id} { allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))).data.kind == 'ok'; }`, tenColl, tDef1),
		fmt.Sprintf(`match /cgetmissdef/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))); }`, tenColl, tMiss, tenColl, tMiss),
		fmt.Sprintf(`match /cgetempty/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', ''))); allow delete: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', ''))); }`, tenColl, tenColl),
		fmt.Sprintf(`match /cgetslash/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s/sub/doc'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s/sub/doc'))); }`, tenColl, tReal, tenColl, tReal),
		fmt.Sprintf(`match /ncget/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.job.get('id', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.job.get('id', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /ncget3/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.a.b.get('c', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(request.auth.token.a.b.get('c', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /dget/{id} { allow get, create: if exists(/databases/$(database)/documents/%s/$(resource.data.get('tenantId', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(resource.data.get('tenantId', '%s'))); allow list: if !exists(/databases/$(database)/documents/%s/$(resource.data.get('tenantId', '%s'))); }`, tenColl, tDef1, tenColl, tDef1, tenColl, tMiss),
		fmt.Sprintf(`match /ndget/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(resource.data.meta.get('tenantId', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(resource.data.meta.get('tenantId', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /ndget3/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(resource.data.a.b.get('c', '%s'))); allow delete: if !exists(/databases/$(database)/documents/%s/$(resource.data.a.b.get('c', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /reqget/{id} { allow create: if exists(/databases/$(database)/documents/%s/$(request.resource.data.get('tenantId', '%s'))); allow get: if !exists(/databases/$(database)/documents/%s/$(request.resource.data.get('tenantId', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /nreqget/{id} { allow create: if exists(/databases/$(database)/documents/%s/$(request.resource.data.meta.get('tenantId', '%s'))); allow update: if !exists(/databases/$(database)/documents/%s/$(request.resource.data.meta.get('tenantId', '%s'))); }`, tenColl, tDef1, tenColl, tDef1),
		fmt.Sprintf(`match /twodefs/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))) && !exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))); }`, tenColl, tDef1, tenColl, tDef2),
		fmt.Sprintf(`match /getvsplain/{id} { allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.get('tenant-id', '%s'))) && !exists(/databases/$(database)/documents/%s/$(request.auth.token['tenant-id'])); }`, tenColl, tDef1, tenColl),
	)

	env.docs[tenColl+"/"+tReal] = map[string]any{"kind": "ok"}
	env.docs[tenColl+"/"+tDef1] = map[string]any{"kind": "ok"}
	env.docs[tenColl+"/"+tReal+"/sub/doc"] = map[string]any{"kind": "ok"}
	// A document named like Go's text for null.
	env.docs[tenColl+"/<nil>"] = map[string]any{"kind": "ok"}
	doc := map[string]any{"v": 1}

	// Claim get('tenant-id', tDef1): present valid, missing (empty and nil token), guest.
	if ok, _ := env.eval("get", u1, map[string]any{"tenant-id": tReal}, "cget/d1", doc, nil); !ok {
		t.Error("cget with present valid claim denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"tenant-id": tMiss}, "cget/d1", doc, nil); ok {
		t.Error("cget with present non-existent tenant allowed (fell back to default?), want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "cget/d1", doc, nil); !ok {
		t.Error("cget with missing claim (empty token) denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, nil, "cget/d1", doc, nil); !ok {
		t.Error("cget with missing claim (nil token) denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "cgetval/d1", doc, nil); !ok {
		t.Error("cgetval with missing claim denied, want allow via default doc field")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "cgetneg/d1", doc, nil); ok {
		t.Error("cgetneg with missing claim (default exists) allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "cgetmissdef/d1", doc, nil); ok {
		t.Error("cgetmissdef exists with missing default doc allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{}, "cgetmissdef/d1", doc, nil); !ok {
		t.Error("cgetmissdef !exists with missing default doc denied, want allow")
	}
	// Guest must fail closed for both exists and !exists on request.auth.token.get(...).
	if ok, _ := env.eval("get", "", nil, "cget/d1", doc, nil); ok {
		t.Error("cget for guest allowed, want deny")
	}
	if ok, _ := env.eval("get", "", nil, "cgetneg/d1", doc, nil); ok {
		t.Error("cgetneg for guest allowed, want deny")
	}

	// A key that is there never falls back to the default. No document has the
	// name of a number, null, true, an empty text or a text with a slash here,
	// so !exists() is a yes. A list or a map is an error.
	for _, bad := range []struct {
		name string
		val  any
	}{
		{"int", 42},
		{"float", 3.5},
		{"null", nil},
		{"bool", true},
		{"list", []any{tReal}},
		{"map", map[string]any{"id": tReal}},
		{"empty", ""},
		{"slash", tReal + "/sub/doc"},
	} {
		tok := map[string]any{"tenant-id": bad.val}
		if ok, _ := env.eval("get", u1, tok, "cget/d1", doc, nil); ok {
			t.Errorf("cget with present %s claim allowed (fell back to default, stringified, or resolved slash?), want deny", bad.name)
		}
		_, isList := bad.val.([]any)
		_, isMap := bad.val.(map[string]any)
		if ok, _ := env.eval("get", u1, tok, "cgetneg/d1", doc, nil); ok == (isList || isMap) {
			t.Errorf("cgetneg with present %s claim: allowed %t, want %t", bad.name, ok, !ok)
		}
		if ok, _ := env.eval("get", u1, tok, "cgetval/d1", doc, nil); ok {
			t.Errorf("cgetval with present %s claim allowed, want deny", bad.name)
		}
	}

	// Empty-string and slash defaults when key is missing: nothing is there (!exists true, exists false).
	if ok, _ := env.eval("get", u1, map[string]any{}, "cgetempty/d1", doc, nil); ok {
		t.Error("cgetempty exists with missing claim allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{}, "cgetempty/d1", doc, nil); !ok {
		t.Error("cgetempty !exists with missing claim denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"tenant-id": tReal}, "cgetempty/d1", doc, nil); !ok {
		t.Error("cgetempty exists with valid claim denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "cgetslash/d1", doc, nil); ok {
		t.Error("cgetslash exists with slash default reached deeper doc, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{}, "cgetslash/d1", doc, nil); !ok {
		t.Error("cgetslash !exists with slash default denied, want allow")
	}

	// Nested claim map.get() (2 and 3 levels): works when parent is a map, fails closed otherwise.
	if ok, _ := env.eval("get", u1, map[string]any{"job": map[string]any{}}, "ncget/d1", doc, nil); !ok {
		t.Error("ncget with empty job map denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"job": map[string]any{"id": tReal}}, "ncget/d1", doc, nil); !ok {
		t.Error("ncget with present job.id denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"job": map[string]any{"id": 42}}, "ncget/d1", doc, nil); ok {
		t.Error("ncget with numeric job.id allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{"job": map[string]any{"id": 42}}, "ncget/d1", doc, nil); !ok {
		t.Error("ncget !exists with numeric job.id denied, want allow")
	}
	for _, badParent := range []map[string]any{
		{},
		{"job": "not-a-map"},
		{"job": 123},
		{"job": nil},
		{"job": []any{"a"}},
	} {
		if ok, _ := env.eval("get", u1, badParent, "ncget/d1", doc, nil); ok {
			t.Errorf("ncget exists with bad parent %#v allowed, want deny", badParent)
		}
		if ok, _ := env.eval("delete", u1, badParent, "ncget/d1", doc, nil); ok {
			t.Errorf("ncget !exists with bad parent %#v allowed, want deny", badParent)
		}
	}

	// 3-level nested claim map.get(): a.b.get('c', def).
	if ok, _ := env.eval("get", u1, map[string]any{"a": map[string]any{"b": map[string]any{}}}, "ncget3/d1", doc, nil); !ok {
		t.Error("ncget3 with empty a.b map denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"a": map[string]any{"b": map[string]any{"c": tReal}}}, "ncget3/d1", doc, nil); !ok {
		t.Error("ncget3 with valid a.b.c denied, want allow")
	}
	if ok, _ := env.eval("delete", u1, map[string]any{"a": map[string]any{"b": map[string]any{"c": 42}}}, "ncget3/d1", doc, nil); !ok {
		t.Error("ncget3 !exists with numeric a.b.c denied, want allow")
	}
	for _, bad3 := range []map[string]any{
		{},
		{"a": "bad"},
		{"a": map[string]any{}},
		{"a": map[string]any{"b": "bad"}},
		{"a": map[string]any{"b": nil}},
	} {
		if ok, _ := env.eval("get", u1, bad3, "ncget3/d1", doc, nil); ok {
			t.Errorf("ncget3 exists with bad parent %#v allowed, want deny", bad3)
		}
		if ok, _ := env.eval("delete", u1, bad3, "ncget3/d1", doc, nil); ok {
			t.Errorf("ncget3 !exists with bad parent %#v allowed, want deny", bad3)
		}
	}

	// Document top-level and 2/3-level nested map.get() on resource.data and request.resource.data.
	if ok, _ := env.eval("get", u1, nil, "dget/d1", map[string]any{}, nil); !ok {
		t.Error("dget with missing field denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, nil, "dget/d1", map[string]any{"tenantId": nil}, nil); ok {
		t.Error("dget with null field allowed (fell back to default?), want deny")
	}
	if ok, _ := env.eval("delete", u1, nil, "dget/d1", map[string]any{"tenantId": nil}, nil); !ok {
		t.Error("dget !exists with null field denied, want allow")
	}
	if ok, _ := env.eval("create", u1, nil, "dget/d1", nil, map[string]any{}); ok {
		t.Error("dget create (resource is null) allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, nil, "ndget/d1", map[string]any{"meta": map[string]any{}}, nil); !ok {
		t.Error("ndget with empty meta map denied, want allow via default")
	}
	if ok, _ := env.eval("delete", u1, nil, "ndget/d1", map[string]any{"meta": "bad"}, nil); ok {
		t.Error("ndget !exists with non-map meta allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, nil, "ndget/d1", map[string]any{}, nil); ok {
		t.Error("ndget !exists with missing meta allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, nil, "ndget3/d1", map[string]any{"a": map[string]any{"b": map[string]any{}}}, nil); !ok {
		t.Error("ndget3 with empty a.b map denied, want allow via default")
	}
	if ok, _ := env.eval("delete", u1, nil, "ndget3/d1", map[string]any{"a": map[string]any{"b": "bad"}}, nil); ok {
		t.Error("ndget3 !exists with non-map a.b allowed, want deny")
	}
	if ok, _ := env.eval("delete", u1, nil, "ndget3/d1", map[string]any{"a": map[string]any{}}, nil); ok {
		t.Error("ndget3 !exists with missing a.b allowed, want deny")
	}
	if ok, _ := env.eval("create", u1, nil, "reqget/d1", nil, map[string]any{}); !ok {
		t.Error("reqget create with missing field denied, want allow via default")
	}
	if ok, _ := env.eval("get", u1, nil, "reqget/d1", map[string]any{}, nil); ok {
		t.Error("reqget get (no request.resource) allowed on !exists, want deny")
	}
	if ok, _ := env.eval("create", u1, nil, "nreqget/d1", nil, map[string]any{"meta": map[string]any{}}); !ok {
		t.Error("nreqget create with empty meta denied, want allow via default")
	}
	if ok, _ := env.eval("update", u1, nil, "nreqget/d1", map[string]any{"meta": map[string]any{}}, map[string]any{"meta": 5}); ok {
		t.Error("nreqget !exists update with non-map meta allowed, want deny")
	}

	// Distinct defaults and get() vs plain claim on same key must not collide.
	if ok, _ := env.eval("get", u1, map[string]any{}, "twodefs/d1", doc, nil); !ok {
		t.Error("twodefs (def1 exists, def2 missing) denied, want allow")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"tenant-id": tReal}, "twodefs/d1", doc, nil); ok {
		t.Error("twodefs with present existing tenant allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{}, "getvsplain/d1", doc, nil); ok {
		t.Error("getvsplain with missing tenant-id allowed, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"tenant-id": tReal}, "getvsplain/d1", doc, nil); ok {
		t.Error("getvsplain with existing tenant allowed, want deny")
	}

	// List planning with claim map.get() vs resource map.get().
	if p, _ := env.plan("cget", u1, map[string]any{}, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan cget with missing claim (default exists) = %s, want allow", p.Outcome)
	}
	if p, _ := env.plan("cget", u1, map[string]any{"tenant-id": 42}, true); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan cget with numeric claim = %s, want deny", p.Outcome)
	}
	if p, _ := env.plan("cgetneg", u1, map[string]any{"tenant-id": 42}, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan cgetneg with numeric claim = %s, want allow", p.Outcome)
	}
	if p, _ := env.plan("cgetneg", "", nil, true); p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan cgetneg for guest = %s, want deny", p.Outcome)
	}
	if p, _ := env.plan("dget", u1, nil, true); p.Outcome == rules.PlanAllowAll {
		t.Errorf("plan dget (!exists(resource.data.get(...))) returned allow_all, must not widen counts")
	}
}

// TestClaimLookupMissingAndInvalidNames tests the full distinction between a
// missing claim/field (error: rule says no, also with !exists) and a present
// value that names no document (number, null, bool, empty text, or text with
// '/': exists is false, !exists is true, get().data says no, and '/' never
// reaches a document further down), across top-level, 2-level, and 3-level
// claims and document fields. A list or a map is an error like a missing one.
func TestClaimLookupMissingAndInvalidNames(t *testing.T) {
	u1 := claimLookupRand("u")
	admin := claimLookupRand("adm")
	tenColl := claimLookupRand("ten")
	tGood := claimLookupRand("good")
	subDoc := tGood + "/sub/deep"

	base := "/databases/$(database)/documents/" + tenColl + "/"
	sources := []struct {
		name  string
		expr  string
		isReq bool
	}{
		{"claim", "request.auth.token.tenantId", false},
		{"nested_claim2", "request.auth.token.job.id", false},
		{"nested_claim3", "request.auth.token.org.team.id", false},
		{"res_top", "resource.data.tenantId", false},
		{"res_nested2", "resource.data.meta.tenantId", false},
		{"res_nested3", "resource.data.a.b.c", false},
		{"req_top", "request.resource.data.tenantId", true},
		{"req_nested2", "request.resource.data.meta.tenantId", true},
		{"req_nested3", "request.resource.data.a.b.c", true},
	}

	var lines []string
	for _, s := range sources {
		p := base + "$(" + s.expr + ")"
		act := "get"
		if s.isReq {
			act = "create"
		}
		lines = append(lines,
			fmt.Sprintf(`match /%s_ex/{id} { allow %s, list: if exists(%s); }`, s.name, act, p),
			fmt.Sprintf(`match /%s_nex/{id} { allow %s, list: if !exists(%s); }`, s.name, act, p),
			fmt.Sprintf(`match /%s_get/{id} { allow %s: if get(%s).data.secret == 'yes'; }`, s.name, act, p),
			fmt.Sprintf(`match /%s_nget/{id} { allow %s: if !(get(%s).data.secret == 'no'); }`, s.name, act, p),
			fmt.Sprintf(`match /%s_getdef/{id} { allow %s: if get(%s).data.get('role', 'none') == 'none'; }`, s.name, act, p),
			fmt.Sprintf(`match /%s_and/{id} { allow %s: if !(exists(%s) && resource.data.locked == true); }`, s.name, act, p),
			fmt.Sprintf(`match /%s_or/{id} { allow %s: if !exists(%s) || request.auth.uid == '%s'; }`, s.name, act, p, admin),
		)
	}
	lines = append(lines,
		`match /multi_err/{id} { allow get: if !exists(/databases/$(database)/documents/orgs/$(request.auth.token.orgId)/members/$(request.auth.token.memberId)); }`,
	)

	env := newClaimLookupEnv(t, false, lines...)
	env.docs[tenColl+"/"+tGood] = map[string]any{"secret": "yes", "role": "admin"}
	// Deeper documents, and one named like Go's text for null.
	for _, deeper := range []string{
		tenColl + "/" + subDoc,
		tenColl + "/a/b",
		tenColl + "/a/b/c",
		tenColl + "/<nil>",
	} {
		env.docs[deeper] = map[string]any{"secret": "yes", "role": "none"}
	}

	makeInputs := func(srcName, mode string, val any) (uid string, tok, old, next map[string]any) {
		uid = u1
		old = map[string]any{"locked": true}
		next = map[string]any{"locked": true}
		switch srcName {
		case "claim":
			switch mode {
			case "guest":
				uid = ""
			case "missing":
				tok = map[string]any{"unrelated": 99}
			case "nil_token":
				tok = nil
			case "value":
				tok = map[string]any{"tenantId": val, "unrelated": []any{1, "x"}}
			}
		case "nested_claim2":
			switch mode {
			case "guest":
				uid = ""
			case "missing":
				tok = map[string]any{"job": map[string]any{}}
			case "missing_parent":
				tok = map[string]any{}
			case "nonmap_parent":
				tok = map[string]any{"job": val}
			case "value":
				tok = map[string]any{"job": map[string]any{"id": val}}
			}
		case "nested_claim3":
			switch mode {
			case "guest":
				uid = ""
			case "missing":
				tok = map[string]any{"org": map[string]any{"team": map[string]any{}}}
			case "missing_parent":
				tok = map[string]any{"org": map[string]any{}}
			case "missing_root":
				tok = map[string]any{}
			case "nonmap_parent":
				tok = map[string]any{"org": map[string]any{"team": val}}
			case "nonmap_root":
				tok = map[string]any{"org": val}
			case "value":
				tok = map[string]any{"org": map[string]any{"team": map[string]any{"id": val}}}
			}
		case "res_top":
			switch mode {
			case "missing":
				old = map[string]any{"locked": true}
			case "missing_doc":
				old = nil
			case "value":
				old = map[string]any{"tenantId": val, "locked": true}
			}
		case "res_nested2":
			switch mode {
			case "missing":
				old = map[string]any{"meta": map[string]any{}, "locked": true}
			case "missing_parent":
				old = map[string]any{"locked": true}
			case "nonmap_parent":
				old = map[string]any{"meta": val, "locked": true}
			case "missing_doc":
				old = nil
			case "value":
				old = map[string]any{"meta": map[string]any{"tenantId": val}, "locked": true}
			}
		case "res_nested3":
			switch mode {
			case "missing":
				old = map[string]any{"a": map[string]any{"b": map[string]any{}}, "locked": true}
			case "missing_parent":
				old = map[string]any{"a": map[string]any{}, "locked": true}
			case "missing_root":
				old = map[string]any{"locked": true}
			case "nonmap_parent":
				old = map[string]any{"a": map[string]any{"b": val}, "locked": true}
			case "nonmap_root":
				old = map[string]any{"a": val, "locked": true}
			case "missing_doc":
				old = nil
			case "value":
				old = map[string]any{"a": map[string]any{"b": map[string]any{"c": val}}, "locked": true}
			}
		case "req_top":
			old = nil
			switch mode {
			case "missing":
				next = map[string]any{}
			case "value":
				next = map[string]any{"tenantId": val}
			}
		case "req_nested2":
			old = nil
			switch mode {
			case "missing":
				next = map[string]any{"meta": map[string]any{}}
			case "missing_parent":
				next = map[string]any{}
			case "nonmap_parent":
				next = map[string]any{"meta": val}
			case "value":
				next = map[string]any{"meta": map[string]any{"tenantId": val}}
			}
		case "req_nested3":
			old = nil
			switch mode {
			case "missing":
				next = map[string]any{"a": map[string]any{"b": map[string]any{}}}
			case "missing_parent":
				next = map[string]any{"a": map[string]any{}}
			case "nonmap_parent":
				next = map[string]any{"a": map[string]any{"b": val}}
			case "nonmap_root":
				next = map[string]any{"a": val}
			case "value":
				next = map[string]any{"a": map[string]any{"b": map[string]any{"c": val}}}
			}
		}
		return uid, tok, old, next
	}

	for _, s := range sources {
		act := "get"
		if s.isReq {
			act = "create"
		}

		// Valid existing tenant allows ex and get, denies nex.
		uid, tok, old, next := makeInputs(s.name, "value", tGood)
		if ok, _ := env.eval(act, uid, tok, s.name+"_ex/d1", old, next); !ok {
			t.Errorf("%s valid: exists denied, want allow", s.name)
		}
		if ok, _ := env.eval(act, uid, tok, s.name+"_nex/d1", old, next); ok {
			t.Errorf("%s valid: !exists allowed, want deny", s.name)
		}
		if ok, _ := env.eval(act, uid, tok, s.name+"_get/d1", old, next); !ok {
			t.Errorf("%s valid: get().data.secret == 'yes' denied, want allow", s.name)
		}

		type missCase struct {
			label string
			mode  string
			val   any
		}
		var misses []missCase
		switch s.name {
		case "claim":
			misses = []missCase{{"guest", "guest", nil}, {"missing", "missing", nil}, {"nil_token", "nil_token", nil}}
		case "nested_claim2":
			misses = []missCase{
				{"guest", "guest", nil}, {"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"parent_int", "nonmap_parent", 7}, {"parent_null", "nonmap_parent", nil}, {"parent_list", "nonmap_parent", []any{"x"}},
			}
		case "nested_claim3":
			misses = []missCase{
				{"guest", "guest", nil}, {"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil}, {"missing_root", "missing_root", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"parent_null", "nonmap_parent", nil}, {"root_str", "nonmap_root", "abc"},
			}
		case "res_top":
			misses = []missCase{{"missing_field", "missing", nil}, {"missing_doc", "missing_doc", nil}}
		case "res_nested2":
			misses = []missCase{
				{"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil}, {"missing_doc", "missing_doc", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"parent_int", "nonmap_parent", 7}, {"parent_null", "nonmap_parent", nil}, {"parent_list", "nonmap_parent", []any{"x"}},
			}
		case "res_nested3":
			misses = []missCase{
				{"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil}, {"missing_root", "missing_root", nil}, {"missing_doc", "missing_doc", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"parent_null", "nonmap_parent", nil}, {"root_int", "nonmap_root", 7},
			}
		case "req_top":
			misses = []missCase{{"missing_field", "missing", nil}}
		case "req_nested2":
			misses = []missCase{
				{"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"parent_int", "nonmap_parent", 7}, {"parent_null", "nonmap_parent", nil},
			}
		case "req_nested3":
			misses = []missCase{
				{"missing_leaf", "missing", nil}, {"missing_parent", "missing_parent", nil},
				{"parent_str", "nonmap_parent", "abc"}, {"root_str", "nonmap_root", "abc"},
			}
		}
		for _, mc := range misses {
			uid, tok, old, next := makeInputs(s.name, mc.mode, mc.val)
			for _, suffix := range []string{"_ex", "_nex", "_get", "_nget", "_getdef"} {
				if ok, _ := env.eval(act, uid, tok, s.name+suffix+"/d1", old, next); ok {
					t.Errorf("%s %s (%s): allowed, want deny", s.name, mc.label, suffix)
				}
			}
			if !s.isReq && mc.mode != "missing_doc" {
				if ok, _ := env.eval(act, uid, tok, s.name+"_and/d1", old, next); ok {
					t.Errorf("%s %s (_and): allowed, want deny", s.name, mc.label)
				}
			}
			if mc.mode != "guest" {
				if ok, _ := env.eval(act, admin, tok, s.name+"_or/d1", old, next); !ok {
					t.Errorf("%s %s (_or for admin): denied, want allow", s.name, mc.label)
				}
				if ok, _ := env.eval(act, u1, tok, s.name+"_or/d1", old, next); ok {
					t.Errorf("%s %s (_or for non-admin): allowed, want deny", s.name, mc.label)
				}
			}
		}

		// Present but invalid document names: exists=false, !exists=true, get().data...=false.
		invalids := []struct {
			label string
			val   any
		}{
			{"int_pos", 42},
			{"int_zero", 0},
			{"float", 3.5},
			{"null", nil},
			{"bool_true", true},
			{"bool_false", false},
			{"list", []any{tGood}},
			{"map", map[string]any{"id": tGood}},
			{"empty", ""},
			{"slash_deep", subDoc},
			{"slash_two", "a/b"},
			{"slash_three", "a/b/c"},
			{"slash_leading", "/" + tGood},
			{"slash_trailing", tGood + "/"},
			{"slash_only", "/"},
		}
		for _, iv := range invalids {
			uid, tok, old, next := makeInputs(s.name, "value", iv.val)
			if ok, _ := env.eval(act, uid, tok, s.name+"_ex/d1", old, next); ok {
				t.Errorf("%s invalid %s: exists allowed, want deny", s.name, iv.label)
			}
			// Firestore can't make a text of a list or a map: an error, so a no.
			yes := iv.label != "list" && iv.label != "map"
			if ok, _ := env.eval(act, uid, tok, s.name+"_nex/d1", old, next); ok != yes {
				t.Errorf("%s invalid %s: !exists allowed %t, want %t", s.name, iv.label, ok, yes)
			}
			for _, suffix := range []string{"_get", "_nget", "_getdef"} {
				if ok, _ := env.eval(act, uid, tok, s.name+suffix+"/d1", old, next); ok {
					t.Errorf("%s invalid %s (%s): allowed, want deny", s.name, iv.label, suffix)
				}
			}
			if !s.isReq {
				if ok, _ := env.eval(act, uid, tok, s.name+"_and/d1", old, next); ok != yes {
					t.Errorf("%s invalid %s (_and): allowed %t, want %t", s.name, iv.label, ok, yes)
				}
			}
		}

		// List plans for claim-based sources: missing denies both, invalid denies exists and allows !exists.
		if strings.HasPrefix(s.name, "claim") || strings.HasPrefix(s.name, "nested_claim") {
			_, tokMiss, _, _ := makeInputs(s.name, "missing", nil)
			if p, _ := env.plan(s.name+"_ex", u1, tokMiss, true); p.Outcome != rules.PlanDenyAll {
				t.Errorf("plan %s_ex missing = %s, want deny", s.name, p.Outcome)
			}
			if p, _ := env.plan(s.name+"_nex", u1, tokMiss, true); p.Outcome != rules.PlanDenyAll {
				t.Errorf("plan %s_nex missing = %s, want deny", s.name, p.Outcome)
			}
			for _, badVal := range []any{42, nil, "", subDoc} {
				_, tokBad, _, _ := makeInputs(s.name, "value", badVal)
				if p, _ := env.plan(s.name+"_ex", u1, tokBad, true); p.Outcome != rules.PlanDenyAll {
					t.Errorf("plan %s_ex invalid %#v = %s, want deny", s.name, badVal, p.Outcome)
				}
				if p, _ := env.plan(s.name+"_nex", u1, tokBad, true); p.Outcome != rules.PlanAllowAll {
					t.Errorf("plan %s_nex invalid %#v = %s, want allow", s.name, badVal, p.Outcome)
				}
			}
		}
	}

	// Multi-segment path with one invalid part and one missing part -> error -> deny even on !exists.
	if ok, _ := env.eval("get", u1, map[string]any{"orgId": 42}, "multi_err/d1", map[string]any{}, nil); ok {
		t.Error("multi_err with invalid orgId and missing memberId allowed on !exists, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"memberId": "a/b"}, "multi_err/d1", map[string]any{}, nil); ok {
		t.Error("multi_err with missing orgId and slash memberId allowed on !exists, want deny")
	}
	if ok, _ := env.eval("get", u1, map[string]any{"orgId": 42, "memberId": "a/b"}, "multi_err/d1", map[string]any{}, nil); !ok {
		t.Error("multi_err with both parts present but invalid denied on !exists, want allow")
	}
}

// TestClaimLookupReadsOncePerRequest checks that several rules asking for the
// same document in one request (via the same expression or different
// expressions resolving to the same document, both existing and missing, and
// across overlapping match blocks, trim lookups, and list plans) read that
// document once, invalid/missing parts perform zero reads, and separate
// requests read fresh state.
func TestClaimLookupReadsOncePerRequest(t *testing.T) {
	u1 := claimLookupRand("u")
	tenColl := claimLookupRand("ten")
	tSame := claimLookupRand("same")
	tMiss := claimLookupRand("miss")
	t1 := claimLookupRand("one")
	t2 := claimLookupRand("two")
	t3 := claimLookupRand("thr")
	t4 := claimLookupRand("fou")

	env := newClaimLookupEnv(t, false,
		`match /{any=**} {`,
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.override == true;`, tenColl),
		`}`,
		`match /same/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)) && resource.data.flag == 1;`, tenColl),
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.active == true;`, tenColl),
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.plan == 'pro';`, tenColl),
		fmt.Sprintf(`  allow list: if exists(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)) && false;`, tenColl),
		fmt.Sprintf(`  allow list: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.active == true;`, tenColl),
		`}`,
		`match /diffexpr/{id} {`,
		fmt.Sprintf(`  allow get: if exists(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)) && resource.data.flag == 1;`, tenColl),
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.job.id)).data.active == true;`, tenColl),
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(resource.data.meta.tenantId)).data.plan == 'pro';`, tenColl),
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.get('tenantId', 'none'))).data.tier == 2;`, tenColl),
		fmt.Sprintf(`  allow list: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.active == true;`, tenColl),
		fmt.Sprintf(`  allow list: if get(/databases/$(database)/documents/%s/$(request.auth.token.job.id)).data.plan == 'pro';`, tenColl),
		fmt.Sprintf(`  allow list: if get(/databases/$(database)/documents/%s/$(request.auth.token.get('tenantId', 'none'))).data.tier == 2;`, tenColl),
		`}`,
		`match /trimdup/{id} {`,
		fmt.Sprintf(`  allow get: if get(/databases/$(database)/documents/%s/$(request.auth.token.tenantId)).data.label.trim() == 'ok' && get(/databases/$(database)/documents/%s/$(resource.data.meta.tenantId)).data.label.trim() == 'ok' && exists(/databases/$(database)/documents/%s/$(request.auth.token.otherId));`, tenColl, tenColl, tenColl),
		`}`,
	)

	env.docs[tenColl+"/"+tSame] = map[string]any{"active": false, "plan": "pro", "tier": 1, "override": false, "label": " ok "}
	env.docs[tenColl+"/"+t1] = map[string]any{"active": false, "plan": "free", "tier": 1}
	env.docs[tenColl+"/"+t2] = map[string]any{"active": false, "plan": "pro", "tier": 1}
	env.docs[tenColl+"/"+t3] = map[string]any{"active": false, "plan": "pro", "tier": 1}
	env.docs[tenColl+"/"+t4] = map[string]any{"active": false, "plan": "free", "tier": 1}

	samePath := tenColl + "/" + tSame
	missPath := tenColl + "/" + tMiss

	// 1. Same expression across several rules + overlapping match: existing and missing.
	ok, reads := env.eval("get", u1, map[string]any{"tenantId": tSame}, "same/d1", map[string]any{"flag": 0}, nil)
	if !ok {
		t.Fatal("same/d1 with existing pro tenant denied, want allow")
	}
	if reads[samePath] != 1 {
		t.Errorf("same/d1 (existing): read %s %d times, want 1", samePath, reads[samePath])
	}

	ok, reads = env.eval("get", u1, map[string]any{"tenantId": tMiss}, "same/d1", map[string]any{"flag": 0}, nil)
	if ok {
		t.Fatal("same/d1 with missing tenant allowed, want deny")
	}
	if reads[missPath] != 1 {
		t.Errorf("same/d1 (missing): read %s %d times, want 1", missPath, reads[missPath])
	}

	// Missing or invalid claim must perform zero reads.
	for _, tok := range []map[string]any{
		{},
		{"tenantId": []any{tSame}},
		{"tenantId": ""},
		{"tenantId": tSame + "/sub"},
	} {
		if ok, reads := env.eval("get", u1, tok, "same/d1", map[string]any{"flag": 0}, nil); ok || len(reads) != 0 {
			t.Errorf("same/d1 with bad token %#v: allow=%v, reads=%v; want false and no reads", tok, ok, reads)
		}
	}

	// 2. Different expressions resolving to the SAME document: existing and missing.
	tokSame := map[string]any{"tenantId": tSame, "job": map[string]any{"id": tSame}}
	docSame := map[string]any{"flag": 0, "meta": map[string]any{"tenantId": tSame}}
	ok, reads = env.eval("get", u1, tokSame, "diffexpr/d1", docSame, nil)
	if !ok {
		t.Fatal("diffexpr/d1 with existing pro tenant denied, want allow")
	}
	if reads[samePath] != 1 {
		t.Errorf("diffexpr/d1 (existing, 4 rules): read %s %d times, want 1", samePath, reads[samePath])
	}

	tokMiss := map[string]any{"tenantId": tMiss, "job": map[string]any{"id": tMiss}}
	docMiss := map[string]any{"flag": 0, "meta": map[string]any{"tenantId": tMiss}}
	ok, reads = env.eval("get", u1, tokMiss, "diffexpr/d1", docMiss, nil)
	if ok {
		t.Fatal("diffexpr/d1 with missing tenant allowed, want deny")
	}
	if reads[missPath] != 1 {
		t.Errorf("diffexpr/d1 (missing, 4 rules): read %s %d times, want 1", missPath, reads[missPath])
	}

	// 3. Different expressions pointing to DISTINCT documents: each read once, right document checked.
	tokDiff := map[string]any{"tenantId": t1, "job": map[string]any{"id": t2}}
	docDiff := map[string]any{"flag": 0, "meta": map[string]any{"tenantId": t3}}
	ok, reads = env.eval("get", u1, tokDiff, "diffexpr/d1", docDiff, nil)
	if !ok {
		t.Fatal("diffexpr/d1 with distinct docs (t3 is pro) denied, want allow")
	}
	for _, p := range []string{tenColl + "/" + t1, tenColl + "/" + t2, tenColl + "/" + t3} {
		if reads[p] != 1 {
			t.Errorf("diffexpr/d1 distinct: read %s %d times, want 1", p, reads[p])
		}
	}
	docDiffFail := map[string]any{"flag": 0, "meta": map[string]any{"tenantId": t4}}
	if ok, _ := env.eval("get", u1, tokDiff, "diffexpr/d1", docDiffFail, nil); ok {
		t.Fatal("diffexpr/d1 with distinct non-pro docs allowed, want deny")
	}

	// 4. Trim lookups on the same path read once via Op.Read, and sibling exists() lookup is not double-read.
	tokTrim := map[string]any{"tenantId": tSame, "otherId": t1}
	ok, loaderLoads, opReads := env.evalDetailed("get", u1, tokTrim, "trimdup/d1", docSame, nil)
	if !ok {
		t.Fatal("trimdup/d1 denied, want allow")
	}
	if opReads[samePath] != 1 {
		t.Errorf("trimdup/d1: Op.Read(%s) called %d times, want 1", samePath, opReads[samePath])
	}
	otherPath := tenColl + "/" + t1
	if got := loaderLoads[otherPath] + opReads[otherPath]; got != 1 {
		t.Errorf("trimdup/d1: sibling exists(%s) read %d times (loader=%d, opRead=%d), want 1", otherPath, got, loaderLoads[otherPath], opReads[otherPath])
	}

	// 5. List plan: same document read once (existing and missing), and multi-ref distinct plan works.
	p, reads := env.plan("diffexpr", u1, tokSame, true)
	if p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan diffexpr with pro tenant = %s, want allow", p.Outcome)
	}
	if reads[samePath] != 1 {
		t.Errorf("plan diffexpr (existing): read %s %d times, want 1", samePath, reads[samePath])
	}
	p, reads = env.plan("diffexpr", u1, tokMiss, true)
	if p.Outcome != rules.PlanDenyAll {
		t.Errorf("plan diffexpr with missing tenant = %s, want deny", p.Outcome)
	}
	if reads[missPath] != 1 {
		t.Errorf("plan diffexpr (missing): read %s %d times, want 1", missPath, reads[missPath])
	}
	// Distinct docs in list plan: t1 is free (rule 1 fails), t2 is pro (rule 2 succeeds).
	if p, _ := env.plan("diffexpr", u1, tokDiff, true); p.Outcome != rules.PlanAllowAll {
		t.Errorf("plan diffexpr with distinct docs (2nd ref allows) = %s, want allow", p.Outcome)
	}

	// 6. Next request must NOT use stale state from the previous request.
	env.docs[missPath] = map[string]any{"active": true, "plan": "pro", "tier": 2}
	ok, reads = env.eval("get", u1, tokMiss, "diffexpr/d1", docMiss, nil)
	if !ok {
		t.Error("subsequent request after creating tenant was denied (stale cache?), want allow")
	}
	if reads[missPath] != 1 {
		t.Errorf("subsequent request: read %s %d times, want 1", missPath, reads[missPath])
	}
}

// TestClaimLookupUnsupportedDroppedAndReported checks that path parts coming
// from another looked-up document, computed expressions, and getAfter() with
// any of the new parts are dropped and reported on their lines, while valid
// new parts and getAfter() with existing part kinds still translate and work
// without colliding with non-after lookups.
func TestClaimLookupUnsupportedDroppedAndReported(t *testing.T) {
	u1 := claimLookupRand("u")
	tGood := claimLookupRand("ten")
	tNew := claimLookupRand("new")

	const src = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /ok_claim/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)); }
    match /ok_after_uid/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.auth.uid)).data.active == true; }
    match /ok_after_id/{id} { allow create: if !exists(/databases/$(database)/documents/tenants/$(id)) && getAfter(/databases/$(database)/documents/tenants/$(id)).data.active == true; }
    match /ok_after_field/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.resource.data.tenantId)).data.active == true; }
    match /bad_from_get/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.tenantId)); }
    match /bad_from_get_nested/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.meta.tenantId)); }
    match /bad_from_get_mapget/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(get(/databases/$(database)/documents/users/$(request.auth.uid)).data.get('tenantId', 'none'))); }
    match /bad_concat/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.prefix + '-' + request.auth.uid)); }
    match /bad_slice/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId[0:3])); }
    match /bad_trim/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId.trim())); }
    match /bad_lower/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId.lower())); }
    match /bad_ternary/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.flag ? request.auth.token.a : request.auth.token.b)); }
    match /bad_mapget_dynkey/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.get(request.auth.uid, 'none'))); }
    match /bad_after_claim/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)).data.active == true; }
    match /bad_after_nested_claim/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.auth.token.job.id)).data.active == true; }
    match /bad_after_res_nested/{id} { allow update: if getAfter(/databases/$(database)/documents/tenants/$(resource.data.meta.tenantId)).data.active == true; }
    match /bad_after_req_nested/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.resource.data.meta.tenantId)).data.active == true; }
    match /bad_after_claim_get/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', 'none'))).data.active == true; }
    match /bad_after_nested_claim_get/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.auth.token.job.get('id', 'none'))).data.active == true; }
    match /bad_after_res_get/{id} { allow update: if getAfter(/databases/$(database)/documents/tenants/$(resource.data.get('tenantId', 'none'))).data.active == true; }
    match /bad_after_res_nested_get/{id} { allow update: if getAfter(/databases/$(database)/documents/tenants/$(resource.data.meta.get('tenantId', 'none'))).data.active == true; }
    match /bad_after_req_get/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.resource.data.get('tenantId', 'none'))).data.active == true; }
    match /bad_after_req_nested_get/{id} { allow create: if getAfter(/databases/$(database)/documents/tenants/$(request.resource.data.meta.get('tenantId', 'none'))).data.active == true; }
    match /bad_after_mixed/{id} { allow create: if getAfter(/databases/$(database)/documents/orgs/$(id)/members/$(request.auth.token.tenantId)).data.active == true; }
  }
}
`
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v", err)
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

	const wantTranslated = 4
	const wantDropped = 20
	if res.Report.Translated != wantTranslated || res.Report.Dropped != wantDropped || res.Report.Partial != 0 {
		t.Fatalf("report = %d translated, %d partial, %d dropped; want %d, 0, %d\n%s",
			res.Report.Translated, res.Report.Partial, res.Report.Dropped, wantTranslated, wantDropped, res.Report.Markdown())
	}

	// Lines 8..27 are the 20 unsupported allow statements; each must have an untranslated issue.
	reported := map[int]bool{}
	for _, iss := range res.Report.Issues {
		if iss.Severity == firestore.SevUntranslated {
			reported[iss.Line] = true
		}
	}
	for line := 8; line <= 27; line++ {
		if !reported[line] {
			t.Errorf("line %d: expected untranslated issue, got issues: %+v", line, res.Report.Issues)
		}
	}
	for line := 4; line <= 7; line++ {
		if reported[line] {
			t.Errorf("line %d: unexpected issue on valid rule: %+v", line, res.Report.Issues)
		}
	}

	// Verify the valid rules work (including exists + getAfter on the same path) and dropped rules fail closed.
	stored := map[string]map[string]any{
		"tenants/" + tGood: {"active": true},
		"tenants/" + u1:    {"active": true},
		"tenants/none":     {"active": true},
		"users/" + u1:      {"tenantId": tGood, "meta": map[string]any{"tenantId": tGood}},
	}
	afterDocs := map[string]map[string]any{
		"tenants/" + tGood:                    {"active": true},
		"tenants/" + tNew:                     {"active": true},
		"tenants/" + u1:                       {"active": true},
		"tenants/none":                        {"active": true},
		"orgs/" + tGood + "/members/" + tGood: {"active": true},
	}
	colls := map[string]string{}
	for _, ti := range m.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	eng := rules.New(rs)
	eng.Loader = &claimLookupLoader{collections: colls, docs: stored, loads: map[string]int{}}

	ask := func(action, path string, tok, old, next map[string]any) bool {
		t.Helper()
		op := firestore.Op{
			Path:  path,
			Old:   old,
			Next:  next,
			UID:   u1,
			Token: tok,
			After: afterDocs,
			Read:  func(p string) (map[string]any, error) { return stored[p], nil },
		}
		ref, rctx, err := m.Request(op)
		if err != nil {
			t.Fatalf("Request(%s): %v", path, err)
		}
		user := rules.Ref{Type: "User", ID: u1, Properties: map[string]any{
			"uid": u1, "roles": []any{}, "emailVerified": true, "token": m.ShapeToken(tok),
		}}
		d, err := eng.Evaluate(context.Background(), rules.Request{Subject: user, Action: action, Resource: ref, Context: rctx})
		if err != nil {
			t.Fatalf("Evaluate(%s %s): %v", action, path, err)
		}
		return d.Allow
	}

	tok := map[string]any{
		"tenantId": tGood,
		"prefix":   "p",
		"flag":     true,
		"a":        tGood,
		"b":        tGood,
		"job":      map[string]any{"id": tGood},
	}
	doc := map[string]any{"tenantId": tGood, "meta": map[string]any{"tenantId": tGood}}

	if !ask("get", "ok_claim/d1", tok, doc, nil) {
		t.Error("ok_claim denied, want allow")
	}
	if !ask("create", "ok_after_uid/d1", tok, nil, doc) {
		t.Error("ok_after_uid denied, want allow")
	}
	if !ask("create", "ok_after_id/"+tNew, tok, nil, doc) {
		t.Error("ok_after_id (!exists before && getAfter active) denied, want allow")
	}
	if ask("create", "ok_after_id/"+tGood, tok, nil, doc) {
		t.Error("ok_after_id (already exists before) allowed, want deny")
	}
	if !ask("create", "ok_after_field/d1", tok, nil, doc) {
		t.Error("ok_after_field denied, want allow")
	}

	droppedGets := []string{
		"bad_from_get", "bad_from_get_nested", "bad_from_get_mapget",
		"bad_concat", "bad_slice", "bad_trim", "bad_lower", "bad_ternary", "bad_mapget_dynkey",
	}
	for _, coll := range droppedGets {
		if ask("get", coll+"/d1", tok, doc, nil) {
			t.Errorf("%s allowed, want deny (dropped rule)", coll)
		}
	}
	droppedCreates := []string{
		"bad_after_claim", "bad_after_nested_claim", "bad_after_req_nested",
		"bad_after_claim_get", "bad_after_nested_claim_get",
		"bad_after_req_get", "bad_after_req_nested_get", "bad_after_mixed",
	}
	for _, coll := range droppedCreates {
		if ask("create", coll+"/"+tGood, tok, nil, doc) {
			t.Errorf("%s allowed, want deny (dropped rule)", coll)
		}
	}
	for _, coll := range []string{"bad_after_res_nested", "bad_after_res_get", "bad_after_res_nested_get"} {
		if ask("update", coll+"/d1", tok, doc, doc) {
			t.Errorf("%s allowed, want deny (dropped rule)", coll)
		}
	}
}

// TestClaimLookupOddNames asks every way to use exists() and get() about names
// that look wrong or nearly right. The answers are those of Google's Firestore
// emulator 1.20.4 for the same rules and documents.
func TestClaimLookupOddNames(t *testing.T) {
	u1 := claimLookupRand("u")
	coll := claimLookupRand("ten")
	good := claimLookupRand("good")
	padded := " " + claimLookupRand("pad") + " "
	gone := claimLookupRand("gone")

	const base = "/databases/$(database)/documents/"
	sources := []struct{ name, act, one, two string }{
		{"claim", "get", "request.auth.token.t", "request.auth.token.s"},
		{"nested", "get", "request.auth.token.job.t", "request.auth.token.job.s"},
		{"field", "get", "resource.data.meta.t", "resource.data.meta.s"},
		{"sent", "create", "request.resource.data.meta.t", "request.resource.data.meta.s"},
		{"cdef", "get", "request.auth.token.get('t', '" + good + "')", "request.auth.token.get('s', '" + good + "')"},
		{"fdef", "get", "resource.data.meta.get('t', '" + good + "')", "resource.data.meta.get('s', '" + good + "')"},
	}
	forms := []struct{ name, cond string }{
		{"exists", "exists(P)"},
		{"not_exists", "!exists(P)"},
		{"data", "get(P).data.on == true"},
		{"null", "get(P) == null"},
		{"not_null", "get(P) != null"},
		{"no_null", "!(get(P) == null)"},
		{"no_not_null", "!(get(P) != null)"},
	}
	// What each form says when the document is there, when it isn't, and when
	// the path is an error.
	there := []bool{true, false, true, false, true, true, false}
	missing := []bool{false, true, false, true, false, false, true}
	failed := make([]bool, len(forms))

	var lines []string
	for _, s := range sources {
		for _, f := range forms {
			one := base + coll + "/$(" + s.one + ")"
			two := base + coll + "/$(" + s.one + ")/sub/$(" + s.two + ")"
			lines = append(lines,
				fmt.Sprintf("match /%s_%s/{id} { allow %s: if %s; }", s.name, f.name, s.act, strings.ReplaceAll(f.cond, "P", one)),
				fmt.Sprintf("match /two_%s_%s/{id} { allow %s: if %s; }", s.name, f.name, s.act, strings.ReplaceAll(f.cond, "P", two)))
		}
	}
	defaults := []struct {
		name, text string
		want       []bool
	}{
		{"dot", ".", missing},
		{"dots", "..", missing},
		{"spaces", "  ", there},
		{"padded", padded, there},
		{"around", " " + good + " ", missing},
		{"slash", good + "/sub/" + good, missing},
		{"empty", "", missing},
	}
	for _, d := range defaults {
		for _, f := range forms {
			lines = append(lines, fmt.Sprintf("match /def_%s_%s/{id} { allow get: if %s; }", d.name, f.name,
				strings.ReplaceAll(f.cond, "P", base+coll+"/$(request.auth.token.get('t', '"+d.text+"'))")))
		}
	}
	env := newClaimLookupEnv(t, false, lines...)
	on := map[string]any{"on": true}
	// "." and ".." can't be names: whatever is stored under them isn't found.
	for _, p := range []string{good, "  ", padded, strings.TrimSpace(padded), good + "/sub/" + good,
		good + "/sub/" + good + "/sub/" + good, "Z29vZA==", ".", "..", "a%2Fb"} {
		env.docs[coll+"/"+p] = on
	}

	check := func(what, prefix, act, uid string, tok, old, next map[string]any, want []bool) {
		t.Helper()
		for i, f := range forms {
			if ok, _ := env.eval(act, uid, tok, prefix+f.name+"/d1", old, next); ok != want[i] {
				t.Errorf("%s, %s: allowed %t, want %t", what, strings.ReplaceAll(f.cond, "P", prefix), ok, want[i])
			}
		}
	}
	// ask holds the parts against the source s, with the values in a map m.
	ask := func(what, prefix string, src int, m map[string]any, want []bool) {
		t.Helper()
		s := sources[src]
		var tok, old, next map[string]any
		switch s.name {
		case "claim", "cdef":
			tok, old = m, map[string]any{"v": 1}
		case "nested":
			tok, old = map[string]any{"job": m}, map[string]any{"v": 1}
		case "field", "fdef":
			old = map[string]any{"meta": m}
		case "sent":
			next = map[string]any{"meta": m}
		}
		check(what+" ("+s.name+")", prefix+s.name+"_", s.act, u1, tok, old, next, want)
	}
	for i, s := range sources {
		hasDefault := strings.HasSuffix(s.name, "def")
		for _, c := range []struct {
			what string
			val  any
			want []bool
		}{
			{"a name that is there", good, there},
			{"a name that isn't", gone, missing},
			{"two spaces, which is a name", "  ", there},
			{"three spaces, which nobody has", "   ", missing},
			{"a name with spaces around it", padded, there},
			{"spaces around another's name", " " + good + " ", missing},
			{"a space before another's name", " " + good, missing},
			{"a dot", ".", missing},
			{"two dots", "..", missing},
			{"a slash written as %2F", good + "%2Fsub%2F" + good, missing},
			{"a name with %2F in it", "a%2Fb", there},
			{"another letter case", strings.ToUpper(good), missing},
			{"a path further down", good + "/sub/" + good, missing},
			{"a list", []any{good}, failed},
			{"an empty list", []any{}, failed},
			{"a map", map[string]any{"t": good}, failed},
			{"an empty map", map[string]any{}, failed},
			{"a number that no document has", 7, missing},
			{"null, which no document has", nil, missing},
		} {
			ask(c.what, "", i, map[string]any{"t": c.val}, c.want)
		}
		want := failed
		if hasDefault {
			want = there
		}
		ask("no such key", "", i, map[string]any{"other": 1}, want)

		// The middle of a path, with a document further down that a slash would find.
		deep := good + "/sub/" + good
		for _, c := range []struct {
			what string
			m    map[string]any
			want []bool
		}{
			{"both there", map[string]any{"t": good, "s": good}, there},
			{"a slash in the middle", map[string]any{"t": deep, "s": good}, missing},
			{"a slash at the end", map[string]any{"t": good, "s": deep}, missing},
			{"an empty middle", map[string]any{"t": "", "s": good}, missing},
			{"a dot in the middle", map[string]any{"t": ".", "s": good}, missing},
			{"a number in the middle", map[string]any{"t": 7, "s": good}, missing},
			{"a list in the middle", map[string]any{"t": []any{good}, "s": good}, failed},
			{"a map at the end", map[string]any{"t": gone, "s": map[string]any{}}, failed},
		} {
			ask(c.what, "two_", i, c.m, c.want)
		}
		if !hasDefault {
			ask("no middle", "two_", i, map[string]any{"s": good}, failed)
			ask("no end after a slash", "two_", i, map[string]any{"t": deep}, failed)
		}
	}
	for _, d := range defaults {
		doc := map[string]any{"v": 1}
		check("the default "+strconv.Quote(d.text), "def_"+d.name+"_", "get", u1, map[string]any{}, doc, nil, d.want)
		check("a guest, default "+strconv.Quote(d.text), "def_"+d.name+"_", "get", "", nil, doc, nil, failed)
		check("no default needed beside "+strconv.Quote(d.text), "def_"+d.name+"_", "get", u1, map[string]any{"t": good}, doc, nil, there)
	}

	// Bytes in a field are base64 with their type beside it. They are no name.
	for _, f := range forms {
		for _, s := range []string{"field", "sent", "fdef"} {
			op := firestore.Op{Path: s + "_" + f.name + "/d1", UID: u1,
				Read: func(p string) (map[string]any, error) { return env.docs[p], nil }}
			data, types, act := map[string]any{"meta": map[string]any{"t": "Z29vZA=="}}, map[string]string{"meta.t": "bytes"}, "get"
			if s == "sent" {
				op.Next, op.NextTypes, act = data, types, "create"
			} else {
				op.Old, op.OldTypes = data, types
			}
			ref, rctx, err := env.m.Request(op)
			if err != nil {
				t.Fatal(err)
			}
			d, err := env.eng.Evaluate(t.Context(), rules.Request{Subject: env.userRef(u1, nil), Action: act, Resource: ref, Context: rctx})
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow {
				t.Errorf("bytes in a field, %s (%s): allowed, want a no", f.cond, s)
			}
		}
	}

	// Firestore writes a number, null, true and false out as a name: 42 is the
	// document 42. A rule for whoever isn't on such a list must not let them in.
	for name, v := range map[string]any{"42": 42, "-3": -3, "true": true, "false": false, "null": nil} {
		env.docs[coll+"/"+name] = on
		for i, s := range sources {
			if s.name == "sent" {
				continue
			}
			m := map[string]any{"t": v}
			tok, old := map[string]any(nil), map[string]any{"meta": m}
			switch s.name {
			case "claim", "cdef":
				tok, old = m, map[string]any{"v": 1}
			case "nested":
				tok, old = map[string]any{"job": m}, map[string]any{"v": 1}
			}
			for _, f := range []string{"not_exists", "null", "no_not_null"} {
				if ok, _ := env.eval("get", u1, tok, sources[i].name+"_"+f+"/d1", old, nil); ok {
					t.Errorf("%v with a document %s, %s (%s): allowed, want a no", v, name, f, s.name)
				}
			}
		}
	}

	// A query's plan says the same about a claim as a read of one document.
	plans := newClaimLookupEnv(t, false,
		"match /isnull/{id} { allow list: if get("+base+coll+"/$(request.auth.token.t)) == null; }",
		"match /isn/{id} { allow list: if !exists("+base+coll+"/$(request.auth.token.t)); }",
		"match /deep/{id} { allow list: if exists("+base+coll+"/$(request.auth.token.t)/sub/$(request.auth.token.s)); }")
	for p := range env.docs {
		plans.docs[p] = on
	}
	for _, c := range []struct {
		what, coll string
		tok        map[string]any
		want       rules.PlanOutcome
	}{
		{"no claim", "isnull", map[string]any{}, rules.PlanDenyAll},
		{"a claim of nobody", "isnull", map[string]any{"t": gone}, rules.PlanAllowAll},
		{"a claim of somebody", "isnull", map[string]any{"t": good}, rules.PlanDenyAll},
		{"a list", "isnull", map[string]any{"t": []any{good}}, rules.PlanDenyAll},
		{"no claim", "isn", map[string]any{}, rules.PlanDenyAll},
		{"a list", "isn", map[string]any{"t": []any{good}}, rules.PlanDenyAll},
		{"spaces", "isn", map[string]any{"t": "   "}, rules.PlanAllowAll},
		{"a name with spaces", "isn", map[string]any{"t": padded}, rules.PlanDenyAll},
		{"both parts", "deep", map[string]any{"t": good, "s": good}, rules.PlanAllowAll},
		{"a slash in the middle", "deep", map[string]any{"t": good + "/sub/" + good, "s": good}, rules.PlanDenyAll},
	} {
		if p, _ := plans.plan(c.coll, u1, c.tok, true); p.Outcome != c.want {
			t.Errorf("plan of %s with %s = %s, want %s", c.coll, c.what, p.Outcome, c.want)
		}
	}
}
