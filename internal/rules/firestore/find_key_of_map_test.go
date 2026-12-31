package firestore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func findKeyOfMapRand(prefix string) string {
	return fmt.Sprintf("%s_%x", prefix, 10000+rand.IntN(900000))
}

func findKeyOfMapTranslate(t *testing.T, body string) (*firestore.Result, *rules.Engine, *firestore.Manifest) {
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
	return res, rules.New(rs), m
}

func findKeyOfMapRequireFull(t *testing.T, res *firestore.Result) {
	t.Helper()
	r := res.Report
	if r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("expected full translation (%d/%d), got translated=%d partial=%d dropped=%d\n%s",
			r.Allows, r.Allows, r.Translated, r.Partial, r.Dropped, r.Markdown())
	}
}

type findKeyOfMapReq struct {
	action    string
	path      string
	uid       string
	claims    map[string]any
	old, next map[string]any
	docs      map[string]map[string]any
}

func findKeyOfMapEval(t *testing.T, eng *rules.Engine, m *firestore.Manifest, r findKeyOfMapReq) bool {
	t.Helper()
	if len(r.docs) > 0 {
		loader := rules.MapLoader{}
		for p, doc := range r.docs {
			ref, _, err := m.Request(firestore.Op{Path: p, Old: doc})
			if err != nil {
				continue
			}
			coll := strings.SplitN(strings.Trim(p, "/"), "/", 2)[0]
			loader[types.NewEntityUID(types.EntityType(ref.Type), types.String(ref.ID))] = rules.Loaded{
				Attrs:   doc,
				Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
			}
		}
		eng.Loader = loader
	} else {
		eng.Loader = nil
	}
	op := firestore.Op{
		Path:    r.path,
		Old:     r.old,
		Next:    r.next,
		UID:     r.uid,
		Token:   r.claims,
		NoToken: r.uid == "",
		Read: func(p string) (map[string]any, error) {
			if r.docs == nil {
				return nil, nil
			}
			return r.docs[p], nil
		},
	}
	ref, rctx, err := m.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", r.path, err)
	}
	subj := rules.Ref{Type: "Guest", ID: "anon", Properties: map[string]any{}}
	if r.uid != "" {
		tok := r.claims
		if tok == nil {
			tok = map[string]any{}
		}
		subj = rules.Ref{Type: "User", ID: r.uid, Properties: map[string]any{"uid": r.uid, "token": m.ShapeToken(tok)}}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	d, err := eng.Evaluate(ctx, rules.Request{Subject: subj, Action: r.action, Resource: ref, Context: rctx})
	if err != nil {
		t.Fatalf("Evaluate(%s %s): %v", r.action, r.path, err)
	}
	return d.Allow
}

// TestFindKeyOfMapDemo prints a deterministic before/after demonstration of
// importing and evaluating rules that check map key membership alongside
// dynamic indexing and across claims, fields, lists, and invalid values.
func TestFindKeyOfMapDemo(t *testing.T) {
	const body = `    match /projects/{id} {
      allow get: if request.auth.uid in resource.data.members
                 && resource.data.members[request.auth.uid] == 'owner';
      allow update: if request.auth.token.role in resource.data.members
                    && resource.data.members[request.auth.token.role] == 'owner';
      allow delete: if resource.data.actor in resource.data.members;
    }`
	res, eng, m := findKeyOfMapTranslate(t, body)

	verdict := func(ok bool) string {
		if ok {
			return "allowed"
		}
		return "refused"
	}

	fmt.Printf("import: %d translated, %d dropped\n", res.Report.Translated, res.Report.Dropped)
	for _, is := range res.Report.Issues {
		fmt.Printf("issue (line %d): %s\n", is.Line, is.Msg)
	}

	getOwner := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: "projects/p1", uid: "alice",
		old: map[string]any{"members": map[string]any{"alice": "owner"}},
	})
	updRoleOwner := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: "projects/p1", uid: "alice",
		claims: map[string]any{"role": "lead"},
		old:    map[string]any{"members": map[string]any{"lead": "owner"}},
		next:   map[string]any{"members": map[string]any{"lead": "owner"}},
	})
	updRoleViewer := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: "projects/p1", uid: "alice",
		claims: map[string]any{"role": "lead"},
		old:    map[string]any{"members": map[string]any{"lead": "viewer"}},
		next:   map[string]any{"members": map[string]any{"lead": "viewer"}},
	})
	delMapNull := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: "projects/p1", uid: "alice",
		old: map[string]any{"actor": "alice", "members": map[string]any{"alice": nil}},
	})
	delList := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: "projects/p1", uid: "alice",
		old: map[string]any{"actor": "alice", "members": []any{"alice"}},
	})
	delIntKey := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: "projects/p1", uid: "alice",
		old: map[string]any{"actor": int64(0), "members": map[string]any{"0": int64(1)}},
	})
	delTextField := findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: "projects/p1", uid: "alice",
		old: map[string]any{"actor": "alice", "members": "alice"},
	})

	fmt.Printf("get projects/p1 uid=alice members={alice:owner} -> %s\n", verdict(getOwner))
	fmt.Printf("update projects/p1 role=lead members={lead:owner} -> %s\n", verdict(updRoleOwner))
	fmt.Printf("update projects/p1 role=lead members={lead:viewer} -> %s\n", verdict(updRoleViewer))
	fmt.Printf("delete projects/p1 actor=alice members={alice:null} -> %s\n", verdict(delMapNull))
	fmt.Printf("delete projects/p1 actor=alice members=[alice] -> %s\n", verdict(delList))
	fmt.Printf("delete projects/p1 actor=0 members={'0':1} -> %s\n", verdict(delIntKey))
	fmt.Printf("delete projects/p1 actor=alice members='alice' -> %s\n", verdict(delTextField))

	findKeyOfMapRequireFull(t, res)
	if !getOwner {
		t.Error("get with uid key owner should be allowed")
	}
	if !updRoleOwner {
		t.Error("update with claim key owner should be allowed")
	}
	if updRoleViewer {
		t.Error("update with claim key viewer should be refused")
	}
	if !delMapNull {
		t.Error("delete with field key in map (null value) should be allowed")
	}
	if !delList {
		t.Error("delete with field value in list should be allowed")
	}
	if delIntKey {
		t.Error("delete with 0 in {'0': 1} should be refused")
	}
	if delTextField {
		t.Error("delete with text container should be refused")
	}
}

// TestFindKeyOfMapValueKindsAndNegation verifies Firestore's answers for
// x in field and !(x in field) across maps (any value including null), lists,
// non-string keys (number, bool, null), missing/scalar/null containers, and
// error isolation under ||, for every kind of x.
func TestFindKeyOfMapValueKindsAndNegation(t *testing.T) {
	key := findKeyOfMapRand("k")
	other := findKeyOfMapRand("other")
	field := findKeyOfMapRand("m")
	actorField := findKeyOfMapRand("who")
	metaField := findKeyOfMapRand("meta")
	orgClaim := findKeyOfMapRand("org")
	claim := findKeyOfMapRand("cl")
	fallback := findKeyOfMapRand("open")
	coll := findKeyOfMapRand("c")
	refColl := findKeyOfMapRand("ref")

	type xSource struct {
		name     string
		expr     string
		action   string
		setVal   func(r *findKeyOfMapReq, v any, present bool)
		onlyText bool
	}

	sources := []xSource{
		{
			name:     "uid",
			expr:     "request.auth.uid",
			action:   "get",
			onlyText: true,
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				if !present {
					r.uid = ""
					return
				}
				r.uid = v.(string)
			},
		},
		{
			name:   "claim",
			expr:   "request.auth.token." + claim,
			action: "get",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.claims = map[string]any{claim: v}
				} else {
					r.claims = map[string]any{}
				}
			},
		},
		{
			name:   "nested_claim",
			expr:   "request.auth.token." + orgClaim + "." + claim,
			action: "get",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.claims = map[string]any{orgClaim: map[string]any{claim: v}}
				} else {
					r.claims = map[string]any{orgClaim: map[string]any{}}
				}
			},
		},
		{
			name:     "path_param",
			expr:     "docId",
			action:   "get",
			onlyText: true,
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.path = coll + "/" + v.(string)
				}
			},
		},
		{
			name:     "resource_id",
			expr:     "resource.id",
			action:   "get",
			onlyText: true,
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.path = coll + "/" + v.(string)
				}
			},
		},
		{
			name:   "doc_field",
			expr:   "resource.data." + actorField,
			action: "get",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.old[actorField] = v
				}
			},
		},
		{
			name:   "nested_doc_field",
			expr:   "resource.data." + metaField + "." + actorField,
			action: "get",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if present {
					r.old[metaField] = map[string]any{actorField: v}
				} else {
					r.old[metaField] = map[string]any{}
				}
			},
		},
		{
			name:   "next_field",
			expr:   "request.resource.data." + actorField,
			action: "update",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				if r.next == nil {
					r.next = map[string]any{}
				}
				if present {
					r.next[actorField] = v
				}
			},
		},
		{
			name:   "get_field",
			expr:   fmt.Sprintf("get(/databases/$(database)/documents/%s/$(docId)).data.%s", refColl, actorField),
			action: "get",
			setVal: func(r *findKeyOfMapReq, v any, present bool) {
				r.uid = other
				doc := map[string]any{}
				if present {
					doc[actorField] = v
				}
				r.docs = map[string]map[string]any{refColl + "/d1": doc}
			},
		},
		{
			name:     "text_literal",
			expr:     "'" + key + "'",
			action:   "get",
			onlyText: true,
			setVal: func(r *findKeyOfMapReq, _ any, _ bool) {
				r.uid = other
			},
		},
	}

	type containerCase struct {
		name    string
		present bool
		val     any
		wantIn  bool
		wantNot bool
	}

	containers := []containerCase{
		{"map_string_val", true, map[string]any{key: "owner"}, true, false},
		{"map_null_val", true, map[string]any{key: nil}, true, false},
		{"map_false_val", true, map[string]any{key: false}, true, false},
		{"map_zero_val", true, map[string]any{key: int64(0)}, true, false},
		{"map_empty_str_val", true, map[string]any{key: ""}, true, false},
		{"map_list_val", true, map[string]any{key: []any{"a"}}, true, false},
		{"map_nested_map_val", true, map[string]any{key: map[string]any{"r": "owner"}}, true, false},
		{"map_other_key_with_val_equal_key", true, map[string]any{other: key}, false, true},
		{"map_nested_key_not_top", true, map[string]any{"outer": map[string]any{key: "owner"}}, false, true},
		{"map_empty", true, map[string]any{}, false, true},
		{"list_match", true, []any{other, key}, true, false},
		{"list_mixed_match", true, []any{int64(7), nil, true, key}, true, false},
		{"list_absent", true, []any{other}, false, true},
		{"list_empty", true, []any{}, false, true},
		{"missing_field", false, nil, false, false},
		{"text_exact", true, key, false, false},
		{"text_substr", true, "pre_" + key + "_post", false, false},
		{"text_empty", true, "", false, false},
		{"int_zero", true, int64(0), false, false},
		{"int_nonzero", true, int64(42), false, false},
		{"float", true, 1.5, false, false},
		{"bool_true", true, true, false, false},
		{"bool_false", true, false, false, false},
		{"null_field", true, nil, false, false},
	}

	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			inBody := fmt.Sprintf(`    match /%s/{docId} { allow get: if true; }
    match /%s/{docId} {
      allow %s: if %s in resource.data.%s;
    }`, refColl, coll, src.action, src.expr, field)
			notBody := fmt.Sprintf(`    match /%s/{docId} { allow get: if true; }
    match /%s/{docId} {
      allow %s: if !(%s in resource.data.%s);
    }`, refColl, coll, src.action, src.expr, field)
			orBody := fmt.Sprintf(`    match /%s/{docId} { allow get: if true; }
    match /%s/{docId} {
      allow %s: if (%s in resource.data.%s) || resource.data.%s == true;
    }`, refColl, coll, src.action, src.expr, field, fallback)

			resIn, engIn, mIn := findKeyOfMapTranslate(t, inBody)
			findKeyOfMapRequireFull(t, resIn)
			resNot, engNot, mNot := findKeyOfMapTranslate(t, notBody)
			findKeyOfMapRequireFull(t, resNot)
			resOr, engOr, mOr := findKeyOfMapTranslate(t, orBody)
			findKeyOfMapRequireFull(t, resOr)

			for _, cc := range containers {
				makeReq := func(withFallback bool) findKeyOfMapReq {
					old := map[string]any{}
					if cc.present {
						old[field] = cc.val
					}
					if withFallback {
						old[fallback] = true
					}
					r := findKeyOfMapReq{action: src.action, path: coll + "/d1", old: old, next: map[string]any{}}
					src.setVal(&r, key, true)
					return r
				}
				if got := findKeyOfMapEval(t, engIn, mIn, makeReq(false)); got != cc.wantIn {
					t.Errorf("%s in %s: got %v, want %v", src.name, cc.name, got, cc.wantIn)
				}
				if got := findKeyOfMapEval(t, engNot, mNot, makeReq(false)); got != cc.wantNot {
					t.Errorf("!(%s in %s): got %v, want %v", src.name, cc.name, got, cc.wantNot)
				}
				if !cc.wantIn && !cc.wantNot {
					if got := findKeyOfMapEval(t, engOr, mOr, makeReq(true)); !got {
						t.Errorf("(%s in %s) || fallback=true: got false, want true", src.name, cc.name)
					}
				}
			}

			if src.name != "path_param" && src.name != "resource_id" && src.name != "text_literal" {
				for _, container := range []any{map[string]any{key: "owner"}, []any{key}} {
					r := findKeyOfMapReq{action: src.action, path: coll + "/d1", old: map[string]any{field: container}, next: map[string]any{}}
					src.setVal(&r, nil, false)
					if findKeyOfMapEval(t, engIn, mIn, r) {
						t.Errorf("missing %s in %T: got true, want false", src.name, container)
					}
					if findKeyOfMapEval(t, engNot, mNot, r) {
						t.Errorf("!(missing %s in %T): got true, want false", src.name, container)
					}
					r.old[fallback] = true
					if !findKeyOfMapEval(t, engOr, mOr, r) {
						t.Errorf("(missing %s in %T) || fallback=true: got false, want true", src.name, container)
					}
				}
			}

			if !src.onlyText {
				strKeyMap := map[string]any{"0": int64(1), "7": int64(1), "1.5": int64(1), "true": int64(1), "false": int64(1), "null": int64(1)}
				nonStrings := []struct {
					label string
					val   any
					list  []any
				}{
					{"int_0", int64(0), []any{int64(0)}},
					{"int_7", int64(7), []any{int64(7)}},
					{"float_1_5", 1.5, []any{1.5}},
					{"bool_true", true, []any{true}},
					{"bool_false", false, []any{false}},
					{"null", nil, []any{nil}},
				}
				for _, ns := range nonStrings {
					rMap := findKeyOfMapReq{action: src.action, path: coll + "/d1", old: map[string]any{field: strKeyMap}, next: map[string]any{}}
					src.setVal(&rMap, ns.val, true)
					if findKeyOfMapEval(t, engIn, mIn, rMap) {
						t.Errorf("%s=%s in map with stringified key: got true, want false", src.name, ns.label)
					}
					if findKeyOfMapEval(t, engNot, mNot, rMap) {
						t.Errorf("!(%s=%s in map): got true, want false", src.name, ns.label)
					}
					rMap.old[fallback] = true
					if !findKeyOfMapEval(t, engOr, mOr, rMap) {
						t.Errorf("(%s=%s in map) || fallback=true: got false, want true", src.name, ns.label)
					}

					rList := findKeyOfMapReq{action: src.action, path: coll + "/d1", old: map[string]any{field: ns.list}, next: map[string]any{}}
					src.setVal(&rList, ns.val, true)
					if !findKeyOfMapEval(t, engIn, mIn, rList) {
						t.Errorf("%s=%s in matching list %v: got false, want true", src.name, ns.label, ns.list)
					}
					if findKeyOfMapEval(t, engNot, mNot, rList) {
						t.Errorf("!(%s=%s in matching list %v): got true, want false", src.name, ns.label, ns.list)
					}
				}
				for _, strKey := range []string{"0", "true", "false", "null"} {
					rMap := findKeyOfMapReq{action: src.action, path: coll + "/d1", old: map[string]any{field: strKeyMap}, next: map[string]any{}}
					src.setVal(&rMap, strKey, true)
					if !findKeyOfMapEval(t, engIn, mIn, rMap) {
						t.Errorf("%s=%q in strKeyMap: got false, want true", src.name, strKey)
					}
					if findKeyOfMapEval(t, engNot, mNot, rMap) {
						t.Errorf("!(%s=%q in strKeyMap): got true, want false", src.name, strKey)
					}
				}
			}
		})
	}

	t.Run("literal_zero", func(t *testing.T) {
		body := fmt.Sprintf(`    match /%s/{id} {
      allow get: if 0 in resource.data.%s;
      allow delete: if !(0 in resource.data.%s);
    }`, coll, field, field)
		res, eng, m := findKeyOfMapTranslate(t, body)
		findKeyOfMapRequireFull(t, res)
		if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "/1", uid: other, old: map[string]any{field: map[string]any{"0": int64(1)}}}) {
			t.Error("0 in {'0': 1}: got true, want false")
		}
		if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "/1", uid: other, old: map[string]any{field: map[string]any{"0": int64(1)}}}) {
			t.Error("!(0 in {'0': 1}): got true, want false")
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "/1", uid: other, old: map[string]any{field: []any{int64(0)}}}) {
			t.Error("0 in [0]: got false, want true")
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "/1", uid: other, old: map[string]any{field: []any{"0"}}}) {
			t.Error("!(0 in ['0']): got false, want true")
		}
	})
}

// TestFindKeyOfMapLocationsAndDepth verifies x in field and !(x in field) when
// field lives in resource.data, request.resource.data, request.auth.token, or
// get().data at depth 1, 2, and 3, including via helper functions and let bindings,
// and verifies broken intermediate paths and missing get() documents fail closed.
func TestFindKeyOfMapLocationsAndDepth(t *testing.T) {
	key := findKeyOfMapRand("member")
	other := findKeyOfMapRand("other")
	claim := findKeyOfMapRand("k")
	who := findKeyOfMapRand("who")
	mField := findKeyOfMapRand("m")
	remField := findKeyOfMapRand("rem")
	lvl1 := findKeyOfMapRand("l1")
	lvl2 := findKeyOfMapRand("l2")
	teamColl := findKeyOfMapRand("teams")
	coll := findKeyOfMapRand("proj")

	wrap := func(depth int, val any) map[string]any {
		switch depth {
		case 1:
			return map[string]any{mField: val}
		case 2:
			return map[string]any{lvl1: map[string]any{mField: val}}
		default:
			return map[string]any{lvl1: map[string]any{lvl2: map[string]any{mField: val}}}
		}
	}
	fieldExpr := func(root string, depth int) string {
		switch depth {
		case 1:
			return root + "." + mField
		case 2:
			return root + "." + lvl1 + "." + mField
		default:
			return root + "." + lvl1 + "." + lvl2 + "." + mField
		}
	}

	type locSpec struct {
		name   string
		root   string
		action string
		build  func(depth int, xVal any, container any, present bool) findKeyOfMapReq
	}

	locs := []locSpec{
		{
			name: "resource", root: "resource.data", action: "get",
			build: func(depth int, xVal any, container any, present bool) findKeyOfMapReq {
				old := map[string]any{who: xVal}
				if present {
					for k, v := range wrap(depth, container) {
						old[k] = v
					}
				}
				return findKeyOfMapReq{action: "get", path: coll + "/d1", uid: key, claims: map[string]any{claim: xVal}, old: old}
			},
		},
		{
			name: "request_create", root: "request.resource.data", action: "create",
			build: func(depth int, xVal any, container any, present bool) findKeyOfMapReq {
				next := map[string]any{who: xVal}
				if present {
					for k, v := range wrap(depth, container) {
						next[k] = v
					}
				}
				return findKeyOfMapReq{action: "create", path: coll + "/d1", uid: key, claims: map[string]any{claim: xVal}, next: next}
			},
		},
		{
			name: "claim", root: "request.auth.token", action: "get",
			build: func(depth int, xVal any, container any, present bool) findKeyOfMapReq {
				claims := map[string]any{claim: xVal}
				if present {
					for k, v := range wrap(depth, container) {
						claims[k] = v
					}
				}
				return findKeyOfMapReq{action: "get", path: coll + "/d1", uid: key, claims: claims, old: map[string]any{who: xVal}}
			},
		},
		{
			name: "get_doc", root: fmt.Sprintf("get(/databases/$(database)/documents/%s/$(id)).data", teamColl), action: "get",
			build: func(depth int, xVal any, container any, present bool) findKeyOfMapReq {
				tdoc := map[string]any{}
				if present {
					tdoc = wrap(depth, container)
				}
				return findKeyOfMapReq{
					action: "get", path: coll + "/d1", uid: key,
					claims: map[string]any{claim: xVal},
					old:    map[string]any{who: xVal},
					docs:   map[string]map[string]any{teamColl + "/d1": tdoc},
				}
			},
		},
	}

	xExprs := []struct {
		name       string
		expr       string
		createExpr string
		canNonStr  bool
	}{
		{"claim", "request.auth.token." + claim, "request.auth.token." + claim, true},
		{"field", "resource.data." + who, "request.resource.data." + who, true},
		{"uid", "request.auth.uid", "request.auth.uid", false},
	}

	for _, loc := range locs {
		for _, depth := range []int{1, 2, 3} {
			for _, xe := range xExprs {
				xUse := xe.expr
				if loc.action == "create" {
					xUse = xe.createExpr
				}
				t.Run(fmt.Sprintf("%s_d%d_%s", loc.name, depth, xe.name), func(t *testing.T) {
					fExpr := fieldExpr(loc.root, depth)
					body := fmt.Sprintf(`    function hasMember(m, w) {
      let target = m;
      return w in target;
    }
    match /%s/{id} { allow get: if true; }
    match /%s/{id} {
      allow %s: if hasMember(%s, %s);
    }`, teamColl, coll, loc.action, fExpr, xUse)
					notBody := fmt.Sprintf(`    match /%s/{id} { allow get: if true; }
    match /%s/{id} {
      allow %s: if !(%s in %s);
    }`, teamColl, coll, loc.action, xUse, fExpr)

					resIn, engIn, mIn := findKeyOfMapTranslate(t, body)
					findKeyOfMapRequireFull(t, resIn)
					resNot, engNot, mNot := findKeyOfMapTranslate(t, notBody)
					findKeyOfMapRequireFull(t, resNot)

					// Map with key (null value) -> true / false.
					if !findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, map[string]any{key: nil}, true)) {
						t.Error("map with key (null val): got false, want true")
					}
					if findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, map[string]any{key: nil}, true)) {
						t.Error("!(map with key): got true, want false")
					}
					// Map without key and empty map -> false / true.
					for _, mVal := range []any{map[string]any{other: "owner"}, map[string]any{}} {
						if findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, mVal, true)) {
							t.Errorf("map without key %v: got true, want false", mVal)
						}
						if !findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, mVal, true)) {
							t.Errorf("!(map without key %v): got false, want true", mVal)
						}
					}
					// List with key -> true / false; list without key & empty -> false / true.
					if !findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, []any{other, key}, true)) {
						t.Error("list with key: got false, want true")
					}
					if findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, []any{other, key}, true)) {
						t.Error("!(list with key): got true, want false")
					}
					for _, lVal := range []any{[]any{other}, []any{}} {
						if findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, lVal, true)) {
							t.Errorf("list without key %v: got true, want false", lVal)
						}
						if !findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, lVal, true)) {
							t.Errorf("!(list without key %v): got false, want true", lVal)
						}
					}
					// Non-string x against map vs list at every location and depth.
					if xe.canNonStr {
						for _, ns := range []struct {
							val  any
							skey string
						}{{int64(0), "0"}, {true, "true"}, {nil, "null"}} {
							if findKeyOfMapEval(t, engIn, mIn, loc.build(depth, ns.val, map[string]any{ns.skey: int64(1)}, true)) {
								t.Errorf("%v in map {%q:1}: got true, want false", ns.val, ns.skey)
							}
							if findKeyOfMapEval(t, engNot, mNot, loc.build(depth, ns.val, map[string]any{ns.skey: int64(1)}, true)) {
								t.Errorf("!(%v in map {%q:1}): got true, want false", ns.val, ns.skey)
							}
							if !findKeyOfMapEval(t, engIn, mIn, loc.build(depth, ns.val, []any{ns.val}, true)) {
								t.Errorf("%v in [%v]: got false, want true", ns.val, ns.val)
							}
						}
					}
					// Invalid scalar/null/missing containers -> false / false.
					for _, bad := range []any{key, int64(1), true, nil} {
						if findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, bad, true)) ||
							findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, bad, true)) {
							t.Errorf("invalid container %#v must deny both in and !in", bad)
						}
					}
					if findKeyOfMapEval(t, engIn, mIn, loc.build(depth, key, nil, false)) ||
						findKeyOfMapEval(t, engNot, mNot, loc.build(depth, key, nil, false)) {
						t.Error("missing field must deny both in and !in")
					}
					if depth >= 2 {
						req := loc.build(1, key, nil, false)
						switch loc.name {
						case "resource":
							req.old[lvl1] = "not-a-map"
						case "request_create":
							req.next[lvl1] = "not-a-map"
						case "claim":
							req.claims[lvl1] = "not-a-map"
						case "get_doc":
							req.docs[teamColl+"/d1"] = map[string]any{lvl1: "not-a-map"}
						}
						if findKeyOfMapEval(t, engIn, mIn, req) || findKeyOfMapEval(t, engNot, mNot, req) {
							t.Error("broken intermediate parent must deny both in and !in")
						}
					}
					if loc.name == "get_doc" {
						req := loc.build(depth, key, map[string]any{key: "owner"}, true)
						req.docs = map[string]map[string]any{}
						if findKeyOfMapEval(t, engIn, mIn, req) || findKeyOfMapEval(t, engNot, mNot, req) {
							t.Error("missing get() target must deny both in and !in")
						}
					}
				})
			}
		}
	}

	// On update, resource.data and request.resource.data are checked independently.
	t.Run("update_old_vs_new", func(t *testing.T) {
		body := fmt.Sprintf(`    match /%s/{id} {
      allow update: if request.auth.token.%s in resource.data.%s
                    && !(request.auth.token.%s in request.resource.data.%s);
    }`, coll, claim, mField, claim, remField)
		res, eng, m := findKeyOfMapTranslate(t, body)
		findKeyOfMapRequireFull(t, res)
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "update", path: coll + "/1", uid: other,
			claims: map[string]any{claim: key},
			old:    map[string]any{mField: map[string]any{key: "owner"}, remField: map[string]any{key: true}},
			next:   map[string]any{mField: map[string]any{}, remField: map[string]any{other: true}},
		}) {
			t.Error("update should check old field (present) and next field (absent)")
		}
		if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "update", path: coll + "/1", uid: other,
			claims: map[string]any{claim: key},
			old:    map[string]any{mField: map[string]any{key: "owner"}, remField: map[string]any{}},
			next:   map[string]any{mField: map[string]any{key: "owner"}, remField: map[string]any{key: nil}},
		}) {
			t.Error("update should deny when key is in next removed map")
		}
	})
}

// TestFindKeyOfMapSpecialKeys verifies that keys with dots, single/double quotes,
// slashes, empty strings, and encoding-like prefixes are treated as single flat
// map keys across literals, uid, claims, document fields, and path wildcards,
// across resource/request/claim/get() maps and alongside field[x].
func TestFindKeyOfMapSpecialKeys(t *testing.T) {
	p1 := findKeyOfMapRand("a")
	p2 := findKeyOfMapRand("b")
	dotKey := p1 + "." + p2
	slashKey := p1 + "/" + p2
	dquoteKey := p1 + `"` + p2
	squoteKey := p1 + "'" + p2
	comboKey := p1 + `.` + p2 + `"` + p1 + `'/` + p2
	encKey := "s:" + p1
	claim := findKeyOfMapRand("k")
	who := findKeyOfMapRand("who")
	mField := findKeyOfMapRand("m")
	nest := findKeyOfMapRand("n")
	coll := findKeyOfMapRand("sp")
	teamColl := findKeyOfMapRand("tm")

	body := fmt.Sprintf(`    match /%s/{id} { allow get: if true; }
    match /%s_dot/{id} {
      allow get: if '%s' in resource.data.%s;
      allow delete: if !('%s' in resource.data.%s);
    }
    match /%s_slash/{id} {
      allow get: if '%s' in resource.data.%s;
      allow delete: if !('%s' in resource.data.%s);
    }
    match /%s_dq/{id} {
      allow get: if '%s' in resource.data.%s;
      allow delete: if !('%s' in resource.data.%s);
    }
    match /%s_sq/{id} {
      allow get: if '%s' in resource.data.%s;
      allow delete: if !('%s' in resource.data.%s);
    }
    match /%s_empty/{id} {
      allow get: if '' in resource.data.%s;
      allow delete: if !('' in resource.data.%s);
    }
    match /%s_dyn/{id} {
      allow get: if request.auth.token.%s in resource.data.%s.%s
                 && resource.data.%s.%s[request.auth.token.%s] == 'ok';
      allow create: if request.auth.token.%s in request.resource.data.%s;
      allow update: if resource.data.%s in resource.data.%s.%s;
      allow delete: if !(request.auth.token.%s in resource.data.%s.%s);
    }
    match /%s_claim_get/{id} {
      allow get: if request.auth.token.%s in request.auth.token.%s;
      allow update: if request.auth.token.%s in get(/databases/$(database)/documents/%s/$(id)).data.%s;
    }
    match /%s_path/{k} {
      allow get: if k in resource.data.%s;
    }`,
		teamColl,
		coll, dotKey, mField, dotKey, mField,
		coll, slashKey, mField, slashKey, mField,
		coll, dquoteKey, mField, dquoteKey, mField,
		coll, strings.ReplaceAll(squoteKey, "'", `\'`), mField, strings.ReplaceAll(squoteKey, "'", `\'`), mField,
		coll, mField, mField,
		coll, claim, nest, mField, nest, mField, claim,
		claim, mField,
		who, nest, mField,
		claim, nest, mField,
		coll, claim, mField, claim, teamColl, mField,
		coll, mField,
	)

	res, eng, m := findKeyOfMapTranslate(t, body)
	findKeyOfMapRequireFull(t, res)

	// Dotted key matches flat {"a.b": nil}, NOT nested {"a": {"b": "owner"}}.
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_dot/1", uid: "u", old: map[string]any{mField: map[string]any{dotKey: nil}}}) {
		t.Error("literal dot key in flat map: want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_dot/1", uid: "u", old: map[string]any{mField: map[string]any{p1: map[string]any{p2: "owner"}}}}) {
		t.Error("literal dot key must not match nested map")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "_dot/1", uid: "u", old: map[string]any{mField: map[string]any{p1: map[string]any{p2: "owner"}}}}) {
		t.Error("!(literal dot key) on nested map: want true")
	}

	// Slash key matches flat {"a/b": nil}, NOT nested {"a": {"b": "owner"}}.
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_slash/1", uid: "u", old: map[string]any{mField: map[string]any{slashKey: nil}}}) {
		t.Error("literal slash key in flat map: want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_slash/1", uid: "u", old: map[string]any{mField: map[string]any{p1: map[string]any{p2: "owner"}}}}) {
		t.Error("literal slash key must not match nested map")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "_slash/1", uid: "u", old: map[string]any{mField: map[string]any{p1: map[string]any{p2: "owner"}}}}) {
		t.Error("!(literal slash key) on nested map: want true")
	}

	// Quote keys and empty key.
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_dq/1", uid: "u", old: map[string]any{mField: map[string]any{dquoteKey: false}}}) {
		t.Error("double-quote key: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "_dq/1", uid: "u", old: map[string]any{mField: map[string]any{squoteKey: false}}}) {
		t.Error("!(double-quote key) when only single-quote key exists: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_sq/1", uid: "u", old: map[string]any{mField: map[string]any{squoteKey: int64(0)}}}) {
		t.Error("single-quote key: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "get", path: coll + "_empty/1", uid: "u", old: map[string]any{mField: map[string]any{"": nil}}}) {
		t.Error("empty string key: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{action: "delete", path: coll + "_empty/1", uid: "u", old: map[string]any{mField: map[string]any{"x": nil}}}) {
		t.Error("!(empty string key) when absent: want true")
	}

	// Dynamic special keys across resource, request, claim, get(), and field[x].
	for _, k := range []string{dotKey, slashKey, dquoteKey, squoteKey, comboKey, encKey, ""} {
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "get", path: coll + "_dyn/1", uid: "u",
			claims: map[string]any{claim: k},
			old:    map[string]any{nest: map[string]any{mField: map[string]any{k: "ok"}}},
		}) {
			t.Errorf("claim=%q in nested map && map[claim]=='ok': want true", k)
		}
		if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "get", path: coll + "_dyn/1", uid: "u",
			claims: map[string]any{claim: k},
			old:    map[string]any{nest: map[string]any{mField: map[string]any{k: "no"}}},
		}) {
			t.Errorf("claim=%q with wrong value: want false", k)
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "create", path: coll + "_dyn/1", uid: "u",
			claims: map[string]any{claim: k},
			next:   map[string]any{mField: map[string]any{k: nil}},
		}) {
			t.Errorf("create claim=%q in new doc map: want true", k)
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "update", path: coll + "_dyn/1", uid: "u",
			old:  map[string]any{who: k, nest: map[string]any{mField: map[string]any{k: nil}}},
			next: map[string]any{},
		}) {
			t.Errorf("doc field=%q in nested map: want true", k)
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "delete", path: coll + "_dyn/1", uid: "u",
			claims: map[string]any{claim: k},
			old:    map[string]any{nest: map[string]any{mField: map[string]any{p1: map[string]any{p2: "ok"}}}},
		}) {
			t.Errorf("!(claim=%q in nested non-matching map): want true", k)
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "get", path: coll + "_claim_get/1", uid: "u",
			claims: map[string]any{claim: k, mField: map[string]any{k: nil}},
			old:    map[string]any{},
		}) {
			t.Errorf("claim=%q in claim map: want true", k)
		}
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "update", path: coll + "_claim_get/1", uid: "u",
			claims: map[string]any{claim: k},
			old:    map[string]any{}, next: map[string]any{},
			docs: map[string]map[string]any{teamColl + "/1": {mField: map[string]any{k: nil}}},
		}) {
			t.Errorf("claim=%q in get() map: want true", k)
		}
	}

	for _, k := range []string{dotKey, dquoteKey, squoteKey, encKey} {
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: "get", path: coll + "_path/" + k, uid: "u",
			old: map[string]any{mField: map[string]any{k: "owner"}},
		}) {
			t.Errorf("path param=%q in map: want true", k)
		}
	}
}

// TestFindKeyOfMapBesideIndexAndKeys verifies that x in field works alongside
// field[x], field.keys(), field.get(x, default), static field.key,
// field[x] in otherField, ternaries, and multiple fields in the same rule
// (in either order) and in sibling rules.
func TestFindKeyOfMapBesideIndexAndKeys(t *testing.T) {
	k1 := findKeyOfMapRand("u")
	k2 := findKeyOfMapRand("v")
	roleOK := findKeyOfMapRand("owner")
	roleBad := findKeyOfMapRand("viewer")
	claim := findKeyOfMapRand("cl")
	who := findKeyOfMapRand("who")
	mField := findKeyOfMapRand("m")
	m2Field := findKeyOfMapRand("m2")
	meta := findKeyOfMapRand("meta")
	allowed := findKeyOfMapRand("allow")
	flag := findKeyOfMapRand("flag")
	teamField := findKeyOfMapRand("team")
	coll := findKeyOfMapRand("combo")
	teamColl := findKeyOfMapRand("team")

	body := fmt.Sprintf(`    match /%s/{id} { allow get: if true; }
    match /%s_doc/{id} {
      allow get: if request.auth.token.%s in resource.data.%s
                 && resource.data.%s[request.auth.token.%s] == '%s'
                 && resource.data.%s.keys().hasOnly(['%s', '%s']);
      allow create: if request.resource.data.%s[request.auth.token.%s] == '%s'
                    && request.auth.token.%s in request.resource.data.%s
                    && '%s' in request.resource.data.%s.keys();
      allow update: if !(resource.data.%s in resource.data.%s)
                    || resource.data.%s[resource.data.%s] != '%s';
      allow delete: if request.auth.token.%s in resource.data.%s
                    && resource.data.%s.%s == '%s';
    }
    match /%s_read_static/{id} {
      allow read: if request.auth.token.%s in resource.data.%s
                  && resource.data.%s.%s == '%s';
    }
    match /%s_claim/{id} {
      allow get: if request.auth.token.%s in request.auth.token.%s
                 && request.auth.token.%s[request.auth.token.%s] == '%s'
                 && request.auth.token.%s.keys().hasAll(['%s']);
    }
    match /%s_get/{id} {
      allow get: if request.auth.token.%s in get(/databases/$(database)/documents/%s/$(resource.data.%s)).data.%s
                 && get(/databases/$(database)/documents/%s/$(resource.data.%s)).data.%s[request.auth.token.%s] == '%s'
                 && get(/databases/$(database)/documents/%s/$(resource.data.%s)).data.%s.keys().hasAny(['%s', '%s']);
    }
    match /%s_nested/{id} {
      allow read: if resource.data.%s in resource.data.%s.%s
                  && resource.data.%s.%s[resource.data.%s] == '%s'
                  && resource.data.%s.%s.keys().hasOnly(['%s', '%s']);
    }
    match /%s_pickin/{id} {
      allow get: if resource.data.%s[request.auth.uid] in resource.data.%s;
      allow delete: if !(resource.data.%s[request.auth.uid] in resource.data.%s);
    }
    match /%s_siblings/{id} {
      allow get: if request.auth.uid in resource.data.%s || request.auth.token.%s in resource.data.%s;
      allow update: if resource.data.%s[request.auth.token.%s] == '%s';
      allow delete: if resource.data.%s.keys().hasOnly(['%s']);
    }
    match /%s_extra/{id} {
      allow get: if request.auth.token.%s in (resource.data.%s ? resource.data.%s : resource.data.%s);
      allow update: if request.auth.token.%s in resource.data.%s && request.auth.uid in resource.data.%s;
      allow delete: if request.auth.token.%s in resource.data.%s && request.auth.token.%s in resource.data.%s.keys();
    }`,
		teamColl,
		coll, claim, mField, mField, claim, roleOK, mField, k1, k2,
		mField, claim, roleOK, claim, mField, k1, mField,
		who, mField, mField, who, roleBad,
		claim, mField, mField, k1, roleOK,
		coll, claim, mField, mField, k1, roleOK,
		coll, claim, mField, mField, claim, roleOK, mField, k1,
		coll, claim, teamColl, teamField, mField, teamColl, teamField, mField, claim, roleOK, teamColl, teamField, mField, k1, k2,
		coll, who, meta, mField, meta, mField, who, roleOK, meta, mField, k1, k2,
		coll, mField, allowed, mField, allowed,
		coll, mField, claim, mField, mField, claim, roleOK, mField, k1,
		coll, claim, flag, mField, m2Field,
		claim, mField, m2Field,
		claim, mField, claim, mField,
	)

	res, eng, m := findKeyOfMapTranslate(t, body)
	findKeyOfMapRequireFull(t, res)

	// 1. doc: in + index + keys().hasOnly
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: roleOK, k2: roleBad}},
	}) {
		t.Error("doc get (in + index + hasOnly): want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: roleOK, "extra": roleBad}},
	}) {
		t.Error("doc get with extra key violating hasOnly: want false")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: []any{k1}},
	}) {
		t.Error("doc get when field is a list (index/keys fail): want false")
	}

	// 2. create: reversed order index && in && key in keys()
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "create", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k1},
		next:   map[string]any{mField: map[string]any{k1: roleOK}},
	}) {
		t.Error("doc create (index + in + keys): want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "create", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k2},
		next:   map[string]any{mField: map[string]any{k2: roleOK}},
	}) {
		t.Error("doc create missing k1 from keys(): want false")
	}

	// 3. update: !(who in m) || m[who] != roleBad
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_doc/1", uid: k1,
		old: map[string]any{who: k1, mField: map[string]any{k2: roleBad}}, next: map[string]any{},
	}) {
		t.Error("update when absent from map (!(in) branch): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_doc/1", uid: k1,
		old: map[string]any{who: k1, mField: map[string]any{k1: roleOK}}, next: map[string]any{},
	}) {
		t.Error("update when present with non-bad role: want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_doc/1", uid: k1,
		old: map[string]any{who: k1, mField: map[string]any{k1: roleBad}}, next: map[string]any{},
	}) {
		t.Error("update when present with bad role: want false")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_doc/1", uid: k1,
		old: map[string]any{who: k1, mField: "not-a-map"}, next: map[string]any{},
	}) {
		t.Error("update when field is a text: want false")
	}

	// 4. delete & read: claim in m && m.<k1> == roleOK (static member beside dynamic in)
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_doc/1", uid: k1,
		claims: map[string]any{claim: k2},
		old:    map[string]any{mField: map[string]any{k1: roleOK, k2: nil}},
	}) {
		t.Error("delete with claim in map && static member: want true")
	}
	for _, act := range []string{"get", "list"} {
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: act, path: coll + "_read_static/1", uid: k1,
			claims: map[string]any{claim: k2},
			old:    map[string]any{mField: map[string]any{k1: roleOK, k2: nil}},
		}) {
			t.Errorf("read (%s) with claim in map && static member: want true", act)
		}
	}

	// 5. claim map: in + index + keys
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_claim/1", uid: k1,
		claims: map[string]any{claim: k1, mField: map[string]any{k1: roleOK}},
		old:    map[string]any{},
	}) {
		t.Error("claim map (in + index + keys): want true")
	}

	// 6. get() doc map via resource.data.team: in + index + keys
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_get/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{teamField: "t9"},
		docs:   map[string]map[string]any{teamColl + "/t9": {mField: map[string]any{k1: roleOK}}},
	}) {
		t.Error("get() map (in + index + keys): want true")
	}

	// 7. nested map with allow read (tests both get and list per-doc evaluation)
	for _, act := range []string{"get", "list"} {
		if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
			action: act, path: coll + "_nested/1", uid: k1,
			old: map[string]any{who: k1, meta: map[string]any{mField: map[string]any{k1: roleOK}}},
		}) {
			t.Errorf("nested %s (in + index + keys): want true", act)
		}
	}

	// 8. field[x] in otherField (where otherField is a map or list)
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_pickin/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: roleOK}, allowed: map[string]any{roleOK: nil}},
	}) {
		t.Error("map[uid] in allowed (map): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_pickin/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: roleOK}, allowed: []any{roleOK}},
	}) {
		t.Error("map[uid] in allowed (list): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_pickin/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: roleBad}, allowed: map[string]any{roleOK: true}},
	}) {
		t.Error("!(map[uid] in allowed) when role absent from map: want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_pickin/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: int64(0)}, allowed: map[string]any{"0": true}},
	}) {
		t.Error("map[uid]=0 in {'0': true}: want false")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_pickin/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: roleOK}, allowed: roleOK},
	}) {
		t.Error("!(map[uid] in text): want false")
	}

	// 9. Sibling rules sharing the same field (uid || claim in same field, plus index and keys)
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_siblings/1", uid: k2,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: roleBad}},
	}) {
		t.Error("sibling get (claim in map): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_siblings/1", uid: k2,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: []any{k1}},
	}) {
		t.Error("sibling get (claim in list): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_siblings/1", uid: k2,
		claims: map[string]any{claim: int64(7)},
		old:    map[string]any{mField: []any{int64(7)}},
	}) {
		t.Error("sibling get (int claim in int list): want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_siblings/1", uid: k2,
		claims: map[string]any{claim: int64(7)},
		old:    map[string]any{mField: map[string]any{"7": int64(1)}},
	}) {
		t.Error("sibling get (int claim in {'7':1}): want false")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_siblings/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: roleOK}},
		next:   map[string]any{},
	}) {
		t.Error("sibling update (map[claim] == roleOK): want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_siblings/1", uid: k1,
		old: map[string]any{mField: map[string]any{k1: roleBad}},
	}) {
		t.Error("sibling delete (map.keys().hasOnly): want true")
	}

	// 10. Ternary, two fields (map + list), and x in m && x in m.keys().
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_extra/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{flag: true, mField: map[string]any{k1: nil}, m2Field: "bad"},
	}) {
		t.Error("ternary selecting map with key: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: coll + "_extra/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{flag: false, mField: "bad", m2Field: []any{k1}},
	}) {
		t.Error("ternary selecting list with key: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "update", path: coll + "_extra/1", uid: k2,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: nil}, m2Field: []any{k2}},
		next:   map[string]any{},
	}) {
		t.Error("two fields (map && list) in one rule: want true")
	}
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_extra/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: map[string]any{k1: nil}},
	}) {
		t.Error("claim in map && claim in map.keys(): want true")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "delete", path: coll + "_extra/1", uid: k1,
		claims: map[string]any{claim: k1},
		old:    map[string]any{mField: []any{k1}},
	}) {
		t.Error("claim in list && claim in list.keys(): want false")
	}
}

// TestFindKeyOfMapOldImportUnchanged verifies that rulesets imported before
// this change continue to load and behave as they did until re-imported, and
// that importing the same rules file again enables map key checks.
func TestFindKeyOfMapOldImportUnchanged(t *testing.T) {
	role := findKeyOfMapRand("lead")
	uid := findKeyOfMapRand("u")

	dir := t.TempDir()
	for name, text := range map[string]string{
		"paths.json": `{
  "version": 1,
  "source": "legacy.rules",
  "types": [
    {
      "name": "Projects",
      "template": "projects/{id}",
      "collection": "projects",
      "fields": {
        "members": {"kind": "Set", "elem": {"kind": "String"}}
      }
    }
  ],
  "matches": ["projects/{id}"],
  "token": {
    "role": {"kind": "String"}
  }
}`,
		"schema.cedarschema": `entity Collection;
entity User = {
  "uid"?: String,
  "token"?: {
    "role"?: String,
  },
};
entity Guest;
entity Agent = { "onBehalfOf"?: String };
entity Workload;

type Projects__Data = {
  "__keys__"?: Set<String>,
  "members"?: Set<String>,
};
entity Projects in [Collection] = {
  "__keys__"?: Set<String>,
  "__next__"?: Projects__Data,
  "members"?: Set<String>,
};
type FirestoreContext = {
  "now": datetime,
  "params"?: { "id"?: String },
  "updateMask"?: Set<String>,
  "limit"?: Long,
  "offset"?: Long,
  "search"?: Bool,
};
action get, list, create, update, delete appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [Projects],
  context: FirestoreContext,
};
`,
		"policies.cedar": `@id("fs-L4-Projects")
permit (
  principal is User,
  action == Action::"get",
  resource is Projects
)
when {
  principal has token && principal.token has role && resource has members && resource.members.contains(principal.token.role)
};
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("legacy LoadDir failed: %v", err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("legacy LoadManifest failed: %v", err)
	}
	eng := rules.New(rs)

	// Old import still allows a list and still refuses a map.
	if !findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: "projects/p1", uid: uid,
		claims: map[string]any{"role": role},
		old:    map[string]any{"members": []any{role}},
	}) {
		t.Error("old import should still allow list membership")
	}
	if findKeyOfMapEval(t, eng, m, findKeyOfMapReq{
		action: "get", path: "projects/p1", uid: uid,
		claims: map[string]any{"role": role},
		old:    map[string]any{"members": map[string]any{role: "owner"}},
	}) {
		t.Error("old import should stay as it was (refusing map) until re-imported")
	}

	// Re-importing the same rule enables map membership while keeping list membership.
	newRes, newEng, newM := findKeyOfMapTranslate(t, `    match /projects/{id} {
      allow get: if request.auth.token.role in resource.data.members;
    }`)
	findKeyOfMapRequireFull(t, newRes)
	if !findKeyOfMapEval(t, newEng, newM, findKeyOfMapReq{
		action: "get", path: "projects/p1", uid: uid,
		claims: map[string]any{"role": role},
		old:    map[string]any{"members": []any{role}},
	}) {
		t.Error("re-imported rule should allow list membership")
	}
	if !findKeyOfMapEval(t, newEng, newM, findKeyOfMapReq{
		action: "get", path: "projects/p1", uid: uid,
		claims: map[string]any{"role": role},
		old:    map[string]any{"members": map[string]any{role: nil}},
	}) {
		t.Error("re-imported rule should allow map key membership")
	}
}
