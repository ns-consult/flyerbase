package dataapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

var findKeyOfMapNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

func findKeyOfMapID(prefix string) string {
	return fmt.Sprintf("%s_%x", prefix, 10000+rand.IntN(900000))
}

type findKeyOfMapEnv struct {
	t   *testing.T
	res *firestore.Result
	rs  *rules.RuleSet
	m   *firestore.Manifest
	src string
}

func findKeyOfMapLoad(t *testing.T, body string) findKeyOfMapEnv {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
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
	return findKeyOfMapEnv{t: t, res: res, rs: rs, m: m, src: src}
}

func (e findKeyOfMapEnv) requireFull() {
	e.t.Helper()
	r := e.res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		e.t.Fatalf("rules not translated in full (%d/%d):\n%s\n%s", r.Translated, r.Allows, r.Markdown(), e.src)
	}
}

func (e findKeyOfMapEnv) decide(action, path, uid string, claims map[string]any, docs map[string]map[string]any, old, next map[string]any) bool {
	e.t.Helper()
	eng := rules.New(e.rs)
	eng.Loader = newCaseLoader(e.m, docs)
	eng.Now = func() time.Time { return findKeyOfMapNow }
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

func (e findKeyOfMapEnv) ask(c FirestoreCase) bool {
	e.t.Helper()
	if err := c.Check(); err != nil {
		e.t.Fatalf("invalid FirestoreCase: %v", err)
	}
	return AskFirestoreRules(e.t.Context(), e.rs, e.m, c, findKeyOfMapNow)
}

func (e findKeyOfMapEnv) plan(coll, uid string, claims map[string]any, docs map[string]map[string]any) (rules.Plan, rulesFilter, error) {
	e.t.Helper()
	eng := rules.New(e.rs)
	eng.Loader = newCaseLoader(e.m, docs)
	eng.Now = func() time.Time { return findKeyOfMapNow }
	a := &API{Rules: eng, Firestore: e.m}
	p := Principal{AuthType: event.AuthUnauthenticated}
	if uid != "" {
		p = Principal{AuthType: event.AuthUser, ID: uid, UID: uid, Token: claims}
	}
	ctx := context.WithValue(e.t.Context(), storedKey{}, docs)
	rf, err := a.planFilter(ctx, eng, p, coll, 0)
	req, free, perr := a.firestorePlan(ctx, p, coll, coll, ruleQuery{})
	if perr != nil {
		return rules.Plan{Outcome: rules.PlanDenyAll}, rf, err
	}
	if free {
		return rules.Plan{Outcome: rules.PlanAllowAll}, rf, err
	}
	pl, perr := eng.Plan(ctx, req)
	if perr != nil {
		e.t.Fatalf("Plan(%s): %v", coll, perr)
	}
	return pl, rf, err
}

// findKeyOfMapFilterMatches evaluates a single rules.Filter against doc using
// Firestore/SQL semantics so tests can verify a plan never leaks a forbidden doc.
func findKeyOfMapFilterMatches(t *testing.T, f *rules.Filter, doc map[string]any) bool {
	t.Helper()
	if f == nil {
		return false
	}
	switch {
	case f.Const != nil:
		return *f.Const
	case len(f.And) > 0:
		for i := range f.And {
			if !findKeyOfMapFilterMatches(t, &f.And[i], doc) {
				return false
			}
		}
		return true
	case len(f.Or) > 0:
		for i := range f.Or {
			if findKeyOfMapFilterMatches(t, &f.Or[i], doc) {
				return true
			}
		}
		return false
	case f.Not != nil:
		return !findKeyOfMapFilterMatches(t, f.Not, doc)
	}
	v, ok := query.Lookup(doc, f.Field)
	switch f.Op {
	case "has":
		return ok
	case "type":
		if !ok {
			return false
		}
		name, _ := f.Value.(string)
		switch name {
		case "null":
			return v == nil
		case "bool":
			_, is := v.(bool)
			return is
		case "string":
			_, is := v.(string)
			return is
		case "list":
			_, is := v.([]any)
			return is
		case "map":
			_, is := v.(map[string]any)
			return is
		case "number", "int":
			_, is := rules.NumberOf(v)
			return is
		}
	case "array-contains":
		arr, isList := v.([]any)
		if !ok || !isList {
			return false
		}
		return slices.ContainsFunc(arr, func(el any) bool { return findKeyOfMapValEq(el, f.Value) })
	case "==":
		return ok && findKeyOfMapValEq(v, f.Value)
	case "!=":
		return ok && !findKeyOfMapValEq(v, f.Value)
	case "in":
		arr, isList := f.Value.([]any)
		if !ok || !isList {
			return false
		}
		return slices.ContainsFunc(arr, func(el any) bool { return findKeyOfMapValEq(v, el) })
	case "number", "int":
		if !ok {
			return false
		}
		_, is := rules.NumberOf(v)
		return is
	}
	t.Fatalf("unexpected filter op %q in %+v", f.Op, f)
	return false
}

func findKeyOfMapValEq(a, b any) bool {
	if na, ok1 := rules.NumberOf(a); ok1 {
		if nb, ok2 := rules.NumberOf(b); ok2 {
			return na == nb
		}
		return false
	}
	return a == b
}

// TestFindKeyOfMapDataAPIAndReplay checks decideFirestore (verifying no 400
// ErrBadInput on wrong kinds) and AskFirestoreRules (replay) for map and list
// membership across claims, stored/new documents, nested maps, get() documents,
// special keys, non-string keys, and combinations with field[x] and field.keys().
func TestFindKeyOfMapDataAPIAndReplay(t *testing.T) {
	t.Parallel()

	role := fmt.Sprintf("lead.%d", rand.IntN(9000)+1000)
	other := findKeyOfMapID("other")
	specialKey := fmt.Sprintf(`a.b"c/d_%d`, rand.IntN(9000)+1000)
	uid := findKeyOfMapID("u")
	claim := findKeyOfMapID("cl")
	mField := findKeyOfMapID("m")
	meta := findKeyOfMapID("meta")
	who := findKeyOfMapID("who")
	blocked := findKeyOfMapID("blk")
	openField := findKeyOfMapID("open")
	coll := findKeyOfMapID("proj")
	teamColl := findKeyOfMapID("teams")

	body := fmt.Sprintf(`
    match /%s/{id} { allow get: if true; }
    match /%s/{id} {
      allow get: if (request.auth.token.%s in resource.data.%s
                    && resource.data.%s[request.auth.token.%s] == 'owner')
                 || resource.data.%s == true;
      allow create: if request.auth.token.%s in request.resource.data.%s.%s
                    && request.resource.data.%s.%s.keys().hasOnly(['%s', '%s']);
      allow update: if resource.data.%s in get(/databases/$(database)/documents/%s/$(id)).data.%s
                    && !(request.auth.token.%s in request.resource.data.%s);
      allow delete: if !(request.auth.token.%s in resource.data.%s);
    }`,
		teamColl, coll,
		claim, mField, mField, claim, openField,
		claim, meta, mField, meta, mField, role, specialKey,
		who, teamColl, mField, claim, blocked,
		claim, mField,
	)

	env := findKeyOfMapLoad(t, body)
	env.requireFull()

	docPath := coll + "/p1"
	teamPath := teamColl + "/p1"

	// 1. GET: claim in map + index, special key, wrong-kind containers with || open fallback.
	if !env.decide("get", docPath, uid, map[string]any{claim: role}, nil,
		map[string]any{mField: map[string]any{role: "owner"}}, nil) {
		t.Error("get with matching claim key and owner value: want allow")
	}
	if !env.decide("get", docPath, uid, map[string]any{claim: specialKey}, nil,
		map[string]any{mField: map[string]any{specialKey: "owner"}}, nil) {
		t.Error("get with special key (dot/quote/slash): want allow")
	}
	if env.decide("get", docPath, uid, map[string]any{claim: role}, nil,
		map[string]any{mField: map[string]any{role: "viewer"}}, nil) {
		t.Error("get with wrong role value: want deny")
	}
	for _, badClaim := range []any{float64(0), int64(0), true, nil} {
		if env.decide("get", docPath, uid, map[string]any{claim: badClaim}, nil,
			map[string]any{mField: map[string]any{"0": "owner", "true": "owner", "null": "owner"}, openField: false}, nil) {
			t.Errorf("get with non-string claim %#v in map: want deny", badClaim)
		}
		if !env.decide("get", docPath, uid, map[string]any{claim: badClaim}, nil,
			map[string]any{mField: map[string]any{"0": "owner"}, openField: true}, nil) {
			t.Errorf("get with non-string claim %#v || open=true: want allow", badClaim)
		}
	}
	for _, badMembers := range []any{role, int64(42), true, nil, []any{role}} {
		if env.decide("get", docPath, uid, map[string]any{claim: role}, nil,
			map[string]any{mField: badMembers, openField: false}, nil) {
			t.Errorf("get with field=%#v: want deny", badMembers)
		}
		if !env.decide("get", docPath, uid, map[string]any{claim: role}, nil,
			map[string]any{mField: badMembers, openField: true}, nil) {
			t.Errorf("get with field=%#v || open=true: want allow", badMembers)
		}
	}

	// 2. CREATE via AskFirestoreRules (replay): nested new doc map + keys().hasOnly.
	if !env.ask(FirestoreCase{
		UID:       uid,
		Claims:    map[string]any{claim: specialKey},
		Documents: map[string]map[string]any{},
		Writes: []FirestoreWrite{{
			Op:   "create",
			Path: docPath,
			Data: map[string]any{meta: map[string]any{mField: map[string]any{specialKey: nil, role: "owner"}}},
		}},
	}) {
		t.Error("create replay with specialKey in nested map (null val) + hasOnly: want allow")
	}
	if env.ask(FirestoreCase{
		UID:       uid,
		Claims:    map[string]any{claim: specialKey},
		Documents: map[string]map[string]any{},
		Writes: []FirestoreWrite{{
			Op:   "create",
			Path: docPath,
			Data: map[string]any{meta: map[string]any{mField: map[string]any{specialKey: nil, other: "x"}}},
		}},
	}) {
		t.Error("create replay violating keys().hasOnly: want deny")
	}

	// 3. UPDATE via AskFirestoreRules: field in get().data.m && !(claim in next.blocked).
	if !env.ask(FirestoreCase{
		UID:    uid,
		Claims: map[string]any{claim: role},
		Documents: map[string]map[string]any{
			docPath:  {who: other},
			teamPath: {mField: map[string]any{other: nil}},
		},
		Writes: []FirestoreWrite{{
			Op:   "update",
			Path: docPath,
			Data: map[string]any{blocked: map[string]any{other: true}},
		}},
	}) {
		t.Error("update replay with field in get() map && !(claim in next map): want allow")
	}
	if env.ask(FirestoreCase{
		UID:    uid,
		Claims: map[string]any{claim: role},
		Documents: map[string]map[string]any{
			docPath:  {who: other},
			teamPath: {mField: map[string]any{other: nil}},
		},
		Writes: []FirestoreWrite{{
			Op:   "update",
			Path: docPath,
			Data: map[string]any{blocked: map[string]any{role: nil}},
		}},
	}) {
		t.Error("update replay when claim IS in next blocked map (null val): want deny")
	}
	if env.ask(FirestoreCase{
		UID:    uid,
		Claims: map[string]any{claim: role},
		Documents: map[string]map[string]any{
			docPath:  {who: other},
			teamPath: {mField: map[string]any{other: nil}},
		},
		Writes: []FirestoreWrite{{
			Op:   "update",
			Path: docPath,
			Data: map[string]any{blocked: "not-a-map"},
		}},
	}) {
		t.Error("update replay when next blocked field is a text under !: want deny")
	}

	// 4. DELETE: !(claim in resource.data.m) across maps, lists, non-string claims, and bad containers.
	deleteCases := []struct {
		name   string
		claims map[string]any
		old    map[string]any
		want   bool
	}{
		{"map_absent", map[string]any{claim: role}, map[string]any{mField: map[string]any{other: "owner"}}, true},
		{"map_empty", map[string]any{claim: role}, map[string]any{mField: map[string]any{}}, true},
		{"map_present_null", map[string]any{claim: role}, map[string]any{mField: map[string]any{role: nil}}, false},
		{"list_absent", map[string]any{claim: role}, map[string]any{mField: []any{other}}, true},
		{"list_present", map[string]any{claim: role}, map[string]any{mField: []any{role}}, false},
		{"json_num_in_list_match", map[string]any{claim: float64(7)}, map[string]any{mField: []any{int64(7)}}, false},
		{"json_num_in_list_absent", map[string]any{claim: float64(7)}, map[string]any{mField: []any{"7"}}, true},
		{"json_num_in_map_error", map[string]any{claim: float64(0)}, map[string]any{mField: map[string]any{"0": int64(1)}}, false},
		{"missing_field_error", map[string]any{claim: role}, map[string]any{}, false},
		{"text_field_error", map[string]any{claim: role}, map[string]any{mField: other}, false},
		{"int_field_error", map[string]any{claim: role}, map[string]any{mField: int64(1)}, false},
		{"bool_field_error", map[string]any{claim: role}, map[string]any{mField: false}, false},
		{"null_field_error", map[string]any{claim: role}, map[string]any{mField: nil}, false},
	}
	for _, tc := range deleteCases {
		gotDecide := env.decide("delete", docPath, uid, tc.claims, nil, tc.old, nil)
		gotAsk := env.ask(FirestoreCase{
			UID:       uid,
			Claims:    tc.claims,
			Documents: map[string]map[string]any{docPath: tc.old},
			Writes:    []FirestoreWrite{{Op: "delete", Path: docPath}},
		})
		if gotDecide != tc.want || gotAsk != tc.want {
			t.Errorf("delete/%s: decide=%v ask=%v, want %v", tc.name, gotDecide, gotAsk, tc.want)
		}
	}
}

// TestFindKeyOfMapListQueries verifies that list queries under x in field and
// !(x in field) either refuse or produce a filter that matches ONLY documents
// allowed by the rule (never leaking forbidden documents such as maps under !in,
// non-string claims matching numeric lists, or scalar/missing fields), while
// per-document list evaluation agrees with Firestore on every document.
func TestFindKeyOfMapListQueries(t *testing.T) {
	t.Parallel()

	uid := findKeyOfMapID("u")
	role := findKeyOfMapID("r")
	other := findKeyOfMapID("o")
	claim := findKeyOfMapID("cl")
	mField := findKeyOfMapID("m")
	who := findKeyOfMapID("who")
	openField := findKeyOfMapID("open")
	nest := findKeyOfMapID("n")
	num := int64(rand.IntN(50) + 2)
	teamColl := findKeyOfMapID("t")
	baseColl := findKeyOfMapID("lq")

	type listRule struct {
		name      string
		coll      string
		cond      string
		claims    map[string]any
		docs      map[string]map[string]any
		wantAllow func(doc map[string]any) bool
	}

	corpus := []struct {
		name string
		doc  map[string]any
	}{
		{"map_uid_owner", map[string]any{mField: map[string]any{uid: "owner"}, who: uid, openField: false}},
		{"map_role_null", map[string]any{mField: map[string]any{role: nil}, who: role, openField: false}},
		{"map_role_owner", map[string]any{mField: map[string]any{role: "owner"}, who: role, openField: false}},
		{"map_other", map[string]any{mField: map[string]any{other: "owner"}, who: role, openField: false}},
		{"map_num_key", map[string]any{mField: map[string]any{fmt.Sprint(num): int64(1)}, who: num, openField: false}},
		{"map_empty", map[string]any{mField: map[string]any{}, who: role, openField: false}},
		{"list_uid", map[string]any{mField: []any{uid}, who: uid, openField: false}},
		{"list_role", map[string]any{mField: []any{role}, who: role, openField: false}},
		{"list_other", map[string]any{mField: []any{other}, who: role, openField: false}},
		{"list_num", map[string]any{mField: []any{num}, who: num, openField: false}},
		{"list_mixed_num", map[string]any{mField: []any{other, num}, who: num, openField: false}},
		{"list_empty", map[string]any{mField: []any{}, who: role, openField: false}},
		{"text_field", map[string]any{mField: role, who: role, openField: false}},
		{"int_field", map[string]any{mField: int64(1), who: role, openField: false}},
		{"bool_field", map[string]any{mField: true, who: role, openField: false}},
		{"null_field", map[string]any{mField: nil, who: role, openField: false}},
		{"missing_field", map[string]any{who: role, openField: false}},
		{"open_with_bad_field", map[string]any{mField: "nope", who: role, openField: true}},
		{"nested_map_role", map[string]any{nest: map[string]any{mField: map[string]any{role: nil}}, openField: false}},
		{"nested_map_other", map[string]any{nest: map[string]any{mField: map[string]any{other: 1}}, openField: false}},
		{"nested_list_num", map[string]any{nest: map[string]any{mField: []any{num}}, openField: false}},
		{"nested_list_other", map[string]any{nest: map[string]any{mField: []any{other}}, openField: false}},
		{"nested_text", map[string]any{nest: map[string]any{mField: role}, openField: false}},
	}

	inCheck := func(x, container any) (yes, ok bool) {
		switch c := container.(type) {
		case map[string]any:
			s, isStr := x.(string)
			if !isStr {
				return false, false
			}
			_, found := c[s]
			return found, true
		case []any:
			return slices.ContainsFunc(c, func(e any) bool { return findKeyOfMapValEq(e, x) }), true
		default:
			return false, false
		}
	}

	nestedMembers := func(doc map[string]any) (any, bool) {
		a, ok := doc[nest].(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := a[mField]
		return v, ok
	}

	teamDocs := map[string]map[string]any{
		teamColl + "/t1":   {mField: map[string]any{role: "owner"}},
		teamColl + "/tbad": {mField: role},
	}

	listRules := []listRule{
		{
			name: "uid_in_field", coll: baseColl + "_1",
			cond: "request.auth.uid in resource.data." + mField,
			wantAllow: func(doc map[string]any) bool {
				m, exists := doc[mField]
				yes, ok := inCheck(uid, m)
				return exists && ok && yes
			},
		},
		{
			name: "not_uid_in_field", coll: baseColl + "_2",
			cond: "!(request.auth.uid in resource.data." + mField + ")",
			wantAllow: func(doc map[string]any) bool {
				m, exists := doc[mField]
				yes, ok := inCheck(uid, m)
				return exists && ok && !yes
			},
		},
		{
			name: "claim_str_in_field", coll: baseColl + "_3",
			cond:   "request.auth.token." + claim + " in resource.data." + mField,
			claims: map[string]any{claim: role},
			wantAllow: func(doc map[string]any) bool {
				m, exists := doc[mField]
				yes, ok := inCheck(role, m)
				return exists && ok && yes
			},
		},
		{
			name: "not_claim_str_in_field", coll: baseColl + "_4",
			cond:   "!(request.auth.token." + claim + " in resource.data." + mField + ")",
			claims: map[string]any{claim: role},
			wantAllow: func(doc map[string]any) bool {
				m, exists := doc[mField]
				yes, ok := inCheck(role, m)
				return exists && ok && !yes
			},
		},
		{
			name: "not_claim_num_in_field", coll: baseColl + "_5",
			cond:   "!(request.auth.token." + claim + " in resource.data." + mField + ")",
			claims: map[string]any{claim: num},
			wantAllow: func(doc map[string]any) bool {
				m, exists := doc[mField]
				yes, ok := inCheck(num, m)
				return exists && ok && !yes
			},
		},
		{
			name: "not_claim_num_in_nested_field", coll: baseColl + "_6",
			cond:   "!(request.auth.token." + claim + " in resource.data." + nest + "." + mField + ")",
			claims: map[string]any{claim: num},
			wantAllow: func(doc map[string]any) bool {
				m, exists := nestedMembers(doc)
				yes, ok := inCheck(num, m)
				return exists && ok && !yes
			},
		},
		{
			name: "claim_in_nested_field", coll: baseColl + "_7",
			cond:   "request.auth.token." + claim + " in resource.data." + nest + "." + mField,
			claims: map[string]any{claim: role},
			wantAllow: func(doc map[string]any) bool {
				m, exists := nestedMembers(doc)
				yes, ok := inCheck(role, m)
				return exists && ok && yes
			},
		},
		{
			name: "field_in_field", coll: baseColl + "_8",
			cond: "resource.data." + who + " in resource.data." + mField,
			wantAllow: func(doc map[string]any) bool {
				w, wOk := doc[who]
				m, mOk := doc[mField]
				if !wOk || !mOk {
					return false
				}
				yes, ok := inCheck(w, m)
				return ok && yes
			},
		},
		{
			name: "not_field_in_field", coll: baseColl + "_9",
			cond: "!(resource.data." + who + " in resource.data." + mField + ")",
			wantAllow: func(doc map[string]any) bool {
				w, wOk := doc[who]
				m, mOk := doc[mField]
				if !wOk || !mOk {
					return false
				}
				yes, ok := inCheck(w, m)
				return ok && !yes
			},
		},
		{
			name: "claim_in_and_index", coll: baseColl + "_10",
			cond:   fmt.Sprintf("request.auth.token.%s in resource.data.%s && resource.data.%s[request.auth.token.%s] == 'owner'", claim, mField, mField, claim),
			claims: map[string]any{claim: role},
			wantAllow: func(doc map[string]any) bool {
				m, ok := doc[mField].(map[string]any)
				if !ok {
					return false
				}
				v, found := m[role]
				return found && v == "owner"
			},
		},
		{
			name: "not_claim_num_or_open", coll: baseColl + "_11",
			cond:   fmt.Sprintf("!(request.auth.token.%s in resource.data.%s) || resource.data.%s == true", claim, mField, openField),
			claims: map[string]any{claim: num},
			wantAllow: func(doc map[string]any) bool {
				if open, _ := doc[openField].(bool); open {
					return true
				}
				m, exists := doc[mField]
				yes, ok := inCheck(num, m)
				return exists && ok && !yes
			},
		},
		{
			name: "claim_in_claim_map_yes", coll: baseColl + "_12",
			cond:      fmt.Sprintf("request.auth.token.%s in request.auth.token.%s", claim, mField),
			claims:    map[string]any{claim: role, mField: map[string]any{role: nil}},
			wantAllow: func(map[string]any) bool { return true },
		},
		{
			name: "claim_in_claim_map_no", coll: baseColl + "_13",
			cond:      fmt.Sprintf("request.auth.token.%s in request.auth.token.%s", claim, mField),
			claims:    map[string]any{claim: role, mField: map[string]any{other: "owner"}},
			wantAllow: func(map[string]any) bool { return false },
		},
		{
			name: "not_claim_in_claim_text_err", coll: baseColl + "_14",
			cond:      fmt.Sprintf("!(request.auth.token.%s in request.auth.token.%s)", claim, mField),
			claims:    map[string]any{claim: role, mField: role},
			wantAllow: func(map[string]any) bool { return false },
		},
		{
			name: "claim_num_in_claim_map_err", coll: baseColl + "_15",
			cond:      fmt.Sprintf("!(request.auth.token.%s in request.auth.token.%s)", claim, mField),
			claims:    map[string]any{claim: num, mField: map[string]any{fmt.Sprint(num): int64(1)}},
			wantAllow: func(map[string]any) bool { return false },
		},
		{
			name: "claim_in_static_get_map_yes", coll: baseColl + "_16",
			cond:      fmt.Sprintf("request.auth.token.%s in get(/databases/$(database)/documents/%s/t1).data.%s", claim, teamColl, mField),
			claims:    map[string]any{claim: role},
			docs:      teamDocs,
			wantAllow: func(map[string]any) bool { return true },
		},
		{
			name: "claim_in_static_get_map_no", coll: baseColl + "_17",
			cond:      fmt.Sprintf("request.auth.token.%s in get(/databases/$(database)/documents/%s/t1).data.%s", claim, teamColl, mField),
			claims:    map[string]any{claim: other},
			docs:      teamDocs,
			wantAllow: func(map[string]any) bool { return false },
		},
		{
			name: "not_claim_in_static_get_text_err", coll: baseColl + "_18",
			cond:      fmt.Sprintf("!(request.auth.token.%s in get(/databases/$(database)/documents/%s/tbad).data.%s)", claim, teamColl, mField),
			claims:    map[string]any{claim: role},
			docs:      teamDocs,
			wantAllow: func(map[string]any) bool { return false },
		},
	}

	rulesText := fmt.Sprintf("    match /%s/{id} { allow get: if true; }\n", teamColl)
	for _, lr := range listRules {
		rulesText += fmt.Sprintf("    match /%s/{id} { allow read: if %s; }\n", lr.coll, lr.cond)
	}
	env := findKeyOfMapLoad(t, rulesText)
	env.requireFull()

	for _, lr := range listRules {
		t.Run(lr.name, func(t *testing.T) {
			pl, rf, planErr := env.plan(lr.coll, uid, lr.claims, lr.docs)
			if planErr != nil && !errors.Is(planErr, ErrDenied) {
				t.Fatalf("planFilter(%s): unexpected error %v", lr.coll, planErr)
			}

			for _, c := range corpus {
				want := lr.wantAllow(c.doc)
				if got := env.decide("list", lr.coll+"/"+c.name, uid, lr.claims, lr.docs, c.doc, nil); got != want {
					t.Errorf("decide(list, %s): got %v, want %v (doc=%v)", c.name, got, want, c.doc)
				}
				if planErr == nil {
					admitted := false
					switch {
					case pl.Outcome == rules.PlanAllowAll || rf.pred == nil:
						admitted = true
					case pl.Outcome == rules.PlanConditional:
						for _, pm := range pl.Permits {
							if pm.Filter != nil && findKeyOfMapFilterMatches(t, pm.Filter, c.doc) {
								admitted = true
								break
							}
						}
					}
					if admitted && !want {
						t.Errorf("list plan leaked forbidden document %s (doc=%v) under %s (outcome=%v, pred=%v)",
							c.name, c.doc, lr.cond, pl.Outcome, rf.pred)
					}
				}
			}
		})
	}
}
