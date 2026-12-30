package firestore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// giveMissingDefaultLoader serves looked-up documents from memory, matching
// ruledata.Loader and dataapi's caseLoader.
type giveMissingDefaultLoader struct {
	collections map[string]string
	docs        map[string]map[string]any
	docTypes    map[string]map[string]string
}

func (l giveMissingDefaultLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.collections[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	path := coll + "/" + string(uid.ID)
	doc, ok := l.docs[path]
	if !ok || doc == nil {
		return nil, nil
	}
	attrs := doc
	if l.docTypes != nil && len(l.docTypes[path]) > 0 {
		attrs = rules.WithDoubles(doc, l.docTypes[path])
	}
	return &rules.Loaded{
		Attrs:   attrs,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

type giveMissingDefaultEnv struct {
	t   *testing.T
	src string
	res *firestore.Result
	eng *rules.Engine
}

func giveMissingDefaultImport(t *testing.T, body string, wantAll bool) *giveMissingDefaultEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\nschema:\n%s\npolicies:\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	res.Manifest = m
	if wantAll {
		if r := res.Report; r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
			t.Fatalf("expected all %d allows to translate cleanly; report = %+v\n%s\nsource:\n%s",
				r.Allows, r, r.Markdown(), src)
		}
	}
	return &giveMissingDefaultEnv{t: t, src: src, res: res, eng: rules.New(rs)}
}

type giveMissingDefaultReq struct {
	uid       string // empty means guest (unauthenticated)
	token     map[string]any
	action    string
	path      string
	old       map[string]any
	next      map[string]any
	oldTypes  map[string]string
	nextTypes map[string]string
	docs      map[string]map[string]any
	docTypes  map[string]map[string]string
}

func (e *giveMissingDefaultEnv) allow(q giveMissingDefaultReq) bool {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()

	colls := map[string]string{}
	for _, ti := range e.res.Manifest.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	e.eng.Loader = giveMissingDefaultLoader{collections: colls, docs: q.docs, docTypes: q.docTypes}

	var who rules.Ref
	if q.uid == "" {
		who = rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
	} else {
		tok := e.res.Manifest.ShapeToken(q.token)
		if tok == nil {
			tok = map[string]any{}
		}
		who = rules.Ref{
			Type: "User",
			ID:   "fb-" + q.uid,
			Properties: map[string]any{
				"uid":           q.uid,
				"token":         tok,
				"roles":         []any{},
				"emailVerified": true,
			},
		}
	}

	op := firestore.Op{
		Path:      q.path,
		Old:       q.old,
		Next:      q.next,
		OldTypes:  q.oldTypes,
		NextTypes: q.nextTypes,
		UID:       q.uid,
		Token:     q.token,
	}
	if q.docs != nil {
		op.Read = func(p string) (map[string]any, error) {
			return q.docs[p], nil
		}
	}
	if q.docTypes != nil {
		op.ReadTypes = func(p string) map[string]string {
			return q.docTypes[p]
		}
	}

	resRef, rctx, err := e.res.Manifest.Request(op)
	if err != nil {
		e.t.Fatalf("Request(%s): %v", q.path, err)
	}
	d, err := e.eng.Evaluate(ctx, rules.Request{
		Subject:  who,
		Action:   q.action,
		Resource: resRef,
		Context:  rctx,
	})
	if err != nil {
		e.t.Fatalf("Evaluate(%s %s): %v\nschema:\n%s\npolicies:\n%s", q.action, q.path, err, e.res.Schema, e.res.Policies)
	}
	return d.Allow
}

func (e *giveMissingDefaultEnv) planList(coll, uid string, token map[string]any) rules.PlanOutcome {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()

	typ, rctx, err := e.res.Manifest.ListAs(coll, firestore.Op{UID: uid, Token: token})
	if err != nil {
		e.t.Fatalf("ListAs(%s): %v", coll, err)
	}
	var who rules.Ref
	if uid == "" {
		who = rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
	} else {
		tok := e.res.Manifest.ShapeToken(token)
		if tok == nil {
			tok = map[string]any{}
		}
		who = rules.Ref{
			Type: "User",
			ID:   "fb-" + uid,
			Properties: map[string]any{
				"uid":           uid,
				"token":         tok,
				"roles":         []any{},
				"emailVerified": true,
			},
		}
	}
	top := strings.SplitN(strings.Trim(coll, "/"), "/", 2)[0]
	plan, err := e.eng.Plan(ctx, rules.PlanRequest{
		Subject:      who,
		Action:       "list",
		ResourceType: typ,
		Context:      rctx,
		Parents:      []rules.Ref{{Type: "Collection", ID: top}},
	})
	if err != nil {
		e.t.Fatalf("Plan(%s): %v", coll, err)
	}
	return plan.Outcome
}

func giveMissingDefaultCheck(t *testing.T, env *giveMissingDefaultEnv, label string, q giveMissingDefaultReq, want bool) {
	t.Helper()
	if got := env.allow(q); got != want {
		t.Errorf("%s: allow = %v, want %v", label, got, want)
	}
}

func giveMissingDefaultTok(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, rand.IntN(90000)+10000)
}

// TestGiveMissingDefaultNull checks get(key, null) with ==, !=, is and in
// across claims, resource.data, request.resource.data, and get() documents.
func TestGiveMissingDefaultNull(t *testing.T) {
	t.Parallel()

	uid := giveMissingDefaultTok("u")
	valA := giveMissingDefaultTok("a")
	valB := giveMissingDefaultTok("b")
	valC := giveMissingDefaultTok("c")
	coll := giveMissingDefaultTok("docs")
	refColl := giveMissingDefaultTok("orgs")
	refID := giveMissingDefaultTok("org")
	refPath := refColl + "/" + refID
	numA := int64(rand.IntN(40) + 10)
	numB := numA + 7

	body := fmt.Sprintf(`
    function claimTenant() {
      let t = request.auth.token.get('tenant-id', null);
      return t;
    }
    match /%s_claims/{id} {
      allow get: if claimTenant() != null;
      allow create: if null == request.auth.token.get('tenant-id', null);
      allow update: if request.auth.token.get('tenant-id', null) == '%s';
      allow delete: if request.auth.token.get('tenant-id', null) != '%s';
      allow list: if request.auth.token.get('tenant-id', null) != null;
    }
    match /%s_claims_is/{id} {
      allow get: if request.auth.token.get('k', null) is string;
      allow create: if !(request.auth.token.get('k', null) is string);
      allow update: if request.auth.token.get('n', null) is int;
      allow delete: if request.auth.token.get('b', null) is bool;
    }
    match /%s_claims_in/{id} {
      allow get: if request.auth.token.get('role', null) in ['%s', '%s'];
      allow delete: if !(request.auth.token.get('role', null) in ['%s', '%s']);
      allow create: if request.auth.token.get('role', null) in request.resource.data.allowed;
      allow update: if request.auth.token.get('num', null) in [%d, %d]
                    && !(request.auth.token.get('role', null) in resource.data.blocked);
    }
    match /%s_res/{id} {
      allow read: if resource.data.get('tenant', null) == null;
      allow create: if resource.data.get('tenant', null) == null;
      allow update: if resource.data.get('tenant', null) != null && resource.data.get('tenant', null) is string;
      allow delete: if resource.data.get('in', null) in ['%s', '%s'];
    }
    match /%s_res_types/{id} {
      allow get: if resource.data.get('f', null) is float;
      allow update: if resource.data.get('num', null) is number;
      allow delete: if resource.data.get('ls', null) is list && resource.data.get('mp', null) is map;
    }
    match /%s_next/{id} {
      allow create: if request.resource.data.get('org', null) != null
                    && !(request.resource.data.get('org', null) in ['%s']);
      allow update: if request.resource.data.get('org', null) == null
                    || request.resource.data.get('org', null) == '%s';
      allow delete: if request.resource.data.get('flag', null) == true;
      allow get: if request.resource.data.get('org', null) == null;
    }
    match /%s_lookup/{id} {
      allow get: if get(/databases/$(database)/documents/%s/%s).data.get('org', null) == null;
      allow create: if get(/databases/$(database)/documents/%s/%s).data.get('org', null) != null
                    && get(/databases/$(database)/documents/%s/%s).data.get('org', null) is string;
      allow update: if get(/databases/$(database)/documents/%s/%s).data.get('role', null) in ['%s', '%s'];
      allow delete: if !(get(/databases/$(database)/documents/%s/%s).data.get('role', null) in ['%s']);
    }
    match /%s_nested/{id} {
      allow get: if resource.data.sub.get('k', null) == null;
      allow create: if request.auth.token.sub.get('k', null) == null;
      allow update: if get(/databases/$(database)/documents/%s/%s).data.sub.get('k', null) == null;
      allow delete: if !(resource.data.get('k', null) == '%s')
                    && !(resource.data.get('k', null) == null)
                    && resource.data.get('flag', null) == false
                    && resource.data.get('num', null) == 0
                    && resource.data.get('frac', null) == 5.5;
    }
    match /%s_multi/{id} {
      allow get: if resource.data.get('a', null) != null
                 && resource.data.get('b', null) == null
                 && (resource.data.get('a', null) in ['%s'] || resource.data.get('a', null) in ['%s']);
      allow create: if !(request.resource.data.get('flag', null) == false)
                    && request.resource.data.get('num', null) != 0;
      allow update: if get(/databases/$(database)/documents/%s/%s).data.get('f', null) is float
                    && !(get(/databases/$(database)/documents/%s/%s).data.get('f', null) is int);
    }`,
		coll, valA, valA,
		coll,
		coll, valA, valB, valA, valB, numA, numB,
		coll, valA, valB,
		coll,
		coll, valC, valA,
		coll, refColl, refID, refColl, refID, refColl, refID, refColl, refID, valA, valB, refColl, refID, valC,
		coll, refColl, refID, valC,
		coll, valA, valB, refColl, refID, refColl, refID,
	)

	env := giveMissingDefaultImport(t, body, true)

	// 1. Claims: == null, != null, == literal, != literal, list planning, guest vs signed-in without claims.
	cp := coll + "_claims/d1"
	giveMissingDefaultCheck(t, env, "claim != null when present string", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": valA}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when empty string", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": ""}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when zero int", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": 0}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when false bool", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": false}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when float", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": 1.5}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when empty list", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": []any{}}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when empty map", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": map[string]any{}}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != null when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim != null when nil token", giveMissingDefaultReq{uid: uid, token: nil, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim != null when explicit null", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": nil}, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim != null for guest", giveMissingDefaultReq{uid: "", action: "get", path: cp, old: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "null == claim when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "create", path: cp, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "null == claim when signed-in nil token", giveMissingDefaultReq{uid: uid, token: nil, action: "create", path: cp, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "null == claim when explicit null", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": nil}, action: "create", path: cp, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "null == claim when present", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": valA}, action: "create", path: cp, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "null == claim when false", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": false}, action: "create", path: cp, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "null == claim for guest denies", giveMissingDefaultReq{uid: "", action: "create", path: cp, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "claim == lit match", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": valA}, action: "update", path: cp, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim == lit missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "update", path: cp, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim == lit explicit null", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": nil}, action: "update", path: cp, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim == lit wrong type", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": 42}, action: "update", path: cp, old: map[string]any{}, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "claim != lit when missing is true", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "delete", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != lit when null is true", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": nil}, action: "delete", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != lit when other text", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": valB}, action: "delete", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != lit when wrong type", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": 42}, action: "delete", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim != lit when matching", giveMissingDefaultReq{uid: uid, token: map[string]any{"tenant-id": valA}, action: "delete", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim != lit for guest denies", giveMissingDefaultReq{uid: "", action: "delete", path: cp, old: map[string]any{}}, false)

	if got := env.planList(coll+"_claims", uid, map[string]any{"tenant-id": valA}); got != rules.PlanAllowAll {
		t.Errorf("list plan with tenantId present = %v, want PlanAllowAll", got)
	}
	if got := env.planList(coll+"_claims", uid, map[string]any{}); got != rules.PlanDenyAll {
		t.Errorf("list plan with tenantId missing = %v, want PlanDenyAll", got)
	}
	if got := env.planList(coll+"_claims", uid, map[string]any{"tenant-id": nil}); got != rules.PlanDenyAll {
		t.Errorf("list plan with tenantId null = %v, want PlanDenyAll", got)
	}
	if got := env.planList(coll+"_claims", "", nil); got != rules.PlanDenyAll {
		t.Errorf("list plan for guest = %v, want PlanDenyAll", got)
	}

	// 2. Claims: is string, !(is string), is int, is bool.
	cis := coll + "_claims_is/d1"
	giveMissingDefaultCheck(t, env, "claim is string when string", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": valA}, action: "get", path: cis, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim is string when empty string", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": ""}, action: "get", path: cis, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim is string when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: cis, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim is string when null", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": nil}, action: "get", path: cis, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim is string when int", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": 7}, action: "get", path: cis, old: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "!(claim is string) when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "create", path: cis, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim is string) when null", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": nil}, action: "create", path: cis, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim is string) when int", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": 7}, action: "create", path: cis, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim is string) when string", giveMissingDefaultReq{uid: uid, token: map[string]any{"k": valA}, action: "create", path: cis, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "!(claim is string) for guest denies", giveMissingDefaultReq{uid: "", action: "create", path: cis, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "claim is int when int", giveMissingDefaultReq{uid: uid, token: map[string]any{"n": int64(5)}, action: "update", path: cis, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim is int when float", giveMissingDefaultReq{uid: uid, token: map[string]any{"n": 5.5}, action: "update", path: cis, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim is int when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "update", path: cis, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim is int when null", giveMissingDefaultReq{uid: uid, token: map[string]any{"n": nil}, action: "update", path: cis, old: map[string]any{}, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "claim is bool when false", giveMissingDefaultReq{uid: uid, token: map[string]any{"b": false}, action: "delete", path: cis, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim is bool when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "delete", path: cis, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim is bool when string", giveMissingDefaultReq{uid: uid, token: map[string]any{"b": "false"}, action: "delete", path: cis, old: map[string]any{}}, false)

	// 3. Claims: in literal list, !(in list), in document list field, numeric in.
	cin := coll + "_claims_in/d1"
	giveMissingDefaultCheck(t, env, "claim in list match", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valB}, action: "get", path: cin, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim in list miss", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valC}, action: "get", path: cin, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim in list missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: cin, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim in list null", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": nil}, action: "get", path: cin, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim in list wrong type", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": 1}, action: "get", path: cin, old: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "!(claim in list) when missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "delete", path: cin, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim in list) when null", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": nil}, action: "delete", path: cin, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim in list) when other value", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valC}, action: "delete", path: cin, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim in list) when wrong type", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": 1}, action: "delete", path: cin, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(claim in list) when matching", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valA}, action: "delete", path: cin, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "!(claim in list) for guest denies", giveMissingDefaultReq{uid: "", action: "delete", path: cin, old: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "claim in doc field match first", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valA}, action: "create", path: cin, next: map[string]any{"allowed": []any{valA, valB}}}, true)
	giveMissingDefaultCheck(t, env, "claim in doc field match second", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valB}, action: "create", path: cin, next: map[string]any{"allowed": []any{valA, valB}}}, true)
	giveMissingDefaultCheck(t, env, "claim in doc field missing claim", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "create", path: cin, next: map[string]any{"allowed": []any{valA}}}, false)
	giveMissingDefaultCheck(t, env, "claim in doc field null claim", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": nil}, action: "create", path: cin, next: map[string]any{"allowed": []any{valA}}}, false)
	giveMissingDefaultCheck(t, env, "claim in doc field missing list denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valA}, action: "create", path: cin, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim in doc field non-list denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"role": valA}, action: "create", path: cin, next: map[string]any{"allowed": valA}}, false)

	giveMissingDefaultCheck(t, env, "numeric claim in list int match", giveMissingDefaultReq{uid: uid, token: map[string]any{"num": numA}, action: "update", path: cin, old: map[string]any{"blocked": []any{valC}}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "numeric claim in list double match", giveMissingDefaultReq{uid: uid, token: map[string]any{"num": rules.Double(numB)}, action: "update", path: cin, old: map[string]any{"blocked": []any{valC}}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "numeric claim in list missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "update", path: cin, old: map[string]any{"blocked": []any{valC}}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "!(claim in doc list) when list missing denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"num": numA}, action: "update", path: cin, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "!(claim in doc list) when non-list denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"num": numA}, action: "update", path: cin, old: map[string]any{"blocked": "not-a-list"}, next: map[string]any{}}, false)

	// 4. resource.data: read (get), create (resource == null must deny!), update, delete, types.
	rp := coll + "_res/d1"
	giveMissingDefaultCheck(t, env, "resource get == null when missing", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "resource get == null when explicit null", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"tenant": nil}}, true)
	giveMissingDefaultCheck(t, env, "resource get == null when present", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"tenant": valA}}, false)
	giveMissingDefaultCheck(t, env, "resource get == null on create denies", giveMissingDefaultReq{uid: uid, action: "create", path: rp, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "resource != null && is string when string", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"tenant": valA}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "resource != null && is string when int", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"tenant": 9}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "resource != null && is string when missing", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "resource reserved key 'in' match", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{"in": valA}}, true)
	giveMissingDefaultCheck(t, env, "resource reserved key 'in' missing", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{}}, false)

	rtp := coll + "_res_types/d1"
	giveMissingDefaultCheck(t, env, "resource is float on double 5.0", giveMissingDefaultReq{uid: uid, action: "get", path: rtp, old: map[string]any{"f": float64(5)}, oldTypes: map[string]string{"f": "double"}}, true)
	giveMissingDefaultCheck(t, env, "resource is float on int 5", giveMissingDefaultReq{uid: uid, action: "get", path: rtp, old: map[string]any{"f": int64(5)}}, false)
	giveMissingDefaultCheck(t, env, "resource is float when missing", giveMissingDefaultReq{uid: uid, action: "get", path: rtp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "resource is number on int", giveMissingDefaultReq{uid: uid, action: "update", path: rtp, old: map[string]any{"num": int64(3)}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "resource is number on float", giveMissingDefaultReq{uid: uid, action: "update", path: rtp, old: map[string]any{"num": 3.25}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "resource is number when missing", giveMissingDefaultReq{uid: uid, action: "update", path: rtp, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "resource is list && is map", giveMissingDefaultReq{uid: uid, action: "delete", path: rtp, old: map[string]any{"ls": []any{valA, 1}, "mp": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "resource is list when map", giveMissingDefaultReq{uid: uid, action: "delete", path: rtp, old: map[string]any{"ls": map[string]any{}, "mp": map[string]any{}}}, false)
	giveMissingDefaultCheck(t, env, "resource is list when missing", giveMissingDefaultReq{uid: uid, action: "delete", path: rtp, old: map[string]any{"mp": map[string]any{}}}, false)

	// 5. request.resource.data.
	np := coll + "_next/d1"
	giveMissingDefaultCheck(t, env, "next != null && !in allowed", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"org": valA}}, true)
	giveMissingDefaultCheck(t, env, "next != null && !in blocked", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"org": valC}}, false)
	giveMissingDefaultCheck(t, env, "next != null when missing", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "next != null when null", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"org": nil}}, false)
	giveMissingDefaultCheck(t, env, "next == null or match when missing", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "next == null or match when null", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"org": nil}}, true)
	giveMissingDefaultCheck(t, env, "next == null or match when valA", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"org": valA}}, true)
	giveMissingDefaultCheck(t, env, "next == null or match when valB", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"org": valB}}, false)
	giveMissingDefaultCheck(t, env, "next on get denies (request.resource is null)", giveMissingDefaultReq{uid: uid, action: "get", path: np, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "next on delete denies", giveMissingDefaultReq{uid: uid, action: "delete", path: np, old: map[string]any{"flag": true}}, false)

	// 6. get() document.
	lp := coll + "_lookup/d1"
	giveMissingDefaultCheck(t, env, "lookup == null when field missing", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {}}}, true)
	giveMissingDefaultCheck(t, env, "lookup == null when field null", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"org": nil}}}, true)
	giveMissingDefaultCheck(t, env, "lookup == null when field present", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"org": valA}}}, false)
	giveMissingDefaultCheck(t, env, "lookup == null when doc missing denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "lookup != null && is string when string", giveMissingDefaultReq{uid: uid, action: "create", path: lp, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"org": valA}}}, true)
	giveMissingDefaultCheck(t, env, "lookup != null && is string when int", giveMissingDefaultReq{uid: uid, action: "create", path: lp, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"org": 7}}}, false)
	giveMissingDefaultCheck(t, env, "lookup != null && is string when missing doc", giveMissingDefaultReq{uid: uid, action: "create", path: lp, next: map[string]any{}, docs: map[string]map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "lookup in list match", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"role": valA}}}, true)
	giveMissingDefaultCheck(t, env, "lookup in list missing field", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {}}}, false)
	giveMissingDefaultCheck(t, env, "!(lookup in list) when field missing", giveMissingDefaultReq{uid: uid, action: "delete", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {}}}, true)
	giveMissingDefaultCheck(t, env, "!(lookup in list) when field null", giveMissingDefaultReq{uid: uid, action: "delete", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"role": nil}}}, true)
	giveMissingDefaultCheck(t, env, "!(lookup in list) when matching", giveMissingDefaultReq{uid: uid, action: "delete", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"role": valC}}}, false)
	giveMissingDefaultCheck(t, env, "!(lookup in list) when doc missing denies", giveMissingDefaultReq{uid: uid, action: "delete", path: lp, old: map[string]any{}, docs: map[string]map[string]any{}}, false)

	// 7. Nested fixed map receivers (doc, claim, lookup), explicit ! negation,
	// bool/numeric literals with null default, and multiple get() calls on one root.
	nestP := coll + "_nested/d1"
	giveMissingDefaultCheck(t, env, "nested sub.get == null when key missing", giveMissingDefaultReq{uid: uid, action: "get", path: nestP, old: map[string]any{"sub": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "nested sub.get == null when key present", giveMissingDefaultReq{uid: uid, action: "get", path: nestP, old: map[string]any{"sub": map[string]any{"k": valA}}}, false)
	giveMissingDefaultCheck(t, env, "nested sub.get == null when sub missing denies", giveMissingDefaultReq{uid: uid, action: "get", path: nestP, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "nested sub.get == null when sub non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: nestP, old: map[string]any{"sub": valA}}, false)
	giveMissingDefaultCheck(t, env, "nested claim sub.get == null when key missing", giveMissingDefaultReq{uid: uid, token: map[string]any{"sub": map[string]any{}}, action: "create", path: nestP, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "nested claim sub.get == null when sub non-map denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"sub": 7}, action: "create", path: nestP, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "nested lookup sub.get == null when key missing", giveMissingDefaultReq{uid: uid, action: "update", path: nestP, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"sub": map[string]any{}}}}, true)
	giveMissingDefaultCheck(t, env, "nested lookup sub.get == null when sub non-map denies", giveMissingDefaultReq{uid: uid, action: "update", path: nestP, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"sub": "bad"}}}, false)
	giveMissingDefaultCheck(t, env, "negated == & bool/num/float literals all match", giveMissingDefaultReq{uid: uid, action: "delete", path: nestP, old: map[string]any{"k": valA, "flag": false, "num": int64(0), "frac": 5.5}}, true)
	giveMissingDefaultCheck(t, env, "negated == null fails when k missing", giveMissingDefaultReq{uid: uid, action: "delete", path: nestP, old: map[string]any{"flag": false, "num": int64(0), "frac": 5.5}}, false)
	giveMissingDefaultCheck(t, env, "flag missing != false", giveMissingDefaultReq{uid: uid, action: "delete", path: nestP, old: map[string]any{"k": valA, "num": int64(0), "frac": 5.5}}, false)
	giveMissingDefaultCheck(t, env, "num missing != 0", giveMissingDefaultReq{uid: uid, action: "delete", path: nestP, old: map[string]any{"k": valA, "flag": false, "frac": 5.5}}, false)

	multiP := coll + "_multi/d1"
	giveMissingDefaultCheck(t, env, "multi get on same root with distinct keys and in-lists", giveMissingDefaultReq{uid: uid, action: "get", path: multiP, old: map[string]any{"a": valB}}, true)
	giveMissingDefaultCheck(t, env, "multi get fails when b is present", giveMissingDefaultReq{uid: uid, action: "get", path: multiP, old: map[string]any{"a": valB, "b": valA}}, false)
	giveMissingDefaultCheck(t, env, "!(null == false) && null != 0 when missing", giveMissingDefaultReq{uid: uid, action: "create", path: multiP, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(false == false) fails", giveMissingDefaultReq{uid: uid, action: "create", path: multiP, next: map[string]any{"flag": false}}, false)
	giveMissingDefaultCheck(t, env, "lookup is float on ReadTypes double 5.0", giveMissingDefaultReq{uid: uid, action: "update", path: multiP, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"f": float64(5)}}, docTypes: map[string]map[string]string{refPath: {"f": "double"}}}, true)
	giveMissingDefaultCheck(t, env, "lookup is float false on int 5", giveMissingDefaultReq{uid: uid, action: "update", path: multiP, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"f": int64(5)}}}, false)
}

// TestGiveMissingDefaultEmptyMap checks get(key, {}).get(...) across all four
// sources, deeper chains, all default types, non-map errors, and || isolation.
func TestGiveMissingDefaultEmptyMap(t *testing.T) {
	t.Parallel()

	uid := giveMissingDefaultTok("u")
	admin := giveMissingDefaultTok("adm")
	defMode := giveMissingDefaultTok("light")
	darkMode := giveMissingDefaultTok("dark")
	otherMode := giveMissingDefaultTok("sepia")
	coll := giveMissingDefaultTok("emp")
	refColl := giveMissingDefaultTok("cfg")
	refID := giveMissingDefaultTok("c")
	refPath := refColl + "/" + refID
	minScore := int64(rand.IntN(20) + 5)

	body := fmt.Sprintf(`
    function docMode(m) {
      let opts = m.get('options', {});
      return opts.get('mode', '%s');
    }
    match /%s_res/{id} {
      allow read: if docMode(resource.data) == '%s';
      allow create: if resource.data.get('options', {}).get('mode', '%s') == '%s';
      allow update: if resource.data.get('options', {}).get('mode', '%s') != '%s';
      allow delete: if request.auth.uid == '%s'
                    || resource.data.get('options', {}).get('mode', '%s') == '%s';
    }
    match /%s_deep/{id} {
      allow get: if resource.data.get('a', {}).get('b', {}).get('c', '%s') == '%s';
      allow update: if resource.data.get('options', {}).get('mode', null) == null
                    && !(resource.data.get('options', {}).get('mode', null) is string)
                    && !(resource.data.get('options', {}).get('mode', null) in ['%s']);
      allow create: if request.resource.data.get('options', {}).get('mode', null) != null
                    && request.resource.data.get('options', {}).get('mode', null) is string
                    && request.resource.data.get('options', {}).get('mode', null) in ['%s', '%s'];
      allow delete: if !(resource.data.get('options', {}).get('mode', '%s') == '%s');
    }
    match /%s_types/{id} {
      allow get: if resource.data.get('limits', {}).get('min', %d) >= %d
                 && %d >= resource.data.get('limits', {}).get('min', %d)
                 && resource.data.get('limits', {}).get('off', -5) < 0;
      allow create: if request.resource.data.get('flags', {}).get('ok', true)
                    && 2 in request.resource.data.get('nums', {}).get('ids', [1, 2]);
      allow update: if '%s' in request.resource.data.get('acl', {}).get('roles', ['%s', '%s'])
                    && request.resource.data.get('acl', {}).get('roles', ['%s', '%s']).hasAny(['%s', '%s'])
                    && request.resource.data.get('acl', {}).get('roles', ['%s', '%s']).hasOnly(['%s', '%s']);
      allow delete: if !(resource.data.get('billing', {}).get('rate', 1.5) >= 2.0);
    }
    match /%s_claims/{id} {
      allow get: if request.auth.token.get('options', {}).get('mode', '%s') == '%s';
      allow list: if request.auth.token.get('options', {}).get('mode', '%s') == '%s';
      allow delete: if request.auth.uid == '%s'
                    || request.auth.token.get('options', {}).get('mode', '%s') == '%s';
    }
    match /%s_next/{id} {
      allow create: if request.resource.data.get('options', {}).get('mode', '') == '%s';
      allow update: if request.auth.uid == '%s'
                    || request.resource.data.get('options', {}).get('mode', '%s') == '%s';
    }
    match /%s_lookup/{id} {
      allow get: if get(/databases/$(database)/documents/%s/%s).data.get('options', {}).get('mode', '%s') == '%s';
      allow delete: if request.auth.uid == '%s'
                    || get(/databases/$(database)/documents/%s/%s).data.get('options', {}).get('mode', '%s') == '%s';
    }`,
		defMode,
		coll, defMode, defMode, defMode, defMode, darkMode, admin, defMode, darkMode,
		coll, defMode, defMode, darkMode, darkMode, otherMode, defMode, darkMode,
		coll, minScore, minScore, minScore+5, minScore, darkMode, otherMode, darkMode, otherMode, darkMode, darkMode, otherMode, otherMode, darkMode, darkMode, otherMode,
		coll, defMode, defMode, defMode, darkMode, admin, defMode, darkMode,
		coll, darkMode, admin, defMode, darkMode,
		coll, refColl, refID, defMode, defMode, admin, refColl, refID, defMode, darkMode,
	)

	env := giveMissingDefaultImport(t, body, true)

	// 1. resource.data: missing options -> inner default; present non-map -> DENY!
	rp := coll + "_res/d1"
	giveMissingDefaultCheck(t, env, "res missing options gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "res empty options gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "res options without mode gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": map[string]any{"other": 1}}}, true)
	giveMissingDefaultCheck(t, env, "res options with matching mode", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": map[string]any{"mode": defMode}}}, true)
	giveMissingDefaultCheck(t, env, "res options with other mode", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": map[string]any{"mode": darkMode}}}, false)
	giveMissingDefaultCheck(t, env, "res options with null mode is not default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": map[string]any{"mode": nil}}}, false)
	giveMissingDefaultCheck(t, env, "res create with resource.data denies", giveMissingDefaultReq{uid: uid, action: "create", path: rp, next: map[string]any{}}, false)

	nonMaps := []struct {
		name string
		val  any
	}{
		{"null", nil},
		{"string", darkMode},
		{"int", 42},
		{"float", 3.5},
		{"bool", true},
		{"empty list", []any{}},
		{"list", []any{"mode"}},
	}
	for _, nm := range nonMaps {
		giveMissingDefaultCheck(t, env, "res options="+nm.name+" denies ==", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"options": nm.val}}, false)
		giveMissingDefaultCheck(t, env, "res options="+nm.name+" denies !=", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"options": nm.val}, next: map[string]any{}}, false)
		giveMissingDefaultCheck(t, env, "res options="+nm.name+" isolated in || allows admin", giveMissingDefaultReq{uid: admin, action: "delete", path: rp, old: map[string]any{"options": nm.val}}, true)
		giveMissingDefaultCheck(t, env, "res options="+nm.name+" in || denies non-admin", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{"options": nm.val}}, false)
	}
	giveMissingDefaultCheck(t, env, "res missing options satisfies != dark", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "res dark mode fails != dark", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"options": map[string]any{"mode": darkMode}}, next: map[string]any{}}, false)

	// 2. Deeper chain, {} + null default, and negated comparison on non-map.
	dp := coll + "_deep/d1"
	giveMissingDefaultCheck(t, env, "deep all missing", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "deep a empty", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "deep b empty", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{"b": map[string]any{}}}}, true)
	giveMissingDefaultCheck(t, env, "deep c matches", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": defMode}}}}, true)
	giveMissingDefaultCheck(t, env, "deep c other", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": otherMode}}}}, false)
	giveMissingDefaultCheck(t, env, "deep a non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": "bad"}}, false)
	giveMissingDefaultCheck(t, env, "deep a null denies", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": nil}}, false)
	giveMissingDefaultCheck(t, env, "deep b non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{"b": 99}}}, false)
	giveMissingDefaultCheck(t, env, "deep b null denies", giveMissingDefaultReq{uid: uid, action: "get", path: dp, old: map[string]any{"a": map[string]any{"b": nil}}}, false)

	giveMissingDefaultCheck(t, env, "{} + null missing options is null", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "{} + null empty options is null", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{"options": map[string]any{}}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "{} + null explicit null mode is null", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{"options": map[string]any{"mode": nil}}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "{} + null non-null mode is false", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{"options": map[string]any{"mode": darkMode}}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "{} + null non-map options denies", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{"options": "bad"}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "{} + null null options denies", giveMissingDefaultReq{uid: uid, action: "update", path: dp, old: map[string]any{"options": nil}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "{} + null != null && is string && in list match", giveMissingDefaultReq{uid: uid, action: "create", path: dp, next: map[string]any{"options": map[string]any{"mode": darkMode}}}, true)
	giveMissingDefaultCheck(t, env, "{} + null != null && is string && in list missing", giveMissingDefaultReq{uid: uid, action: "create", path: dp, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "{} + null != null && is string && in list non-map denies", giveMissingDefaultReq{uid: uid, action: "create", path: dp, next: map[string]any{"options": darkMode}}, false)

	giveMissingDefaultCheck(t, env, "!(== dark) when missing options is true", giveMissingDefaultReq{uid: uid, action: "delete", path: dp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "!(== dark) when options non-map denies", giveMissingDefaultReq{uid: uid, action: "delete", path: dp, old: map[string]any{"options": 12}}, false)

	// 3. Number, bool, list, float defaults after {}.
	tp := coll + "_types/d1"
	giveMissingDefaultCheck(t, env, "int default after {} missing", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "int default after {} below", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"limits": map[string]any{"min": minScore - 1}}}, false)
	giveMissingDefaultCheck(t, env, "int default after {} non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"limits": minScore}}, false)
	giveMissingDefaultCheck(t, env, "bool default after {} missing", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "bool default after {} false", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{"flags": map[string]any{"ok": false}}}, false)
	giveMissingDefaultCheck(t, env, "bool default after {} non-map denies", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{"flags": true}}, false)
	giveMissingDefaultCheck(t, env, "list default after {} missing", giveMissingDefaultReq{uid: uid, action: "update", path: tp, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "list default after {} without role", giveMissingDefaultReq{uid: uid, action: "update", path: tp, old: map[string]any{}, next: map[string]any{"acl": map[string]any{"roles": []any{otherMode}}}}, false)
	giveMissingDefaultCheck(t, env, "list default after {} non-map denies", giveMissingDefaultReq{uid: uid, action: "update", path: tp, old: map[string]any{}, next: map[string]any{"acl": []any{darkMode}}}, false)
	giveMissingDefaultCheck(t, env, "float default after {} missing", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "float default after {} 2.5", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{"billing": map[string]any{"rate": 2.5}}}, false)
	giveMissingDefaultCheck(t, env, "float default after {} non-map denies", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{"billing": 1.0}}, false)
	giveMissingDefaultCheck(t, env, "float default after {} non-number leaf denies", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{"billing": map[string]any{"rate": "bad"}}}, false)
	giveMissingDefaultCheck(t, env, "numeric list default after {} missing", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{"nums": map[string]any{"ids": []any{int64(3)}}}}, false)

	// 4. Claims with {}.
	cp := coll + "_claims/d1"
	giveMissingDefaultCheck(t, env, "claim {} missing options gives default", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim {} nil token gives default", giveMissingDefaultReq{uid: uid, token: nil, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim {} non-map denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"options": "bad"}, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim {} null denies", giveMissingDefaultReq{uid: uid, token: map[string]any{"options": nil}, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim {} guest denies", giveMissingDefaultReq{uid: "", action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim {} non-map isolated in ||", giveMissingDefaultReq{uid: admin, token: map[string]any{"options": 7}, action: "delete", path: cp, old: map[string]any{}}, true)

	if got := env.planList(coll+"_claims", uid, map[string]any{"options": map[string]any{"mode": darkMode}}); got != rules.PlanAllowAll {
		t.Errorf("list plan claim {} darkMode = %v, want PlanAllowAll", got)
	}
	if got := env.planList(coll+"_claims", uid, map[string]any{}); got != rules.PlanDenyAll {
		t.Errorf("list plan claim {} missing = %v, want PlanDenyAll", got)
	}
	if got := env.planList(coll+"_claims", uid, map[string]any{"options": "bad"}); got != rules.PlanDenyAll {
		t.Errorf("list plan claim {} non-map = %v, want PlanDenyAll", got)
	}

	// 5. request.resource.data with {}.
	np := coll + "_next/d1"
	giveMissingDefaultCheck(t, env, "next {} matching dark", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"options": map[string]any{"mode": darkMode}}}, true)
	giveMissingDefaultCheck(t, env, "next {} missing gives empty", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "next {} non-map denies", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"options": darkMode}}, false)
	giveMissingDefaultCheck(t, env, "next {} non-map isolated in ||", giveMissingDefaultReq{uid: admin, action: "update", path: np, old: map[string]any{}, next: map[string]any{"options": 123}}, true)

	// 6. get() document with {}.
	lp := coll + "_lookup/d1"
	giveMissingDefaultCheck(t, env, "lookup {} missing options gives default", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {}}}, true)
	giveMissingDefaultCheck(t, env, "lookup {} options mode matches", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"options": map[string]any{"mode": defMode}}}}, true)
	giveMissingDefaultCheck(t, env, "lookup {} options other mode", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"options": map[string]any{"mode": darkMode}}}}, false)
	giveMissingDefaultCheck(t, env, "lookup {} options non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"options": "bad"}}}, false)
	giveMissingDefaultCheck(t, env, "lookup {} options null denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"options": nil}}}, false)
	giveMissingDefaultCheck(t, env, "lookup {} missing doc denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "lookup {} non-map isolated in || allows admin", giveMissingDefaultReq{uid: admin, action: "delete", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"options": "bad"}}}, true)
}

// TestGiveMissingDefaultKeyList checks get(['a', 'b', ...], default) across
// all four sources, non-map intermediates falling back to the default, leaf
// null/wrong-type NOT falling back, and combinations with null and {}.
func TestGiveMissingDefaultKeyList(t *testing.T) {
	t.Parallel()

	uid := giveMissingDefaultTok("u")
	defPlan := giveMissingDefaultTok("free")
	proPlan := giveMissingDefaultTok("pro")
	entPlan := giveMissingDefaultTok("ent")
	coll := giveMissingDefaultTok("kl")
	refColl := giveMissingDefaultTok("acct")
	refID := giveMissingDefaultTok("a")
	refPath := refColl + "/" + refID
	limDef := int64(rand.IntN(30) + 10)

	body := fmt.Sprintf(`
    function planOf(m) {
      let path = ['profile', 'plan'];
      let def = '%s';
      return m.get(path, def);
    }
    match /%s_res/{id} {
      allow read: if planOf(resource.data) == '%s';
      allow create: if resource.data.get(['profile', 'plan'], '%s') == '%s';
      allow update: if resource.data.get(['a', 'b', 'c'], '%s') == '%s';
      allow delete: if resource.data.get(['solo'], '%s') == '%s';
    }
    match /%s_types/{id} {
      allow get: if resource.data.get(['limits', 'max'], %d) + 2 >= %d
                 && 2 + resource.data.get(['limits', 'max'], %d) >= %d
                 && resource.data.get(['profile', 'plan'], '%s') is string
                 && resource.data.get(['profile', 'plan'], '%s') in ['%s', '%s'];
      allow create: if request.resource.data.get(['flags', 'beta'], true);
      allow update: if '%s' in request.resource.data.get(['access', 'roles'], ['%s', '%s']);
      allow delete: if resource.data.get(['meta', 'tag'], null) == null
                    && !(resource.data.get(['meta', 'tag'], null) is string);
    }
    match /%s_mix/{id} {
      allow get: if resource.data.get('a', {}).get(['b', 'c'], '%s') == '%s';
      allow update: if resource.data.get(['a', 'b'], {}).get('c', '%s') == '%s';
      allow delete: if resource.data.outer.get(['profile', 'plan'], '%s') == '%s';
    }
    match /%s_claims/{id} {
      allow get: if request.auth.token.get(['user-profile', 'plan-name'], '%s') == '%s';
      allow list: if request.auth.token.get(['user-profile', 'plan-name'], '%s') == '%s';
      allow delete: if request.auth.token.get(['org', 'role'], null) in ['%s', '%s'];
    }
    match /%s_next/{id} {
      allow create: if request.resource.data.get(['profile', 'plan'], '%s') == '%s';
      allow update: if request.resource.data.get(['billing', 'rate'], 1.5) < 2.0;
    }
    match /%s_lookup/{id} {
      allow get: if get(/databases/$(database)/documents/%s/%s).data.get(['profile', 'plan'], '%s') == '%s';
      allow update: if get(/databases/$(database)/documents/%s/%s).data.get(['profile', 'plan'], null) != null;
    }`,
		defPlan,
		coll, defPlan, defPlan, defPlan, defPlan, defPlan, defPlan, defPlan,
		coll, limDef, limDef+2, limDef, limDef+2, defPlan, defPlan, defPlan, proPlan, proPlan, defPlan, proPlan,
		coll, defPlan, defPlan, defPlan, defPlan, defPlan, defPlan,
		coll, defPlan, defPlan, defPlan, defPlan, proPlan, entPlan,
		coll, defPlan, defPlan,
		coll, refColl, refID, defPlan, defPlan, refColl, refID,
	)

	env := giveMissingDefaultImport(t, body, true)

	// 1. resource.data: 2-key, 3-key, 1-key; missing & non-map intermediates fall back to default.
	rp := coll + "_res/d1"
	giveMissingDefaultCheck(t, env, "keylist missing top gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "keylist empty map gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "keylist leaf matches default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": map[string]any{"plan": defPlan}}}, true)
	giveMissingDefaultCheck(t, env, "keylist leaf other value", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": map[string]any{"plan": proPlan}}}, false)
	giveMissingDefaultCheck(t, env, "keylist leaf explicit null is not default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": map[string]any{"plan": nil}}}, false)
	giveMissingDefaultCheck(t, env, "keylist leaf wrong type is not default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": map[string]any{"plan": 123}}}, false)
	giveMissingDefaultCheck(t, env, "keylist create with resource.data denies", giveMissingDefaultReq{uid: uid, action: "create", path: rp, next: map[string]any{}}, false)

	for _, nm := range []struct {
		name string
		val  any
	}{
		{"null", nil},
		{"string", proPlan},
		{"int", 42},
		{"float", 2.5},
		{"bool", false},
		{"list", []any{"plan"}},
	} {
		giveMissingDefaultCheck(t, env, "keylist intermediate="+nm.name+" gives default", giveMissingDefaultReq{uid: uid, action: "get", path: rp, old: map[string]any{"profile": nm.val}}, true)
		giveMissingDefaultCheck(t, env, "3-key a="+nm.name+" gives default", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"a": nm.val}, next: map[string]any{}}, true)
		giveMissingDefaultCheck(t, env, "3-key b="+nm.name+" gives default", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"a": map[string]any{"b": nm.val}}, next: map[string]any{}}, true)
	}
	giveMissingDefaultCheck(t, env, "3-key leaf present other", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": proPlan}}}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "3-key leaf null is not default", giveMissingDefaultReq{uid: uid, action: "update", path: rp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": nil}}}, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "1-key missing gives default", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "1-key present other", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{"solo": proPlan}}, false)
	giveMissingDefaultCheck(t, env, "1-key present null is not default", giveMissingDefaultReq{uid: uid, action: "delete", path: rp, old: map[string]any{"solo": nil}}, false)

	// 2. Number arithmetic, bool, list, is/in with non-null default, and null default with list keys.
	tp := coll + "_types/d1"
	giveMissingDefaultCheck(t, env, "keylist int arith + is/in non-map intermediate", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"limits": "bad", "profile": 7}}, true)
	giveMissingDefaultCheck(t, env, "keylist int arith lower value", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"limits": map[string]any{"max": limDef - 1}}}, false)
	giveMissingDefaultCheck(t, env, "keylist non-null default is string fails on leaf null", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"profile": map[string]any{"plan": nil}}}, false)
	giveMissingDefaultCheck(t, env, "keylist non-null default in list fails on other leaf", giveMissingDefaultReq{uid: uid, action: "get", path: tp, old: map[string]any{"profile": map[string]any{"plan": entPlan}}}, false)
	giveMissingDefaultCheck(t, env, "keylist bool non-map intermediate", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{"flags": 0}}, true)
	giveMissingDefaultCheck(t, env, "keylist bool false", giveMissingDefaultReq{uid: uid, action: "create", path: tp, next: map[string]any{"flags": map[string]any{"beta": false}}}, false)
	giveMissingDefaultCheck(t, env, "keylist list non-map intermediate matches 2nd elem", giveMissingDefaultReq{uid: uid, action: "update", path: tp, old: map[string]any{}, next: map[string]any{"access": "bad"}}, true)
	giveMissingDefaultCheck(t, env, "keylist list present without role", giveMissingDefaultReq{uid: uid, action: "update", path: tp, old: map[string]any{}, next: map[string]any{"access": map[string]any{"roles": []any{defPlan}}}}, false)
	giveMissingDefaultCheck(t, env, "keylist null non-map intermediate", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{"meta": 7}}, true)
	giveMissingDefaultCheck(t, env, "keylist null leaf present string", giveMissingDefaultReq{uid: uid, action: "delete", path: tp, old: map[string]any{"meta": map[string]any{"tag": proPlan}}}, false)

	// 3. Combinations with {} and nested fixed receiver.
	mp := coll + "_mix/d1"
	giveMissingDefaultCheck(t, env, "{}.get(['b','c']) a missing", giveMissingDefaultReq{uid: uid, action: "get", path: mp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "{}.get(['b','c']) a non-map denies", giveMissingDefaultReq{uid: uid, action: "get", path: mp, old: map[string]any{"a": "bad"}}, false)
	giveMissingDefaultCheck(t, env, "{}.get(['b','c']) b non-map gives default", giveMissingDefaultReq{uid: uid, action: "get", path: mp, old: map[string]any{"a": map[string]any{"b": "bad"}}}, true)
	giveMissingDefaultCheck(t, env, "{}.get(['b','c']) c other", giveMissingDefaultReq{uid: uid, action: "get", path: mp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": proPlan}}}}, false)

	giveMissingDefaultCheck(t, env, "get(['a','b'],{}).get('c') a non-map gives default", giveMissingDefaultReq{uid: uid, action: "update", path: mp, old: map[string]any{"a": "bad"}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "get(['a','b'],{}).get('c') b non-map denies", giveMissingDefaultReq{uid: uid, action: "update", path: mp, old: map[string]any{"a": map[string]any{"b": "bad"}}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "get(['a','b'],{}).get('c') b empty gives default", giveMissingDefaultReq{uid: uid, action: "update", path: mp, old: map[string]any{"a": map[string]any{"b": map[string]any{}}}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "get(['a','b'],{}).get('c') c other", giveMissingDefaultReq{uid: uid, action: "update", path: mp, old: map[string]any{"a": map[string]any{"b": map[string]any{"c": proPlan}}}, next: map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "outer.get(['profile','plan']) outer missing denies", giveMissingDefaultReq{uid: uid, action: "delete", path: mp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "outer.get(['profile','plan']) outer non-map denies", giveMissingDefaultReq{uid: uid, action: "delete", path: mp, old: map[string]any{"outer": "bad"}}, false)
	giveMissingDefaultCheck(t, env, "outer.get(['profile','plan']) profile non-map gives default", giveMissingDefaultReq{uid: uid, action: "delete", path: mp, old: map[string]any{"outer": map[string]any{"profile": 5}}}, true)

	// 4. Claims with list keys.
	cp := coll + "_claims/d1"
	giveMissingDefaultCheck(t, env, "claim keylist missing gives default", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim keylist non-map intermediate gives default", giveMissingDefaultReq{uid: uid, token: map[string]any{"user-profile": 99}, action: "get", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim keylist leaf other", giveMissingDefaultReq{uid: uid, token: map[string]any{"user-profile": map[string]any{"plan-name": proPlan}}, action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim keylist guest denies", giveMissingDefaultReq{uid: "", action: "get", path: cp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim keylist null in list match", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": map[string]any{"role": entPlan}}, action: "delete", path: cp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim keylist null in list non-map intermediate", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": "bad"}, action: "delete", path: cp, old: map[string]any{}}, false)

	if got := env.planList(coll+"_claims", uid, map[string]any{"user-profile": "bad"}); got != rules.PlanAllowAll {
		t.Errorf("list plan claim keylist non-map = %v, want PlanAllowAll", got)
	}
	if got := env.planList(coll+"_claims", uid, map[string]any{"user-profile": map[string]any{"plan-name": proPlan}}); got != rules.PlanDenyAll {
		t.Errorf("list plan claim keylist pro = %v, want PlanDenyAll", got)
	}

	// 5. request.resource.data with list keys.
	np := coll + "_next/d1"
	giveMissingDefaultCheck(t, env, "next keylist non-map intermediate", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"profile": false}}, true)
	giveMissingDefaultCheck(t, env, "next keylist pro plan", giveMissingDefaultReq{uid: uid, action: "create", path: np, next: map[string]any{"profile": map[string]any{"plan": proPlan}}}, false)
	giveMissingDefaultCheck(t, env, "next keylist float non-map intermediate", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"billing": "none"}}, true)
	giveMissingDefaultCheck(t, env, "next keylist float 2.5", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"billing": map[string]any{"rate": 2.5}}}, false)

	// 6. get() document with list keys.
	lp := coll + "_lookup/d1"
	giveMissingDefaultCheck(t, env, "lookup keylist missing field gives default", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {}}}, true)
	giveMissingDefaultCheck(t, env, "lookup keylist non-map intermediate gives default", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"profile": 42}}}, true)
	giveMissingDefaultCheck(t, env, "lookup keylist pro plan", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{refPath: {"profile": map[string]any{"plan": proPlan}}}}, false)
	giveMissingDefaultCheck(t, env, "lookup keylist missing doc denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "lookup keylist null default non-map intermediate", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"profile": "bad"}}}, false)
	giveMissingDefaultCheck(t, env, "lookup keylist null default present", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{refPath: {"profile": map[string]any{"plan": proPlan}}}}, true)
}

// TestGiveMissingDefaultCompare checks comparing two get() expressions with
// each other (and comparing get() with plain fields, claims, uid, wildcards).
func TestGiveMissingDefaultCompare(t *testing.T) {
	t.Parallel()

	uid := giveMissingDefaultTok("u")
	orgA := giveMissingDefaultTok("orgA")
	orgB := giveMissingDefaultTok("orgB")
	defPlan := giveMissingDefaultTok("free")
	coll := giveMissingDefaultTok("cmp")
	refColl := giveMissingDefaultTok("users")

	body := fmt.Sprintf(`
    match /%s_pair/{id} {
      allow update: if resource.data.get('org', null) == request.resource.data.get('org', null);
      allow create: if resource.data.get('org', null) == request.resource.data.get('org', null);
      allow delete: if resource.data.get('org', null) != request.auth.token.get('org', null);
      allow read: if request.auth.token.get('org', null) == resource.data.get('org', null);
    }
    match /%s_nested/{id} {
      allow update: if resource.data.get('options', {}).get('mode', null) == request.resource.data.get('options', {}).get('mode', null);
      allow delete: if resource.data.get('options', {}).get('mode', null) != request.auth.token.get('options', {}).get('mode', null);
      allow read: if resource.data.get(['profile', 'plan'], '%s') == request.auth.token.get(['profile', 'plan'], '%s');
    }
    match /%s_lookup/{id} {
      allow get: if get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.get('org', null) == resource.data.get('org', null);
      allow update: if get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.get(['profile', 'org'], null) == request.resource.data.get('org', null);
      allow delete: if resource.data.get('org', null) == request.auth.uid || request.auth.token.get('org', null) == id;
    }
    match /%s_plain/{id} {
      allow update: if resource.data.get('org', null) == request.resource.data.org;
      allow get: if resource.data.get('org', null) == get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.org;
    }`,
		coll,
		coll, defPlan, defPlan,
		coll, refColl, refColl,
		coll, refColl,
	)

	env := giveMissingDefaultImport(t, body, true)

	// 1. resource.data.get('org', null) == request.resource.data.get('org', null)
	pp := coll + "_pair/d1"
	giveMissingDefaultCheck(t, env, "both missing ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "old missing next null ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{}, next: map[string]any{"org": nil}}, true)
	giveMissingDefaultCheck(t, env, "old null next missing ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": nil}, next: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "both null ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": nil}, next: map[string]any{"org": nil}}, true)
	giveMissingDefaultCheck(t, env, "both orgA ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": orgA}, next: map[string]any{"org": orgA}}, true)
	giveMissingDefaultCheck(t, env, "int 7 == double 7.0", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": int64(7)}, next: map[string]any{"org": rules.Double(7)}}, true)
	giveMissingDefaultCheck(t, env, "string '7' != int 7", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": "7"}, next: map[string]any{"org": int64(7)}}, false)
	giveMissingDefaultCheck(t, env, "both true ==", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": true}, next: map[string]any{"org": true}}, true)
	giveMissingDefaultCheck(t, env, "true != false", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": true}, next: map[string]any{"org": false}}, false)
	giveMissingDefaultCheck(t, env, "missing vs orgA", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{}, next: map[string]any{"org": orgA}}, false)
	giveMissingDefaultCheck(t, env, "orgA vs missing", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": orgA}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "orgA vs orgB", giveMissingDefaultReq{uid: uid, action: "update", path: pp, old: map[string]any{"org": orgA}, next: map[string]any{"org": orgB}}, false)
	giveMissingDefaultCheck(t, env, "create with resource.data denies", giveMissingDefaultReq{uid: uid, action: "create", path: pp, next: map[string]any{}}, false)

	// Claim vs resource.data (== on allow read, != on allow delete).
	giveMissingDefaultCheck(t, env, "claim vs doc both missing ==", giveMissingDefaultReq{uid: uid, token: nil, action: "get", path: pp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim vs doc guest denies ==", giveMissingDefaultReq{uid: "", action: "get", path: pp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim vs doc same org ==", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": orgA}, action: "get", path: pp, old: map[string]any{"org": orgA}}, true)
	giveMissingDefaultCheck(t, env, "claim vs doc diff org ==", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": orgA}, action: "get", path: pp, old: map[string]any{"org": orgB}}, false)
	giveMissingDefaultCheck(t, env, "claim vs doc diff org !=", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": orgA}, action: "delete", path: pp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "claim vs doc both missing !=", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "delete", path: pp, old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "claim vs doc guest denies !=", giveMissingDefaultReq{uid: "", action: "delete", path: pp, old: map[string]any{"org": orgA}}, false)

	// 2. Chained {} and list-key compared with each other.
	np := coll + "_nested/d1"
	giveMissingDefaultCheck(t, env, "two {} both missing ==", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"options": map[string]any{}}}, true)
	giveMissingDefaultCheck(t, env, "two {} old non-map denies ==", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{"options": "bad"}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "two {} next non-map denies ==", giveMissingDefaultReq{uid: uid, action: "update", path: np, old: map[string]any{}, next: map[string]any{"options": 1}}, false)
	giveMissingDefaultCheck(t, env, "two {} non-map denies !=", giveMissingDefaultReq{uid: uid, token: map[string]any{"options": map[string]any{"mode": orgA}}, action: "delete", path: np, old: map[string]any{"options": "bad"}}, false)
	giveMissingDefaultCheck(t, env, "two {} diff modes !=", giveMissingDefaultReq{uid: uid, token: map[string]any{"options": map[string]any{"mode": orgA}}, action: "delete", path: np, old: map[string]any{}}, true)

	giveMissingDefaultCheck(t, env, "two keylists non-map matches missing", giveMissingDefaultReq{uid: uid, token: map[string]any{"profile": 42}, action: "get", path: np, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "two keylists leaf null != default", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: np, old: map[string]any{"profile": map[string]any{"plan": nil}}}, false)
	giveMissingDefaultCheck(t, env, "two keylists same value", giveMissingDefaultReq{uid: uid, token: map[string]any{"profile": map[string]any{"plan": orgA}}, action: "get", path: np, old: map[string]any{"profile": map[string]any{"plan": orgA}}}, true)
	giveMissingDefaultCheck(t, env, "two keylists diff value", giveMissingDefaultReq{uid: uid, token: map[string]any{"profile": map[string]any{"plan": orgA}}, action: "get", path: np, old: map[string]any{"profile": map[string]any{"plan": orgB}}}, false)

	// 3. Looked-up document vs stored/next doc, plus uid and wildcard.
	lp := coll + "_lookup/" + orgA
	userDoc := refColl + "/" + uid
	giveMissingDefaultCheck(t, env, "lookup vs doc both missing field", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{userDoc: {}}}, true)
	giveMissingDefaultCheck(t, env, "lookup vs doc missing lookup doc denies", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{}, docs: map[string]map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "lookup vs doc same org", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{"org": orgA}, docs: map[string]map[string]any{userDoc: {"org": orgA}}}, true)
	giveMissingDefaultCheck(t, env, "lookup vs doc diff org", giveMissingDefaultReq{uid: uid, action: "get", path: lp, old: map[string]any{"org": orgA}, docs: map[string]map[string]any{userDoc: {"org": orgB}}}, false)

	giveMissingDefaultCheck(t, env, "lookup keylist vs next both null", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{userDoc: {"profile": "bad"}}}, true)
	giveMissingDefaultCheck(t, env, "lookup keylist vs next match", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{"org": orgA}, docs: map[string]map[string]any{userDoc: {"profile": map[string]any{"org": orgA}}}}, true)
	giveMissingDefaultCheck(t, env, "lookup keylist vs next missing doc denies", giveMissingDefaultReq{uid: uid, action: "update", path: lp, old: map[string]any{}, next: map[string]any{}, docs: map[string]map[string]any{}}, false)

	giveMissingDefaultCheck(t, env, "doc get(null) == uid match", giveMissingDefaultReq{uid: uid, action: "delete", path: lp, old: map[string]any{"org": uid}}, true)
	giveMissingDefaultCheck(t, env, "claim get(null) == wildcard match", giveMissingDefaultReq{uid: uid, token: map[string]any{"org": orgA}, action: "delete", path: lp, old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, env, "neither matches uid or wildcard", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "delete", path: lp, old: map[string]any{}}, false)

	// 4. get(..., null) vs plain field (missing plain field errors!).
	plp := coll + "_plain/d1"
	giveMissingDefaultCheck(t, env, "get(null) missing vs plain null", giveMissingDefaultReq{uid: uid, action: "update", path: plp, old: map[string]any{}, next: map[string]any{"org": nil}}, true)
	giveMissingDefaultCheck(t, env, "get(null) missing vs plain missing denies", giveMissingDefaultReq{uid: uid, action: "update", path: plp, old: map[string]any{}, next: map[string]any{}}, false)
	giveMissingDefaultCheck(t, env, "get(null) orgA vs plain orgA", giveMissingDefaultReq{uid: uid, action: "update", path: plp, old: map[string]any{"org": orgA}, next: map[string]any{"org": orgA}}, true)
	giveMissingDefaultCheck(t, env, "get(null) missing vs lookup plain null", giveMissingDefaultReq{uid: uid, action: "get", path: plp, old: map[string]any{}, docs: map[string]map[string]any{userDoc: {"org": nil}}}, true)
	giveMissingDefaultCheck(t, env, "get(null) missing vs lookup plain missing denies", giveMissingDefaultReq{uid: uid, action: "get", path: plp, old: map[string]any{}, docs: map[string]map[string]any{userDoc: {}}}, false)
	giveMissingDefaultCheck(t, env, "get(null) orgA vs lookup plain orgA", giveMissingDefaultReq{uid: uid, action: "get", path: plp, old: map[string]any{"org": orgA}, docs: map[string]map[string]any{userDoc: {"org": orgA}}}, true)
}

// TestGiveMissingDefaultDropped checks that a non-empty map default and a
// runtime/computed key are dropped and reported with their line, fail closed,
// and that existing text/number/bool/list defaults continue to work.
func TestGiveMissingDefaultDropped(t *testing.T) {
	t.Parallel()

	uid := giveMissingDefaultTok("u")
	admin := giveMissingDefaultTok("adm")
	val := giveMissingDefaultTok("v")

	droppedCases := []struct {
		name string
		cond string
	}{
		{"non_empty_map_doc", "resource.data.get('options', {'mode': 'dark'}).get('mode', '') == 'dark'"},
		{"non_empty_map_claim", "request.auth.token.get('cfg', {'a': 1}).get('a', 0) == 1"},
		{"non_empty_map_keylist", "resource.data.get(['a', 'b'], {'c': 'd'}).get('c', '') == 'd'"},
		{"non_empty_map_lookup", "get(/databases/$(database)/documents/cfg/main).data.get('x', {'y': true}).get('y', false)"},
		{"runtime_wildcard_key", "resource.data.get(id, null) != null"},
		{"runtime_uid_key", "resource.data.get(request.auth.uid, '') == 'ok'"},
		{"runtime_field_key", "request.auth.token.get(resource.data.k, null) != null"},
		{"runtime_key_in_list", "resource.data.get(['options', id], 'x') == 'x'"},
		{"runtime_uid_in_list", "request.auth.token.get(['roles', request.auth.uid], null) != null"},
		{"runtime_list_key", "resource.data.get(resource.data.pathList, 'x') == 'x'"},
		{"runtime_key_after_empty_map", "resource.data.get('options', {}).get(id, 'x') == 'x'"},
	}

	for _, tc := range droppedCases {
		t.Run(tc.name, func(t *testing.T) {
			// Lines: 1 rules_version, 2 service, 3 match /databases, 4 match /c/{id}, 5 allow get
			body := fmt.Sprintf("    match /%s/{id} {\n      allow get: if %s;\n    }", tc.name, tc.cond)
			env := giveMissingDefaultImport(t, body, false)
			r := env.res.Report
			if r.Allows != 1 || r.Dropped != 1 || r.Translated != 0 {
				t.Fatalf("expected dropped rule, got report = %+v\n%s", r, r.Markdown())
			}
			found := false
			for _, iss := range r.Issues {
				if iss.Line == 5 && iss.Severity == firestore.SevUntranslated {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected untranslated issue on line 5, got %+v", r.Issues)
			}
			// Must fail closed even when data would match.
			giveMissingDefaultCheck(t, env, tc.name+" fails closed", giveMissingDefaultReq{
				uid:    uid,
				token:  map[string]any{"cfg": map[string]any{"a": 1}, "roles": map[string]any{uid: "ok"}, "k": "ok"},
				action: "get",
				path:   tc.name + "/k",
				old:    map[string]any{"options": map[string]any{"mode": "dark", "k": "x"}, "k": "k", uid: "ok", "pathList": []any{"k"}},
				docs:   map[string]map[string]any{"cfg/main": {"x": map[string]any{"y": true}}},
			}, false)

			// Partial rule with || fallback still allows the valid sibling and reports line 5.
			partBody := fmt.Sprintf("    match /%s_p/{id} {\n      allow get: if request.auth.uid == '%s' || %s;\n    }", tc.name, admin, tc.cond)
			penv := giveMissingDefaultImport(t, partBody, false)
			if penv.res.Report.Partial != 1 {
				t.Fatalf("expected partial rule, got %+v", penv.res.Report)
			}
			giveMissingDefaultCheck(t, penv, tc.name+" || allows admin", giveMissingDefaultReq{uid: admin, action: "get", path: tc.name + "_p/k", old: map[string]any{}}, true)
			giveMissingDefaultCheck(t, penv, tc.name+" || denies other", giveMissingDefaultReq{uid: uid, action: "get", path: tc.name + "_p/k", old: map[string]any{"k": "ok"}}, false)
		})
	}

	// Existing defaults (text, int, float, bool, list) and the newly supported
	// literal counterparts to the dropped cases above must translate cleanly.
	regBody := fmt.Sprintf(`
    match /reg/{id} {
      allow get: if resource.data.get('tag', '%s') == '%s'
                 && resource.data.get('count', 0) + 1 <= 5
                 && resource.data.get('rate', 1.5) < 2.0
                 && '%s' in resource.data.get('tags', ['%s'])
                 && !request.auth.token.get('blocked', false)
                 && resource.data.get('options', {}).get('mode', '%s') == '%s'
                 && resource.data.get(['options', 'mode'], '%s') == '%s'
                 && resource.data.get('k', null) == null;
    }`, val, val, val, val, val, val, val, val)
	renv := giveMissingDefaultImport(t, regBody, true)
	giveMissingDefaultCheck(t, renv, "existing defaults all missing", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: "reg/1", old: map[string]any{}}, true)
	giveMissingDefaultCheck(t, renv, "existing defaults blocked=true", giveMissingDefaultReq{uid: uid, token: map[string]any{"blocked": true}, action: "get", path: "reg/1", old: map[string]any{}}, false)
	giveMissingDefaultCheck(t, renv, "existing defaults count=5", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: "reg/1", old: map[string]any{"count": 5}}, false)
	giveMissingDefaultCheck(t, renv, "existing defaults options non-map denies", giveMissingDefaultReq{uid: uid, token: map[string]any{}, action: "get", path: "reg/1", old: map[string]any{"options": "bad"}}, false)
}

// TestGiveMissingDefaultBoundaries distinguishes absent keys from an absent
// receiver. A list of names walks maps only, using each name literally.
func TestGiveMissingDefaultBoundaries(t *testing.T) {
	t.Parallel()
	uid := giveMissingDefaultTok("user")
	key := giveMissingDefaultTok("item")
	value := giveMissingDefaultTok("gold")
	type doc = map[string]any
	t.Run("null type", func(t *testing.T) {
		body := fmt.Sprintf(`
    match /types/{id} {
      allow get: if request.auth.token.get('%[1]s', null) is null;
      allow delete: if !(resource.data.get('%[1]s', null) is null);
    }`, key)
		env := giveMissingDefaultImport(t, body, true)
		for _, tc := range []struct {
			name string
			data doc
			null bool
		}{
			{"absent", doc{}, true},
			{"explicit null", doc{key: nil}, true},
			{"empty string", doc{key: ""}, false},
			{"false", doc{key: false}, false},
			{"zero", doc{key: int64(0)}, false},
		} {
			giveMissingDefaultCheck(t, env, "claim is null "+tc.name, giveMissingDefaultReq{uid: uid, action: "get", path: "types/1", token: tc.data, old: doc{}}, tc.null)
			giveMissingDefaultCheck(t, env, "field not null "+tc.name, giveMissingDefaultReq{uid: uid, action: "delete", path: "types/1", old: tc.data}, !tc.null)
		}
	})
	body := fmt.Sprintf(`
    match /paths/{id} {
      allow get: if resource.data.get(['a', 'b', 'c', '%[1]s'], '') == '%[2]s';
      allow create: if request.resource.data.get(['a.b', '%[1]s'], '') == '%[2]s';
      allow delete: if resource.data.get(['%[1]s', '0'], 'absent') == 'absent';
    }
    match /pairs/{id} {
      allow update: if resource.data.sub.get('%[1]s', null) == request.resource.data.sub.get('%[1]s', null);
    }`, key, value)
	env := giveMissingDefaultImport(t, body, true)
	for _, tc := range []struct {
		name, action string
		old          doc
		want         bool
	}{
		{"four names", "get", doc{"a": doc{"b": doc{"c": doc{key: value}}}}, true},
		{"third is not the leaf", "get", doc{"a": doc{"b": doc{"c": value}}}, false},
		{"a list has no named keys", "delete", doc{key: []any{value}}, true},
		{"zero is a map key", "delete", doc{key: doc{"0": value}}, false},
	} {
		giveMissingDefaultCheck(t, env, tc.name, giveMissingDefaultReq{uid: uid, action: tc.action, path: "paths/1", old: tc.old}, tc.want)
	}
	for _, literal := range []bool{true, false} {
		dotted, split := value, "other"
		if !literal {
			dotted, split = split, dotted
		}
		next := doc{"a.b": doc{key: dotted}, "a": doc{"b": doc{key: split}}}
		giveMissingDefaultCheck(t, env, "literal dotted key", giveMissingDefaultReq{uid: uid, action: "create", path: "paths/1", next: next}, literal)
	}

	empty := doc{"sub": doc{}}
	explicit := doc{"sub": doc{key: nil}}
	set := doc{"sub": doc{key: value}}
	for _, tc := range []struct {
		name      string
		old, next doc
		want      bool
	}{
		{"two absent leaves", empty, empty, true},
		{"absent and null leaves", empty, explicit, true},
		{"same value", set, set, true},
		{"changed value", set, empty, false},
		{"missing left receiver", doc{}, explicit, false},
		{"missing right receiver", empty, doc{}, false},
		{"missing both receivers", doc{}, doc{}, false},
		{"null receiver", doc{"sub": nil}, empty, false},
		{"scalar receiver", empty, doc{"sub": value}, false},
	} {
		giveMissingDefaultCheck(t, env, tc.name, giveMissingDefaultReq{uid: uid, action: "update", path: "pairs/1", old: tc.old, next: tc.next}, tc.want)
	}

	// Only chained map defaults are required. If a standalone map test
	// translates, a present non-map must still never match.
	standalone := giveMissingDefaultImport(t, "    match /single/{id} { allow get: if resource.data.get('opts', {}) is map; }", false)
	for _, v := range []any{value, []any{value}, nil} {
		giveMissingDefaultCheck(t, standalone, "non-map standalone", giveMissingDefaultReq{uid: uid, action: "get", path: "single/1", old: doc{"opts": v}}, false)
	}
}
