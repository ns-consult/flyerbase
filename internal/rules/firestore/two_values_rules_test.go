package firestore

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const twoValuesHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

func twoValuesImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := twoValuesHead + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func twoValuesWhole(t *testing.T, res *Result) {
	t.Helper()
	if r := res.Report; len(r.Issues) != 0 || r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 {
		t.Fatalf("expected all %d rules translated cleanly, got translated=%d partial=%d dropped=%d issues=%+v\n%s",
			r.Allows, r.Translated, r.Partial, r.Dropped, r.Issues, r.Markdown())
	}
}

func twoValuesAsk(t *testing.T, res *Result, eng *rules.Engine, who rules.Ref, action string, op Op) bool {
	t.Helper()
	if who.Type == "User" && op.UID == "" {
		op.UID, _ = who.Properties["uid"].(string)
	}
	if who.Type == "User" && op.Token == nil {
		op.Token, _ = who.Properties["token"].(map[string]any)
	}
	if op.Token != nil {
		who = twoValuesShapeUser(res.Manifest, who, op.Token)
	}
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	d, err := eng.Evaluate(ctx, rules.Request{
		Subject:  who,
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if rules.IsBadInput(err) {
		return false
	}
	if err != nil {
		t.Fatalf("Evaluate(%s, %s): %v", action, op.Path, err)
	}
	return d.Allow
}

func twoValuesShapeUser(m *Manifest, who rules.Ref, rawToken map[string]any) rules.Ref {
	if who.Type != "User" {
		return who
	}
	props := make(map[string]any, len(who.Properties)+1)
	for k, v := range who.Properties {
		props[k] = v
	}
	props["token"] = m.ShapeToken(rawToken)
	return rules.Ref{Type: who.Type, ID: who.ID, Properties: props}
}

func twoValuesLoader(res *Result, docs map[string]map[string]any) rules.Loader {
	colls := map[string]string{}
	for _, ti := range res.Manifest.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	return twoValuesMapLoader{colls: colls, docs: docs}
}

type twoValuesMapLoader struct {
	colls map[string]string
	docs  map[string]map[string]any
}

func (l twoValuesMapLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.colls[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	doc, ok := l.docs[coll+"/"+string(uid.ID)]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{
		Attrs:   doc,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

func twoValuesReadFn(docs map[string]map[string]any) func(string) (map[string]any, error) {
	return func(path string) (map[string]any, error) {
		return docs[path], nil
	}
}

func twoValuesRand(prefix string) string {
	return fmt.Sprintf("%s%x", prefix, 1000+rand.Uint64N(900000))
}

func twoValuesVerdict(allow bool) string {
	if allow {
		return "allowed"
	}
	return "refused"
}

// TestTwoValuesDemo demonstrates importing Firestore rules with a helper that
// chooses between two values (such as roles or an empty list, and an override
// document or the stored document) and prints deterministic before/after verdicts.
func TestTwoValuesDemo(t *testing.T) {
	res, eng := twoValuesImport(t,
		`function roles() {`,
		`  return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : [];`,
		`}`,
		`match /articles/{id} {`,
		`  allow read: if 'editor' in roles();`,
		`}`,
		`match /docs/{id} {`,
		`  allow read: if (exists(/databases/$(database)/documents/overrides/$(id)) ? get(/databases/$(database)/documents/overrides/$(id)).data : resource.data).owner == request.auth.uid;`,
		`}`,
	)
	docs := map[string]map[string]any{
		"overrides/d1": {"owner": "alice"},
	}
	eng.Loader = twoValuesLoader(res, docs)
	read := twoValuesReadFn(docs)

	aliceEditor := user("alice", map[string]any{"roles": []any{"editor"}})
	bobViewer := user("bob", map[string]any{"roles": []any{"viewer"}})
	carolNoClaim := user("carol", map[string]any{})

	a1 := twoValuesAsk(t, res, eng, aliceEditor, "get", Op{Path: "articles/a1", Old: map[string]any{"title": "hi"}})
	a2 := twoValuesAsk(t, res, eng, bobViewer, "get", Op{Path: "articles/a1", Old: map[string]any{"title": "hi"}})
	a3 := twoValuesAsk(t, res, eng, carolNoClaim, "get", Op{Path: "articles/a1", Old: map[string]any{"title": "hi"}})
	a4 := twoValuesAsk(t, res, eng, guest, "get", Op{Path: "articles/a1", Old: map[string]any{"title": "hi"}})
	a5 := twoValuesAsk(t, res, eng, aliceEditor, "get", Op{Path: "docs/d1", Old: map[string]any{"owner": "bob"}, Read: read})
	a6 := twoValuesAsk(t, res, eng, bobViewer, "get", Op{Path: "docs/d1", Old: map[string]any{"owner": "bob"}, Read: read})
	a7 := twoValuesAsk(t, res, eng, bobViewer, "get", Op{Path: "docs/d2", Old: map[string]any{"owner": "bob"}, Read: read})
	a8 := twoValuesAsk(t, res, eng, aliceEditor, "get", Op{Path: "docs/d2", Old: map[string]any{"owner": "bob"}, Read: read})

	fmt.Printf("import: %d/%d translated, %d dropped\n", res.Report.Translated, res.Report.Allows, res.Report.Dropped)
	fmt.Printf("get articles/a1 (editor role)     -> %s\n", twoValuesVerdict(a1))
	fmt.Printf("get articles/a1 (viewer role)     -> %s\n", twoValuesVerdict(a2))
	fmt.Printf("get articles/a1 (no roles claim)  -> %s\n", twoValuesVerdict(a3))
	fmt.Printf("get articles/a1 (guest)           -> %s\n", twoValuesVerdict(a4))
	fmt.Printf("get docs/d1 (override=alice, ask=alice) -> %s\n", twoValuesVerdict(a5))
	fmt.Printf("get docs/d1 (override=alice, ask=bob)   -> %s\n", twoValuesVerdict(a6))
	fmt.Printf("get docs/d2 (no override, owner=bob, ask=bob)   -> %s\n", twoValuesVerdict(a7))
	fmt.Printf("get docs/d2 (no override, owner=bob, ask=alice) -> %s\n", twoValuesVerdict(a8))

	twoValuesWhole(t, res)
	if !a1 || a2 || a3 || a4 || !a5 || a6 || !a7 || a8 {
		t.Fatalf("unexpected demo verdicts: a1=%v a2=%v a3=%v a4=%v a5=%v a6=%v a7=%v a8=%v",
			a1, a2, a3, a4, a5, a6, a7, a8)
	}
}

// TestTwoValuesKindsAndOperations checks condition ? a : b across texts,
// numbers, booleans, lists (including []), maps, and documents, sourced from
// rule literals, claims, documents, and function parameters, with ==, !=,
// ordering, arithmetic, in, hasAny, hasAll, hasOnly, and field access.
func TestTwoValuesKindsAndOperations(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	bobID := twoValuesRand("bob_")
	roleEd := twoValuesRand("ed_")
	roleVw := twoValuesRand("vw_")
	roleAdm := twoValuesRand("adm_")
	tagA := twoValuesRand("ta_")
	tagB := twoValuesRand("tb_")

	res, eng := twoValuesImport(t,
		`function pick(flag, a, b) { return flag ? a : b; }`,
		`function userRoles() { return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : []; }`,
		// 1. Texts: literal, claim, doc, parameter; both sides of == and !=, and comparing two choices.
		`match /texts/{id} {`,
		fmt.Sprintf(`  allow get: if pick(resource.data.useClaim, request.auth.token.role, resource.data.fallback) == '%s';`, roleEd),
		fmt.Sprintf(`  allow delete: if '%s' != (resource.data.useClaim ? request.auth.token.role : '%s');`, roleEd, roleVw),
		`  allow update: if (resource.data.leftFlag ? resource.data.a : resource.data.b) == (request.resource.data.rightFlag ? request.resource.data.x : request.resource.data.y);`,
		`}`,
		// 2. Numbers: ordering (<, <=, >, >=) and arithmetic (+, -, *) on both sides of limits.
		`match /nums/{id} {`,
		`  allow get: if (resource.data.vip ? resource.data.score : 10) + 5 >= 15 && (resource.data.vip ? resource.data.score : 10) - 2 < 20;`,
		`  allow create: if 2 * (request.resource.data.doubled ? request.resource.data.base : 4) == request.resource.data.total;`,
		`  allow update: if (resource.data.useMax ? resource.data.hi : 10) > request.resource.data.val && request.resource.data.val <= (resource.data.useMax ? 100 : 12);`,
		`}`,
		// 3. Booleans: choice returning bool compared with ==, !=, negated, and used directly as a condition.
		`match /bools/{id} {`,
		`  allow get: if (resource.data.strict ? request.auth.token.verified : resource.data.open) == true;`,
		`  allow create: if (request.resource.data.strict ? request.auth.token.verified : request.resource.data.open);`,
		`  allow update: if !(request.resource.data.strict ? request.auth.token.verified : request.resource.data.open);`,
		`  allow delete: if !((resource.data.strict ? request.auth.token.verified : false) != true);`,
		`}`,
		// 4. Lists: in (string & int), hasAny, hasAll, hasOnly with [] and non-empty lists on either side.
		`match /lists/{id} {`,
		fmt.Sprintf(`  allow get: if '%s' in userRoles() || userRoles().hasAny(['%s']);`, roleEd, roleAdm),
		fmt.Sprintf(`  allow create: if (request.resource.data.custom ? request.resource.data.tags : ['%s']).hasAll(['%s']) && (request.resource.data.custom ? request.resource.data.tags : ['%s']).hasOnly(['%s', '%s']);`, tagA, tagA, tagA, tagA, tagB),
		fmt.Sprintf(`  allow update: if (request.resource.data.clear ? [] : request.resource.data.tags).hasOnly(['%s']) && !(request.resource.data.clear ? [] : request.resource.data.tags).hasAny(['%s']);`, tagA, tagB),
		fmt.Sprintf(`  allow delete: if '%s' in (resource.data.empty ? [] : resource.data.roles);`, roleEd),
		`}`,
		`match /listarg/{id} {`,
		fmt.Sprintf(`  allow get: if resource.data.tags1.hasOnly(resource.data.strict ? [] : ['%s']) && resource.data.tags1.hasAll(resource.data.need ? ['%s'] : []);`, tagA, tagA),
		`  allow create: if (request.resource.data.empty ? [] : request.resource.data.tags1).hasAll(request.resource.data.req);`,
		`  allow delete: if 7 in (resource.data.empty ? [] : resource.data.nums1);`,
		`}`,
		// 5. Maps: reading a field via dot and bracket, and key membership 'k' in map.
		`match /maps/{id} {`,
		`  allow get: if (resource.data.useAlt ? resource.data.alt : resource.data.primary).owner == request.auth.uid;`,
		`  allow update: if (request.resource.data.useNew ? request.resource.data : resource.data)['owner'] == request.auth.uid;`,
		`  allow delete: if 'owner' in (resource.data.useAlt ? resource.data.alt : resource.data.primary);`,
		`}`,
		// 6. Documents: choosing between get(p) and resource, and between request.resource and resource.
		`match /docpick/{id} {`,
		`  allow get: if (exists(/databases/$(database)/documents/over/$(id)) ? get(/databases/$(database)/documents/over/$(id)) : resource).data.owner == request.auth.uid;`,
		`  allow create, update: if (request.method == 'create' ? request.resource : resource).data.owner == request.auth.uid;`,
		`}`,
	)
	twoValuesWhole(t, res)

	docs := map[string]map[string]any{
		"over/d1": {"owner": aliceID},
	}
	eng.Loader = twoValuesLoader(res, docs)
	read := twoValuesReadFn(docs)

	aliceEd := user(aliceID, map[string]any{"role": roleEd, "roles": []any{roleEd}, "verified": true})
	bobVw := user(bobID, map[string]any{"role": roleVw, "roles": []any{roleVw}, "verified": false})
	aliceAdm := user(aliceID, map[string]any{"roles": []any{roleAdm}})
	aliceNoClaims := user(aliceID, map[string]any{})

	// Texts
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "texts/1", Old: map[string]any{"useClaim": true, "fallback": roleVw}}) {
		t.Error("texts get picking matching claim: want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "texts/1", Old: map[string]any{"useClaim": true, "fallback": roleEd}}) {
		t.Error("texts get picking non-matching claim: want false")
	}
	if !twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "texts/1", Old: map[string]any{"useClaim": false, "fallback": roleEd}}) {
		t.Error("texts get picking matching fallback: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceNoClaims, "delete", Op{Path: "texts/1", Old: map[string]any{"useClaim": false}}) {
		t.Error("texts delete picking literal != roleEd: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "texts/1", Old: map[string]any{"useClaim": true}}) {
		t.Error("texts delete picking roleEd != roleEd: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{
		Path: "texts/1",
		Old:  map[string]any{"leftFlag": true, "a": tagA, "b": tagB},
		Next: map[string]any{"rightFlag": false, "x": tagB, "y": tagA},
	}) {
		t.Error("texts update comparing two matching choices: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "update", Op{
		Path: "texts/1",
		Old:  map[string]any{"leftFlag": true, "a": tagA, "b": tagB},
		Next: map[string]any{"rightFlag": true, "x": tagB, "y": tagA},
	}) {
		t.Error("texts update comparing two differing choices: want false")
	}

	// Numbers: test exact limits (10+5==15, 9+5==14, 21-2==19, 22-2==20)
	for _, tc := range []struct {
		name string
		old  map[string]any
		want bool
	}{
		{"vip false uses default 10 (15>=15 && 8<20)", map[string]any{"vip": false}, true},
		{"vip true exact lower bound 10", map[string]any{"vip": true, "score": int64(10)}, true},
		{"vip true below lower bound 9", map[string]any{"vip": true, "score": int64(9)}, false},
		{"vip true exact upper bound 21", map[string]any{"vip": true, "score": int64(21)}, true},
		{"vip true at excluded upper bound 22", map[string]any{"vip": true, "score": int64(22)}, false},
	} {
		if got := twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "nums/1", Old: tc.old}); got != tc.want {
			t.Errorf("nums get (%s): got %v, want %v", tc.name, got, tc.want)
		}
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "nums/2", Next: map[string]any{"doubled": true, "base": int64(7), "total": int64(14)}}) {
		t.Error("nums create 2*7==14: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "nums/2", Next: map[string]any{"doubled": true, "base": int64(7), "total": int64(15)}}) {
		t.Error("nums create 2*7==15: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "nums/2", Next: map[string]any{"doubled": false, "total": int64(8)}}) {
		t.Error("nums create 2*4==8 with missing unpicked base: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "nums/1", Old: map[string]any{"useMax": false}, Next: map[string]any{"val": int64(9)}}) {
		t.Error("nums update 10 > 9 && 9 <= 12: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "nums/1", Old: map[string]any{"useMax": false}, Next: map[string]any{"val": int64(10)}}) {
		t.Error("nums update 10 > 10: want false")
	}

	// Booleans
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "bools/1", Old: map[string]any{"strict": true, "open": false}}) {
		t.Error("bools get strict=true verified=true: want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "bools/1", Old: map[string]any{"strict": true, "open": true}}) {
		t.Error("bools get strict=true verified=false: want false")
	}
	if !twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "bools/1", Old: map[string]any{"strict": false, "open": true}}) {
		t.Error("bools get strict=false open=true: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "bools/1", Next: map[string]any{"strict": true, "open": false}}) {
		t.Error("bools create direct choice strict=true verified=true: want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "create", Op{Path: "bools/1", Next: map[string]any{"strict": true, "open": true}}) {
		t.Error("bools create direct choice strict=true verified=false: want false")
	}
	if !twoValuesAsk(t, res, eng, bobVw, "update", Op{Path: "bools/1", Old: map[string]any{"x": 1}, Next: map[string]any{"strict": true, "open": true}}) {
		t.Error("bools update negated direct choice strict=true verified=false: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "bools/1", Old: map[string]any{"x": 1}, Next: map[string]any{"strict": true, "open": false}}) {
		t.Error("bools update negated direct choice strict=true verified=true: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "bools/1", Old: map[string]any{"strict": true}}) {
		t.Error("bools delete strict=true verified=true: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "bools/1", Old: map[string]any{"strict": false}}) {
		t.Error("bools delete strict=false picks false: want false")
	}

	// Lists
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "lists/1", Old: map[string]any{}}) {
		t.Error("lists get editor in roles(): want true")
	}
	if !twoValuesAsk(t, res, eng, aliceAdm, "get", Op{Path: "lists/1", Old: map[string]any{}}) {
		t.Error("lists get roles().hasAny([admin]): want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "lists/1", Old: map[string]any{}}) {
		t.Error("lists get viewer: want false")
	}
	if twoValuesAsk(t, res, eng, aliceNoClaims, "get", Op{Path: "lists/1", Old: map[string]any{}}) {
		t.Error("lists get no roles claim (picks []): want false")
	}
	if twoValuesAsk(t, res, eng, guest, "get", Op{Path: "lists/1", Old: map[string]any{}}) {
		t.Error("lists get guest (picks []): want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "lists/2", Next: map[string]any{"custom": false}}) {
		t.Error("lists create default [tagA]: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "lists/2", Next: map[string]any{"custom": true, "tags": []any{tagA, tagB}}}) {
		t.Error("lists create custom [tagA, tagB]: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "lists/2", Next: map[string]any{"custom": true, "tags": []any{tagB}}}) {
		t.Error("lists create custom missing tagA: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "lists/1", Old: map[string]any{"x": 1}, Next: map[string]any{"clear": true}}) {
		t.Error("lists update clear=true picks [] hasOnly([tagA]) && !hasAny([tagB]): want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "lists/1", Old: map[string]any{"x": 1}, Next: map[string]any{"clear": false, "tags": []any{tagA}}}) {
		t.Error("lists update clear=false tags=[tagA]: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "lists/1", Old: map[string]any{"x": 1}, Next: map[string]any{"clear": false, "tags": []any{tagA, tagB}}}) {
		t.Error("lists update clear=false tags=[tagA,tagB]: want false")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "lists/1", Old: map[string]any{"empty": true, "roles": []any{roleEd}}}) {
		t.Error("lists delete empty=true picks []: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "lists/1", Old: map[string]any{"empty": false, "roles": []any{roleEd}}}) {
		t.Error("lists delete empty=false picks roles: want true")
	}
	// List argument choices & empty list edge cases
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "listarg/1", Old: map[string]any{"strict": true, "need": false, "tags1": []any{}}}) {
		t.Error("listarg get [].hasOnly([]) && [].hasAll([]): want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "listarg/1", Old: map[string]any{"strict": true, "need": false, "tags1": []any{tagA}}}) {
		t.Error("listarg get [tagA].hasOnly([]): want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "listarg/1", Old: map[string]any{"strict": false, "need": true, "tags1": []any{tagA}}}) {
		t.Error("listarg get [tagA].hasOnly([tagA]) && hasAll([tagA]): want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "listarg/1", Next: map[string]any{"empty": true, "req": []any{}}}) {
		t.Error("listarg create [].hasAll([]): want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "listarg/1", Next: map[string]any{"empty": true, "req": []any{tagA}}}) {
		t.Error("listarg create [].hasAll([tagA]): want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "listarg/1", Old: map[string]any{"empty": false, "nums1": []any{int64(7)}}}) {
		t.Error("listarg delete 7 in [7]: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "listarg/1", Old: map[string]any{"empty": true, "nums1": []any{int64(7)}}}) {
		t.Error("listarg delete 7 in []: want false")
	}

	// Maps
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "maps/1", Old: map[string]any{
		"useAlt":  true,
		"alt":     map[string]any{"owner": aliceID},
		"primary": map[string]any{"owner": bobID},
	}}) {
		t.Error("maps get useAlt=true matching alt.owner: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "maps/1", Old: map[string]any{
		"useAlt":  false,
		"alt":     map[string]any{"owner": aliceID},
		"primary": map[string]any{"owner": bobID},
	}}) {
		t.Error("maps get useAlt=false primary.owner=bob: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{
		Path: "maps/1",
		Old:  map[string]any{"owner": bobID},
		Next: map[string]any{"useNew": true, "owner": aliceID},
	}) {
		t.Error("maps update bracket key useNew=true: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "maps/1", Old: map[string]any{
		"useAlt":  false,
		"primary": map[string]any{"owner": bobID},
	}}) {
		t.Error("maps delete 'owner' in primary: want true")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "maps/1", Old: map[string]any{
		"useAlt":  true,
		"alt":     map[string]any{"other": "x"},
		"primary": map[string]any{"owner": bobID},
	}}) {
		t.Error("maps delete 'owner' in alt without owner: want false")
	}

	// Documents (get(p) vs resource, request.resource vs resource)
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "docpick/d1", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("docpick get override exists owned by alice: want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "docpick/d1", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("docpick get override exists owned by alice, bob asks: want false")
	}
	if !twoValuesAsk(t, res, eng, bobVw, "get", Op{Path: "docpick/d2", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("docpick get no override, fallback resource owned by bob: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "docpick/d3", Next: map[string]any{"owner": aliceID}}) {
		t.Error("docpick create picks request.resource (resource is null): want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "create", Op{Path: "docpick/d3", Next: map[string]any{"owner": aliceID}}) {
		t.Error("docpick create non-owner: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "docpick/d3", Old: map[string]any{"owner": aliceID}, Next: map[string]any{"owner": bobID}}) {
		t.Error("docpick update picks stored resource owned by alice: want true")
	}
	if twoValuesAsk(t, res, eng, bobVw, "update", Op{Path: "docpick/d3", Old: map[string]any{"owner": aliceID}, Next: map[string]any{"owner": bobID}}) {
		t.Error("docpick update picks stored resource owned by alice, bob asks: want false")
	}
}

// TestTwoValuesNestedAndHelpers checks choice inside choice (in false branch,
// in true branch, and as the condition), helpers calling helpers that return
// choices, passing a choice result into further functions, and let bindings.
func TestTwoValuesNestedAndHelpers(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	bobID := twoValuesRand("bob_")
	roleAdm := twoValuesRand("adm_")
	roleEd := twoValuesRand("ed_")

	res, eng := twoValuesImport(t,
		`function baseRoles() {`,
		`  return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : [];`,
		`}`,
		`function effectiveRoles() {`,
		fmt.Sprintf(`  return request.auth != null && 'super' in request.auth.token && request.auth.token.super == true ? ['%s'] : baseRoles();`, roleAdm),
		`}`,
		fmt.Sprintf(`function canAct(rs) { return '%s' in rs || '%s' in rs; }`, roleAdm, roleEd),
		`function activeData(id) {`,
		`  return exists(/databases/$(database)/documents/cfg/$(id)) ? get(/databases/$(database)/documents/cfg/$(id)).data : resource.data;`,
		`}`,
		`function isOwnerOf(d) { return d.owner == request.auth.uid; }`,
		`function tieredLimit() {`,
		`  let base = resource.data.tier == 'gold' ? 100 : (resource.data.tier == 'silver' ? 50 : 10);`,
		`  return base;`,
		`}`,
		`match /nested/{id} {`,
		`  allow get: if canAct(effectiveRoles()) || isOwnerOf(activeData(id));`,
		`  allow create: if (request.resource.data.outer ? (request.resource.data.inner ? 'a' : 'b') : 'c') == request.resource.data.want;`,
		`  allow update: if ((resource.data.sel ? resource.data.flagA : resource.data.flagB) ? 'yes' : 'no') == request.resource.data.expect;`,
		`  allow delete: if request.auth.token.quota <= tieredLimit();`,
		`}`,
	)
	twoValuesWhole(t, res)

	docs := map[string]map[string]any{
		"cfg/n1": {"owner": aliceID},
	}
	eng.Loader = twoValuesLoader(res, docs)
	read := twoValuesReadFn(docs)

	aliceSuper := user(aliceID, map[string]any{"super": true, "quota": int64(50)})
	aliceEd := user(aliceID, map[string]any{"roles": []any{roleEd}, "quota": int64(10)})
	bobNone := user(bobID, map[string]any{"quota": int64(11)})
	bobHigh := user(bobID, map[string]any{"quota": int64(100)})

	// Helper-in-helper & choice passed to another helper
	if !twoValuesAsk(t, res, eng, aliceSuper, "get", Op{Path: "nested/n2", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get super=true overrides roles: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "nested/n2", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get baseRoles has editor: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "get", Op{Path: "nested/n1", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get activeData from cfg/n1 owned by alice: want true")
	}
	if twoValuesAsk(t, res, eng, bobNone, "get", Op{Path: "nested/n1", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get cfg/n1 overrides bob owner: want false")
	}
	if !twoValuesAsk(t, res, eng, bobNone, "get", Op{Path: "nested/n2", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get no cfg/n2 falls back to resource owned by bob: want true")
	}
	if twoValuesAsk(t, res, eng, guest, "get", Op{Path: "nested/n2", Old: map[string]any{"owner": bobID}, Read: read}) {
		t.Error("nested get guest: want false")
	}

	// Choice in true branch (including outer=false skipping missing inner!)
	for _, tc := range []struct {
		name string
		next map[string]any
		want bool
	}{
		{"outer=true inner=true -> a", map[string]any{"outer": true, "inner": true, "want": "a"}, true},
		{"outer=true inner=false -> b", map[string]any{"outer": true, "inner": false, "want": "b"}, true},
		{"outer=true inner=false != a", map[string]any{"outer": true, "inner": false, "want": "a"}, false},
		{"outer=false skips missing inner -> c", map[string]any{"outer": false, "want": "c"}, true},
		{"outer=true missing inner errors", map[string]any{"outer": true, "want": "b"}, false},
	} {
		if got := twoValuesAsk(t, res, eng, aliceEd, "create", Op{Path: "nested/c1", Next: tc.next}); got != tc.want {
			t.Errorf("create (%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Choice as condition of another choice
	for _, tc := range []struct {
		name   string
		old    map[string]any
		expect string
		want   bool
	}{
		{"sel=true flagA=true -> yes (flagB missing)", map[string]any{"sel": true, "flagA": true}, "yes", true},
		{"sel=true flagA=false -> no", map[string]any{"sel": true, "flagA": false}, "no", true},
		{"sel=false flagB=true -> yes (flagA missing)", map[string]any{"sel": false, "flagB": true}, "yes", true},
		{"sel=false flagB=false -> no", map[string]any{"sel": false, "flagB": false}, "no", true},
		{"sel=true flagA missing errors", map[string]any{"sel": true, "flagB": true}, "no", false},
	} {
		if got := twoValuesAsk(t, res, eng, aliceEd, "update", Op{Path: "nested/u1", Old: tc.old, Next: map[string]any{"expect": tc.expect}}); got != tc.want {
			t.Errorf("update (%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// Chained choice in false branch via let binding (gold=100, silver=50, else=10)
	if !twoValuesAsk(t, res, eng, bobHigh, "delete", Op{Path: "nested/d1", Old: map[string]any{"tier": "gold"}}) {
		t.Error("delete gold quota=100 <= 100: want true")
	}
	if twoValuesAsk(t, res, eng, bobHigh, "delete", Op{Path: "nested/d1", Old: map[string]any{"tier": "silver"}}) {
		t.Error("delete silver quota=100 <= 50: want false")
	}
	if !twoValuesAsk(t, res, eng, aliceSuper, "delete", Op{Path: "nested/d1", Old: map[string]any{"tier": "silver"}}) {
		t.Error("delete silver quota=50 <= 50: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "nested/d1", Old: map[string]any{"tier": "bronze"}}) {
		t.Error("delete bronze quota=10 <= 10: want true")
	}
	if twoValuesAsk(t, res, eng, bobNone, "delete", Op{Path: "nested/d1", Old: map[string]any{"tier": "bronze"}}) {
		t.Error("delete bronze quota=11 <= 10: want false")
	}
	if twoValuesAsk(t, res, eng, aliceEd, "delete", Op{Path: "nested/d1", Old: map[string]any{}}) {
		t.Error("delete missing tier (condition errors): want false")
	}
}

// TestTwoValuesShortCircuitAndErrors checks that only the picked side counts:
// an unreadable unpicked side does not hurt, an unreadable picked side says no
// for ==, !=, and !, and an undecidable condition says no for ==, !=, and !,
// while || siblings still allow.
func TestTwoValuesShortCircuitAndErrors(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	secret := twoValuesRand("sec_")
	pubVal := twoValuesRand("pub_")

	res, eng := twoValuesImport(t,
		// Unpicked side unreadable (missing claim / guest / missing get doc / missing resource on create).
		`match /unpicked/{id} {`,
		fmt.Sprintf(`  allow get: if (request.auth != null && request.auth.token.vip == true ? request.auth.token.secret : '%s') == '%s';`, pubVal, pubVal),
		`  allow create: if (resource == null ? request.resource.data.owner : resource.data.owner) == request.auth.uid;`,
		`  allow update: if (exists(/databases/$(database)/documents/miss/$(id)) ? get(/databases/$(database)/documents/miss/$(id)).data.owner : resource.data.owner) == request.auth.uid;`,
		`}`,
		// Picked side unreadable: ==, !=, and ! must all say no.
		fmt.Sprintf(`match /picked_eq/{id} { allow get: if (resource.data.pick ? request.auth.token.missing : '%s') == '%s'; }`, pubVal, secret),
		fmt.Sprintf(`match /picked_ne/{id} { allow get: if (resource.data.pick ? request.auth.token.missing : '%s') != '%s'; }`, pubVal, secret),
		fmt.Sprintf(`match /picked_not/{id} { allow get: if !((resource.data.pick ? request.auth.token.missing : '%s') == '%s'); }`, pubVal, secret),
		`match /picked_arith/{id} { allow get: if (resource.data.pick ? resource.data.n : 0) + 1 > 0; }`,
		`match /picked_not_arith/{id} { allow get: if !((resource.data.pick ? resource.data.n : 0) + 1 > 0); }`,
		`match /picked_or/{id} { allow get: if ((resource.data.pick ? request.auth.token.missing : 'x') == 'x') || resource.data.open == true; }`,
		// Condition undecidable (missing claim, guest, non-bool claim, missing doc field): ==, !=, and ! all say no.
		fmt.Sprintf(`match /cond_eq_a/{id} { allow get: if (request.auth.token.flag ? '%s' : '%s') == '%s'; }`, secret, pubVal, secret),
		fmt.Sprintf(`match /cond_eq_b/{id} { allow get: if (request.auth.token.flag ? '%s' : '%s') == '%s'; }`, secret, pubVal, pubVal),
		fmt.Sprintf(`match /cond_ne/{id} { allow get: if (request.auth.token.flag ? '%s' : '%s') != 'other'; }`, secret, pubVal),
		fmt.Sprintf(`match /cond_not/{id} { allow get: if !((request.auth.token.flag ? '%s' : '%s') == '%s'); }`, secret, pubVal, secret),
		fmt.Sprintf(`match /cond_or/{id} { allow get: if ((request.auth.token.flag ? '%s' : '%s') == '%s') || resource.data.open == true; }`, secret, pubVal, secret),
		`match /doc_cond_ne/{id} { allow get: if (resource.data.active ? 'a' : 'b') != 'c'; }`,
		`match /doc_cond_not/{id} { allow get: if !((resource.data.active ? 'a' : 'b') == 'a'); }`,
	)
	twoValuesWhole(t, res)

	alice := user(aliceID, map[string]any{"vip": false})
	aliceMissingFlag := user(aliceID, map[string]any{})
	aliceBadFlagStr := user(aliceID, map[string]any{"flag": "yes"})
	aliceBadFlagNum := user(aliceID, map[string]any{"flag": int64(1)})
	aliceBadFlagNull := user(aliceID, map[string]any{"flag": nil})
	aliceFlagTrue := user(aliceID, map[string]any{"flag": true})
	aliceFlagFalse := user(aliceID, map[string]any{"flag": false})
	aliceHasMissing := user(aliceID, map[string]any{"missing": pubVal})

	// 1. Unpicked side unreadable does NOT fail.
	if !twoValuesAsk(t, res, eng, guest, "get", Op{Path: "unpicked/1", Old: map[string]any{}}) {
		t.Error("unpicked get as guest should pick pubVal and allow")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "unpicked/1", Old: map[string]any{}}) {
		t.Error("unpicked get with vip=false and missing secret claim should pick pubVal and allow")
	}
	if !twoValuesAsk(t, res, eng, alice, "create", Op{Path: "unpicked/2", Next: map[string]any{"owner": aliceID}}) {
		t.Error("unpicked create with resource==null should pick request.resource.data.owner and allow")
	}
	if !twoValuesAsk(t, res, eng, alice, "update", Op{
		Path: "unpicked/1",
		Old:  map[string]any{"owner": aliceID},
		Next: map[string]any{"owner": aliceID},
		Read: twoValuesReadFn(map[string]map[string]any{}),
	}) {
		t.Error("unpicked update with missing lookup doc should fall back to resource.data.owner")
	}

	// 2. Picked side unreadable -> false for ==, !=, and ! (and true when false branch is picked or value is present).
	for _, coll := range []string{"picked_eq", "picked_ne", "picked_not"} {
		if twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: coll + "/1", Old: map[string]any{"pick": true}}) {
			t.Errorf("%s with pick=true and missing claim: got true, want false", coll)
		}
	}
	// Sanity: when pick=false (literal pubVal != secret), picked_ne and picked_not ARE true, picked_eq is false.
	if twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: "picked_eq/1", Old: map[string]any{"pick": false}}) {
		t.Error("picked_eq pick=false (pubVal == secret): want false")
	}
	if !twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: "picked_ne/1", Old: map[string]any{"pick": false}}) {
		t.Error("picked_ne pick=false (pubVal != secret): want true")
	}
	if !twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: "picked_not/1", Old: map[string]any{"pick": false}}) {
		t.Error("picked_not pick=false (!(pubVal == secret)): want true")
	}
	if !twoValuesAsk(t, res, eng, aliceHasMissing, "get", Op{Path: "picked_ne/1", Old: map[string]any{"pick": true}}) {
		t.Error("picked_ne pick=true with claim present (pubVal != secret): want true")
	}
	// Arithmetic on unreadable picked side: both normal and negated must be false.
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "picked_arith/1", Old: map[string]any{"pick": true}}) {
		t.Error("picked_arith pick=true missing n: want false")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "picked_not_arith/1", Old: map[string]any{"pick": true}}) {
		t.Error("picked_not_arith pick=true missing n: want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "picked_arith/1", Old: map[string]any{"pick": false}}) {
		t.Error("picked_arith pick=false (0+1>0): want true")
	}
	// || sibling still allows when picked side errors.
	if !twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: "picked_or/1", Old: map[string]any{"pick": true, "open": true}}) {
		t.Error("picked_or with open=true: want true")
	}
	if twoValuesAsk(t, res, eng, aliceMissingFlag, "get", Op{Path: "picked_or/1", Old: map[string]any{"pick": true, "open": false}}) {
		t.Error("picked_or with open=false: want false")
	}

	// 3. Condition undecidable -> false for ==, !=, and !; || sibling still allows.
	for _, who := range []struct {
		name string
		ref  rules.Ref
	}{
		{"guest", guest},
		{"missing flag claim", aliceMissingFlag},
		{"string flag claim", aliceBadFlagStr},
		{"number flag claim", aliceBadFlagNum},
		{"null flag claim", aliceBadFlagNull},
	} {
		for _, coll := range []string{"cond_eq_a", "cond_eq_b", "cond_ne", "cond_not"} {
			if twoValuesAsk(t, res, eng, who.ref, "get", Op{Path: coll + "/1", Old: map[string]any{}}) {
				t.Errorf("%s (%s): got true, want false", coll, who.name)
			}
		}
		if !twoValuesAsk(t, res, eng, who.ref, "get", Op{Path: "cond_or/1", Old: map[string]any{"open": true}}) {
			t.Errorf("cond_or (%s, open=true): want true", who.name)
		}
		if twoValuesAsk(t, res, eng, who.ref, "get", Op{Path: "cond_or/1", Old: map[string]any{"open": false}}) {
			t.Errorf("cond_or (%s, open=false): want false", who.name)
		}
	}
	// Sanity: valid bool condition works on both sides.
	if !twoValuesAsk(t, res, eng, aliceFlagTrue, "get", Op{Path: "cond_eq_a/1", Old: map[string]any{}}) {
		t.Error("cond_eq_a flag=true: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceFlagFalse, "get", Op{Path: "cond_eq_b/1", Old: map[string]any{}}) {
		t.Error("cond_eq_b flag=false: want true")
	}
	if !twoValuesAsk(t, res, eng, aliceFlagFalse, "get", Op{Path: "cond_not/1", Old: map[string]any{}}) {
		t.Error("cond_not flag=false: want true")
	}
	// Undecidable document condition (missing, string, null).
	for _, doc := range []map[string]any{{}, {"active": "yes"}, {"active": nil}, {"active": int64(1)}} {
		if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "doc_cond_ne/1", Old: doc}) {
			t.Errorf("doc_cond_ne (%v): got true, want false", doc)
		}
		if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "doc_cond_not/1", Old: doc}) {
			t.Errorf("doc_cond_not (%v): got true, want false", doc)
		}
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "doc_cond_ne/1", Old: map[string]any{"active": true}}) {
		t.Error("doc_cond_ne active=true: want true")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "doc_cond_not/1", Old: map[string]any{"active": false}}) {
		t.Error("doc_cond_not active=false: want true")
	}
}

// TestTwoValuesMixedKindsAndUntranslatable checks Firestore answers when the
// two sides of a choice have different kinds (== false, != true, ordering/in/
// hasAny/field-read error on the wrong kind), and checks that an untranslatable
// use is reported with its line and not counted as translated.
func TestTwoValuesMixedKindsAndUntranslatable(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	okWord := twoValuesRand("ok_")
	roleEd := twoValuesRand("ed_")
	alice := user(aliceID, nil)

	res, eng := twoValuesImport(t,
		// Text vs number with ==, !=, and !
		fmt.Sprintf(`match /mix_eq/{id} { allow get: if (resource.data.useText ? resource.data.tag : 42) == '%s'; }`, okWord),
		fmt.Sprintf(`match /mix_ne/{id} { allow get: if (resource.data.useText ? resource.data.tag : 42) != '%s'; }`, okWord),
		fmt.Sprintf(`match /mix_not_eq/{id} { allow get: if !((resource.data.useText ? resource.data.tag : 42) == '%s'); }`, okWord),
		// Number vs text with ordering (>): text > 5 is an error in Firestore -> false even under !.
		`match /mix_ord/{id} { allow get: if (resource.data.useNum ? resource.data.score : 'none') > 5; }`,
		`match /mix_not_ord/{id} { allow get: if !((resource.data.useNum ? resource.data.score : 'none') > 5); }`,
		// List vs text with in and hasAny: 'ed' in 'none' and 'none'.hasAny(...) error -> false even under !.
		fmt.Sprintf(`match /mix_in/{id} { allow get: if '%s' in (resource.data.useList ? resource.data.roles : 'none'); }`, roleEd),
		fmt.Sprintf(`match /mix_not_in/{id} { allow get: if !('%s' in (resource.data.useList ? resource.data.roles : 'none')); }`, roleEd),
		fmt.Sprintf(`match /mix_has/{id} { allow get: if (resource.data.useList ? resource.data.roles : 'none').hasAny(['%s']); }`, roleEd),
		fmt.Sprintf(`match /mix_not_has/{id} { allow get: if !((resource.data.useList ? resource.data.roles : 'none').hasAny(['%s'])); }`, roleEd),
		// Bool vs text with == and !=.
		`match /mix_bool_eq/{id} { allow get: if (resource.data.useBool ? true : 'yes') == true; }`,
		`match /mix_bool_ne/{id} { allow get: if (resource.data.useBool ? true : 'yes') != true; }`,
		// Mixed-kind != where the other operand is unreadable must still fail closed.
		`match /mix_ne_err/{id} { allow get: if (resource.data.useText ? resource.data.tag : 42) != request.auth.token.missing; }`,
		// Map vs text with field access: 'none'.owner errors -> false for == and !=.
		`match /mix_map_eq/{id} { allow get: if (resource.data.useMap ? resource.data.meta : 'none').owner == request.auth.uid; }`,
		`match /mix_map_ne/{id} { allow get: if (resource.data.useMap ? resource.data.meta : 'none').owner != request.auth.uid; }`,
	)
	twoValuesWhole(t, res)

	// Text vs number
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_eq/1", Old: map[string]any{"useText": true, "tag": okWord}}) {
		t.Error("mix_eq useText=true matching: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_eq/1", Old: map[string]any{"useText": false}}) {
		t.Error("mix_eq useText=false (42 == okWord): want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_ne/1", Old: map[string]any{"useText": false}}) {
		t.Error("mix_ne useText=false (42 != okWord): want true")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_not_eq/1", Old: map[string]any{"useText": false}}) {
		t.Error("mix_not_eq useText=false (!(42 == okWord)): want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_ne/1", Old: map[string]any{"useText": true}}) {
		t.Error("mix_ne useText=true missing tag: want false")
	}

	// Number vs text with ordering
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_ord/1", Old: map[string]any{"useNum": true, "score": int64(10)}}) {
		t.Error("mix_ord useNum=true score=10: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_ord/1", Old: map[string]any{"useNum": false}}) {
		t.Error("mix_ord useNum=false ('none' > 5): want false")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_not_ord/1", Old: map[string]any{"useNum": false}}) {
		t.Error("mix_not_ord useNum=false (!('none' > 5)): want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_not_ord/1", Old: map[string]any{"useNum": true, "score": int64(3)}}) {
		t.Error("mix_not_ord useNum=true score=3: want true")
	}

	// List vs text with in / hasAny
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_in/1", Old: map[string]any{"useList": true, "roles": []any{roleEd}}}) {
		t.Error("mix_in useList=true matching: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_in/1", Old: map[string]any{"useList": false}}) {
		t.Error("mix_in useList=false ('ed' in 'none'): want false")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_not_in/1", Old: map[string]any{"useList": false}}) {
		t.Error("mix_not_in useList=false (!('ed' in 'none')): want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_has/1", Old: map[string]any{"useList": true, "roles": []any{roleEd}}}) {
		t.Error("mix_has useList=true matching: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_has/1", Old: map[string]any{"useList": false}}) {
		t.Error("mix_has useList=false ('none'.hasAny(...)): want false")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_not_has/1", Old: map[string]any{"useList": false}}) {
		t.Error("mix_not_has useList=false: want false")
	}

	// Bool vs text
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_bool_eq/1", Old: map[string]any{"useBool": true}}) {
		t.Error("mix_bool_eq useBool=true: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_bool_eq/1", Old: map[string]any{"useBool": false}}) {
		t.Error("mix_bool_eq useBool=false ('yes' == true): want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_bool_ne/1", Old: map[string]any{"useBool": false}}) {
		t.Error("mix_bool_ne useBool=false ('yes' != true): want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_ne_err/1", Old: map[string]any{"useText": false}}) {
		t.Error("mix_ne_err (42 != missing claim): want false")
	}
	if !twoValuesAsk(t, res, eng, user(aliceID, map[string]any{"missing": okWord}), "get", Op{Path: "mix_ne_err/1", Old: map[string]any{"useText": false}}) {
		t.Error("mix_ne_err (42 != present string claim): want true")
	}

	// Map vs text
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_map_eq/1", Old: map[string]any{"useMap": true, "meta": map[string]any{"owner": aliceID}}}) {
		t.Error("mix_map_eq useMap=true owner=alice: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_map_eq/1", Old: map[string]any{"useMap": false}}) {
		t.Error("mix_map_eq useMap=false ('none'.owner == uid): want false")
	}
	if twoValuesAsk(t, res, eng, alice, "get", Op{Path: "mix_map_ne/1", Old: map[string]any{"useMap": false}}) {
		t.Error("mix_map_ne useMap=false ('none'.owner != uid): want false")
	}

	// Untranslatable use inside a choice: division `/` is not translated.
	// Line 4 is valid, line 5 uses division on a choice result and must be dropped & reported with line 5.
	resBad, engBad := twoValuesImport(t,
		fmt.Sprintf(`match /good/{id} { allow get: if (resource.data.ok ? '%s' : 'no') == '%s'; }`, okWord, okWord),
		`match /bad/{id} { allow get: if (resource.data.ok ? resource.data.x : resource.data.y) / 2 == 1; }`,
	)
	if resBad.Report.Translated != 1 || resBad.Report.Dropped != 1 {
		t.Fatalf("expected 1 translated and 1 dropped, got translated=%d partial=%d dropped=%d\n%s",
			resBad.Report.Translated, resBad.Report.Partial, resBad.Report.Dropped, resBad.Report.Markdown())
	}
	foundLine := false
	for _, iss := range resBad.Report.Issues {
		if iss.Line == 5 {
			foundLine = true
		}
	}
	if !foundLine {
		t.Errorf("expected issue on line 5, got %+v", resBad.Report.Issues)
	}
	if !twoValuesAsk(t, resBad, engBad, alice, "get", Op{Path: "good/1", Old: map[string]any{"ok": true}}) {
		t.Error("sibling good rule should still allow")
	}
	if twoValuesAsk(t, resBad, engBad, alice, "get", Op{Path: "bad/1", Old: map[string]any{"ok": true, "x": int64(2), "y": int64(2)}}) {
		t.Error("dropped bad rule must fail closed")
	}
}

func twoValuesMatchesFilter(doc map[string]any, f *rules.Filter) bool {
	if f == nil {
		return true
	}
	if f.Const != nil {
		return *f.Const
	}
	if len(f.And) > 0 {
		for i := range f.And {
			if !twoValuesMatchesFilter(doc, &f.And[i]) {
				return false
			}
		}
		return true
	}
	if len(f.Or) > 0 {
		for i := range f.Or {
			if twoValuesMatchesFilter(doc, &f.Or[i]) {
				return true
			}
		}
		return false
	}
	if f.Not != nil {
		return !twoValuesMatchesFilter(doc, f.Not)
	}
	switch f.Op {
	case "has":
		_, ok := doc[f.Field]
		return ok
	case "==":
		v, ok := doc[f.Field]
		return ok && twoValuesEqual(v, f.Value)
	case "!=":
		v, ok := doc[f.Field]
		return ok && !twoValuesEqual(v, f.Value)
	case "in":
		v, ok := doc[f.Field]
		if !ok {
			return false
		}
		list, ok := f.Value.([]any)
		if !ok {
			return false
		}
		for _, e := range list {
			if twoValuesEqual(v, e) {
				return true
			}
		}
		return false
	case "contains":
		v, ok := doc[f.Field]
		if !ok {
			return false
		}
		list, ok := v.([]any)
		if !ok {
			return false
		}
		for _, e := range list {
			if twoValuesEqual(e, f.Value) {
				return true
			}
		}
		return false
	case "<", "<=", ">", ">=":
		v, ok := doc[f.Field]
		if !ok {
			return false
		}
		a, ok1 := twoValuesFloat(v)
		b, ok2 := twoValuesFloat(f.Value)
		if !ok1 || !ok2 {
			return false
		}
		switch f.Op {
		case "<":
			return a < b
		case "<=":
			return a <= b
		case ">":
			return a > b
		case ">=":
			return a >= b
		}
	}
	return false
}

func twoValuesPlanMatches(doc map[string]any, plan rules.Plan) bool {
	switch plan.Outcome {
	case rules.PlanDenyAll:
		return false
	case rules.PlanAllowAll:
		return true
	case rules.PlanConditional:
		for _, f := range plan.Forbids {
			if f.Filter == nil || twoValuesMatchesFilter(doc, f.Filter) {
				return false
			}
		}
		for _, p := range plan.Permits {
			if p.Filter != nil && twoValuesMatchesFilter(doc, p.Filter) {
				return true
			}
		}
		return false
	}
	return false
}

func twoValuesFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func twoValuesEqual(a, b any) bool {
	if fa, ok1 := twoValuesFloat(a); ok1 {
		if fb, ok2 := twoValuesFloat(b); ok2 {
			return fa == fb
		}
	}
	return reflect.DeepEqual(a, b)
}

// TestTwoValuesListQuery checks that list queries whose rule chooses by the
// stored document (or by caller claims) never leak documents refused by the
// rule, or are refused outright.
func TestTwoValuesListQuery(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	bobID := twoValuesRand("bob_")
	roleEd := twoValuesRand("ed_")
	roleVw := twoValuesRand("vw_")

	res, eng := twoValuesImport(t,
		`function roles() { return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : []; }`,
		`match /bydoc/{id} {`,
		`  allow get, list: if (resource.data.shared == true ? resource.data.team : resource.data.owner) == request.auth.uid;`,
		`}`,
		`match /bybool/{id} {`,
		`  allow get, list: if (resource.data.shared ? resource.data.team : resource.data.owner) == request.auth.uid;`,
		`}`,
		`match /bylist/{id} {`,
		fmt.Sprintf(`  allow get, list: if '%s' in (resource.data.restricted == true ? resource.data.editors : ['%s', '%s']);`, roleEd, roleVw, roleEd),
		`}`,
		`match /bynum/{id} {`,
		`  allow get, list: if (resource.data.pro == true ? resource.data.proLimit : 10) >= 20;`,
		`}`,
		`match /byclaim/{id} {`,
		`  allow get, list: if resource.data.owner == (request.auth != null && request.auth.token.actingAs != null ? request.auth.token.actingAs : request.auth.uid);`,
		`}`,
		`match /byrole/{id} {`,
		fmt.Sprintf(`  allow get, list: if '%s' in roles();`, roleEd),
		`}`,
	)
	twoValuesWhole(t, res)

	alice := user(aliceID, map[string]any{"roles": []any{roleEd}})
	aliceActingBob := user(aliceID, map[string]any{"actingAs": bobID, "roles": []any{roleVw}})
	bobNoRole := user(bobID, map[string]any{})

	checkPlan := func(coll string, who rules.Ref, cands map[string]map[string]any, wantAllowedIDs []string) {
		t.Helper()
		var op Op
		if who.Type == "User" {
			op.UID, _ = who.Properties["uid"].(string)
			op.Token, _ = who.Properties["token"].(map[string]any)
			who = twoValuesShapeUser(res.Manifest, who, op.Token)
		}
		typ, rctx, err := res.Manifest.ListAs(coll, op)
		if err != nil {
			t.Fatalf("ListAs(%s): %v", coll, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		plan, err := eng.Plan(ctx, rules.PlanRequest{
			Subject:      who,
			Action:       "list",
			ResourceType: typ,
			Context:      rctx,
		})
		if err != nil {
			t.Fatalf("Plan(%s): %v", coll, err)
		}
		if plan.Outcome == rules.PlanDenyAll {
			return // Refusing the list query is explicitly allowed.
		}
		for id, doc := range cands {
			allowed := slices.Contains(wantAllowedIDs, id)
			listOK := twoValuesAsk(t, res, eng, who, "list", Op{Path: coll + "/" + id, Old: doc})
			if listOK && !allowed {
				t.Errorf("list eval %s/%s allowed disallowed doc %v", coll, id, doc)
			}
			if twoValuesPlanMatches(doc, plan) && listOK && !allowed {
				t.Errorf("list query %s leaked disallowed doc %q (%v); plan=%+v", coll, id, doc, plan)
			}
		}
	}

	bydocCands := map[string]map[string]any{
		"mine_private":  {"shared": false, "owner": aliceID, "team": bobID},
		"bobs_private":  {"shared": false, "owner": bobID, "team": aliceID},
		"shared_to_me":  {"shared": true, "owner": bobID, "team": aliceID},
		"shared_to_bob": {"shared": true, "owner": aliceID, "team": bobID},
		"missing_flag":  {"owner": aliceID, "team": aliceID},
		"missing_team":  {"shared": true, "owner": aliceID},
		"missing_owner": {"shared": false, "team": aliceID},
		"bad_flag_str":  {"shared": "true", "owner": aliceID, "team": aliceID},
	}
	// In Firestore, "true" == true is false (picks owner), so bad_flag_str is allowed on bydoc,
	// whereas bare boolean condition (bybool) errors on "true" and denies bad_flag_str.
	checkPlan("bydoc", alice, bydocCands, []string{"mine_private", "shared_to_me", "bad_flag_str"})
	checkPlan("bydoc", guest, bydocCands, nil)
	checkPlan("bybool", alice, bydocCands, []string{"mine_private", "shared_to_me"})
	checkPlan("bybool", guest, bydocCands, nil)

	bylistCands := map[string]map[string]any{
		"unrestricted":       {"restricted": false, "editors": []any{roleVw}},
		"restricted_allowed": {"restricted": true, "editors": []any{roleEd}},
		"restricted_denied":  {"restricted": true, "editors": []any{roleVw}},
		"restricted_missing": {"restricted": true},
		"flag_missing":       {"editors": []any{roleEd}},
	}
	checkPlan("bylist", alice, bylistCands, []string{"unrestricted", "restricted_allowed"})

	bynumCands := map[string]map[string]any{
		"pro_high":    {"pro": true, "proLimit": int64(25)},
		"pro_exact":   {"pro": true, "proLimit": int64(20)},
		"pro_low":     {"pro": true, "proLimit": int64(19)},
		"pro_missing": {"pro": true},
		"free":        {"pro": false, "proLimit": int64(50)},
		"no_flag":     {"proLimit": int64(50)},
	}
	checkPlan("bynum", alice, bynumCands, []string{"pro_high", "pro_exact"})

	byclaimCands := map[string]map[string]any{
		"alice_doc": {"owner": aliceID},
		"bob_doc":   {"owner": bobID},
		"no_owner":  {},
	}
	checkPlan("byclaim", alice, byclaimCands, []string{"alice_doc"})
	checkPlan("byclaim", aliceActingBob, byclaimCands, []string{"bob_doc"})
	checkPlan("byclaim", guest, byclaimCands, nil)

	byroleCands := map[string]map[string]any{
		"a1": {"title": "one"},
	}
	checkPlan("byrole", alice, byroleCands, []string{"a1"})
	checkPlan("byrole", bobNoRole, byroleCands, nil)
	checkPlan("byrole", guest, byroleCands, nil)
}

// TestTwoValuesUnchangedRules checks that existing boolean ternaries,
// conditional-or-null choices, and non-ternary rules keep their exact answers
// alongside the new value choices.
func TestTwoValuesUnchangedRules(t *testing.T) {
	aliceID := twoValuesRand("alice_")
	bobID := twoValuesRand("bob_")
	roleEd := twoValuesRand("ed_")

	res, eng := twoValuesImport(t,
		// New value-choice rule so this test fails on the base commit.
		fmt.Sprintf(`match /newchoice/{id} { allow get: if (resource.data.useClaim ? request.auth.token.role : 'guest') == '%s'; }`, roleEd),
		// Existing boolean ternary.
		`match /booltern/{id} { allow get: if request.auth != null ? resource.data.owner == request.auth.uid : resource.data.public == true; }`,
		// Existing conditional-or-null helper.
		`function maybeBoss() { return request.auth != null ? request.auth.token.boss : null; }`,
		`match /nullchoice/{id} { allow get: if maybeBoss() != null && maybeBoss() == true; }`,
		// Existing plain rules (membership, ordering, arithmetic, map.get default).
		`match /plain/{id} {`,
		`  allow get: if resource.data.owner == request.auth.uid || resource.data.get('status', 'draft') == 'published';`,
		`  allow create: if request.resource.data.keys().hasOnly(['owner', 'score']) && request.resource.data.score + 1 >= 2;`,
		`}`,
	)
	twoValuesWhole(t, res)

	alice := user(aliceID, map[string]any{"role": roleEd, "boss": true})
	bobNotBoss := user(bobID, map[string]any{"boss": false})
	bobNoBoss := user(bobID, map[string]any{})

	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "newchoice/1", Old: map[string]any{"useClaim": true}}) {
		t.Error("newchoice matching claim: want true")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "booltern/1", Old: map[string]any{"owner": aliceID, "public": false}}) {
		t.Error("booltern signed-in owner: want true")
	}
	if twoValuesAsk(t, res, eng, bobNotBoss, "get", Op{Path: "booltern/1", Old: map[string]any{"owner": aliceID, "public": true}}) {
		t.Error("booltern signed-in non-owner: want false")
	}
	if !twoValuesAsk(t, res, eng, guest, "get", Op{Path: "booltern/1", Old: map[string]any{"owner": aliceID, "public": true}}) {
		t.Error("booltern guest public=true: want true")
	}
	if twoValuesAsk(t, res, eng, guest, "get", Op{Path: "booltern/1", Old: map[string]any{"owner": aliceID, "public": false}}) {
		t.Error("booltern guest public=false: want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "get", Op{Path: "nullchoice/1", Old: map[string]any{}}) {
		t.Error("nullchoice boss=true: want true")
	}
	if twoValuesAsk(t, res, eng, bobNotBoss, "get", Op{Path: "nullchoice/1", Old: map[string]any{}}) {
		t.Error("nullchoice boss=false: want false")
	}
	if twoValuesAsk(t, res, eng, bobNoBoss, "get", Op{Path: "nullchoice/1", Old: map[string]any{}}) {
		t.Error("nullchoice missing boss: want false")
	}
	if twoValuesAsk(t, res, eng, guest, "get", Op{Path: "nullchoice/1", Old: map[string]any{}}) {
		t.Error("nullchoice guest: want false")
	}
	if !twoValuesAsk(t, res, eng, bobNoBoss, "get", Op{Path: "plain/1", Old: map[string]any{"owner": aliceID, "status": "published"}}) {
		t.Error("plain published: want true")
	}
	if twoValuesAsk(t, res, eng, bobNoBoss, "get", Op{Path: "plain/1", Old: map[string]any{"owner": aliceID}}) {
		t.Error("plain default draft: want false")
	}
	if !twoValuesAsk(t, res, eng, alice, "create", Op{Path: "plain/2", Next: map[string]any{"owner": aliceID, "score": int64(1)}}) {
		t.Error("plain create score=1: want true")
	}
	if twoValuesAsk(t, res, eng, alice, "create", Op{Path: "plain/2", Next: map[string]any{"owner": aliceID, "score": int64(0)}}) {
		t.Error("plain create score=0: want false")
	}
}
