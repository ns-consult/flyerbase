package firestore

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const emptyListHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

func emptyListImport(t *testing.T, lines ...string) (*Result, *rules.Engine) {
	t.Helper()
	src := emptyListHead + strings.Join(lines, "\n") + "\n  }\n}\n"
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

func emptyListWhole(t *testing.T, res *Result) {
	t.Helper()
	if r := res.Report; len(r.Issues) != 0 || r.Translated != r.Allows || r.Dropped != 0 || r.Partial != 0 {
		t.Fatalf("expected all %d rules translated cleanly, got translated=%d partial=%d dropped=%d issues=%+v\n%s",
			r.Allows, r.Translated, r.Partial, r.Dropped, r.Issues, r.Markdown())
	}
}

func emptyListAsk(t *testing.T, res *Result, eng *rules.Engine, who rules.Ref, action string, op Op, mask []string) bool {
	t.Helper()
	if who.Type == "User" && op.UID == "" {
		op.UID, _ = who.Properties["uid"].(string)
	}
	ref, rctx, err := res.Manifest.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	if mask != nil {
		um := make([]any, len(mask))
		for i, f := range mask {
			um[i] = f
		}
		rctx["updateMask"] = um
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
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

func emptyListRand(prefix string) string {
	return fmt.Sprintf("%s%x", prefix, 1000+rand.Uint64N(900000))
}

// TestEmptyListGetDefault checks empty list as the default of map.get():
// x in m.get('members', []), m.get('members', []).hasAny(['a']), and
// m.get('members', []).size() == 0 (plus negations, other size/has forms,
// request.resource.data, token claims, nested maps, get().data, helper
// functions, and numeric lists). A missing field is an empty list; null or a
// non-empty text makes the rule say no.
func TestEmptyListGetDefault(t *testing.T) {
	aliceID := emptyListRand("alice_")
	bobID := emptyListRand("bob_")
	tagA := emptyListRand("tagA_")
	tagB := emptyListRand("tagB_")
	tagC := emptyListRand("tagC_")

	alice := user(aliceID, nil)
	bob := user(bobID, nil)

	res, eng := emptyListImport(t,
		`function docMembers(m) { return m.get('members', []); }`,
		`match /in_doc/{id} { allow get: if request.auth.uid in resource.data.get('members', []); }`,
		`match /not_in_doc/{id} { allow get: if !(request.auth.uid in resource.data.get('members', [])); }`,
		fmt.Sprintf(`match /has_any_doc/{id} { allow get: if resource.data.get('members', []).hasAny(['%s', '%s']); }`, tagA, tagB),
		fmt.Sprintf(`match /not_has_any_doc/{id} { allow get: if !resource.data.get('members', []).hasAny(['%s']); }`, tagA),
		fmt.Sprintf(`match /has_all_doc/{id} { allow get: if resource.data.get('members', []).hasAll(['%s']); }`, tagA),
		fmt.Sprintf(`match /not_has_all_doc/{id} { allow get: if !resource.data.get('members', []).hasAll(['%s']); }`, tagA),
		fmt.Sprintf(`match /has_only_doc/{id} { allow get: if resource.data.get('members', []).hasOnly(['%s']); }`, tagA),
		fmt.Sprintf(`match /not_has_only_doc/{id} { allow get: if !resource.data.get('members', []).hasOnly(['%s']); }`, tagA),
		`match /get_has_all_empty/{id} { allow get: if resource.data.get('members', []).hasAll([]); }`,
		`match /get_has_only_empty/{id} { allow get: if resource.data.get('members', []).hasOnly([]); }`,
		`match /get_has_any_empty/{id} { allow get: if resource.data.get('members', []).hasAny([]); }`,
		`match /size_eq0/{id} { allow get: if resource.data.get('members', []).size() == 0; }`,
		`match /not_size_eq0/{id} { allow get: if !(resource.data.get('members', []).size() == 0); }`,
		`match /size_ne0/{id} { allow get: if resource.data.get('members', []).size() != 0; }`,
		`match /size_gt0/{id} { allow get: if resource.data.get('members', []).size() > 0; }`,
		`match /not_size_gt0/{id} { allow get: if !(resource.data.get('members', []).size() > 0); }`,
		`match /size_lt1/{id} { allow get: if resource.data.get('members', []).size() < 1; }`,
		`match /size_le0/{id} { allow get: if resource.data.get('members', []).size() <= 0; }`,
		`match /size_ge1/{id} { allow get: if resource.data.get('members', []).size() >= 1; }`,
		`match /size_lt3/{id} { allow get: if resource.data.get('members', []).size() < 3; }`,
		`match /size_le10/{id} { allow get: if resource.data.get('members', []).size() <= 10; }`,
		`match /size_gt1/{id} { allow get: if resource.data.get('members', []).size() > 1; }`,
		`match /next_doc/{id} { allow create: if request.auth.uid in request.resource.data.get('members', []); }`,
		`match /next_size0/{id} { allow create: if request.resource.data.get('members', []).size() == 0; }`,
		`match /fn_doc/{id} { allow get: if request.auth.uid in docMembers(resource.data); }`,
		`match /nested_doc/{id} { allow get: if request.auth.uid in resource.data.meta.get('members', []); }`,
		`match /nested_size0/{id} { allow get: if resource.data.meta.get('members', []).size() == 0; }`,
		fmt.Sprintf(`match /token_in/{id} { allow get: if '%s' in request.auth.token.get('roles', []); }`, tagA),
		fmt.Sprintf(`match /token_not_in/{id} { allow get: if !('%s' in request.auth.token.get('roles', [])); }`, tagA),
		`match /token_size0/{id} { allow get: if request.auth.token.get('roles', []).size() == 0; }`,
		`match /num_in/{id} { allow get: if 7 in resource.data.get('nums', []); }`,
		`match /teams/{tid} { allow get: if false; }`,
		`match /from_team/{id} { allow get: if request.auth.uid in get(/databases/$(database)/documents/teams/$(id)).data.get('members', []); }`,
		`match /from_team_not_in/{id} { allow get: if !(request.auth.uid in get(/databases/$(database)/documents/teams/$(id)).data.get('members', [])); }`,
		`match /from_team_size0/{id} { allow get: if get(/databases/$(database)/documents/teams/$(id)).data.get('members', []).size() == 0; }`,
	)
	emptyListWhole(t, res)

	// 1. x in resource.data.get('members', []) and its negation.
	inCases := []struct {
		name    string
		who     rules.Ref
		doc     map[string]any
		wantIn  bool
		wantNot bool
	}{
		{"missing field is empty list", alice, map[string]any{}, false, true},
		{"empty list", alice, map[string]any{"members": []any{}}, false, true},
		{"member present", alice, map[string]any{"members": []any{aliceID}}, true, false},
		{"other member only", bob, map[string]any{"members": []any{aliceID}}, false, true},
		{"null makes rule say no", alice, map[string]any{"members": nil}, false, false},
		{"text makes rule say no", alice, map[string]any{"members": aliceID}, false, false},
		{"empty text makes rule say no", alice, map[string]any{"members": ""}, false, false},
		{"map makes rule say no", alice, map[string]any{"members": map[string]any{aliceID: 1}}, false, false},
		{"number makes rule say no", alice, map[string]any{"members": 42}, false, false},
		{"guest with missing field", guest, map[string]any{}, false, false},
		{"guest with member list", guest, map[string]any{"members": []any{aliceID}}, false, false},
	}
	for _, tc := range inCases {
		if got := emptyListAsk(t, res, eng, tc.who, "get", Op{Path: "in_doc/d1", Old: tc.doc}, nil); got != tc.wantIn {
			t.Errorf("in_doc (%s): got %v, want %v", tc.name, got, tc.wantIn)
		}
		if got := emptyListAsk(t, res, eng, tc.who, "get", Op{Path: "not_in_doc/d1", Old: tc.doc}, nil); got != tc.wantNot {
			t.Errorf("not_in_doc (%s): got %v, want %v", tc.name, got, tc.wantNot)
		}
	}

	// Helper function wrapper behaves identically.
	if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "fn_doc/d1", Old: map[string]any{}}, nil); got {
		t.Errorf("fn_doc missing: got true, want false")
	}
	if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "fn_doc/d1", Old: map[string]any{"members": []any{aliceID}}}, nil); !got {
		t.Errorf("fn_doc matching: got false, want true")
	}
	if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "fn_doc/d1", Old: map[string]any{"members": aliceID}}, nil); got {
		t.Errorf("fn_doc text: got true, want false")
	}

	// 2. hasAny / !hasAny / hasAll / !hasAll / hasOnly / !hasOnly (and empty-list args) on m.get('members', []).
	hasCases := []struct {
		name      string
		doc       map[string]any
		hasAny    bool
		notAny    bool
		hasAll    bool
		notAll    bool
		hasOnly   bool
		notOnly   bool
		allEmpty  bool
		onlyEmpty bool
		anyEmpty  bool
	}{
		{"missing", map[string]any{}, false, true, false, true, true, false, true, true, false},
		{"empty", map[string]any{"members": []any{}}, false, true, false, true, true, false, true, true, false},
		{"matches A", map[string]any{"members": []any{tagA}}, true, false, true, false, true, false, true, false, false},
		{"matches B only", map[string]any{"members": []any{tagB}}, true, true, false, true, false, true, true, false, false},
		{"matches C only", map[string]any{"members": []any{tagC}}, false, true, false, true, false, true, true, false, false},
		{"null", map[string]any{"members": nil}, false, false, false, false, false, false, false, false, false},
		{"text", map[string]any{"members": tagA}, false, false, false, false, false, false, false, false, false},
		{"empty text", map[string]any{"members": ""}, false, false, false, false, false, false, false, false, false},
		{"map", map[string]any{"members": map[string]any{"a": 1}}, false, false, false, false, false, false, false, false, false},
	}
	for _, tc := range hasCases {
		for _, chk := range []struct {
			coll string
			want bool
		}{
			{"has_any_doc", tc.hasAny},
			{"not_has_any_doc", tc.notAny},
			{"has_all_doc", tc.hasAll},
			{"not_has_all_doc", tc.notAll},
			{"has_only_doc", tc.hasOnly},
			{"not_has_only_doc", tc.notOnly},
			{"get_has_all_empty", tc.allEmpty},
			{"get_has_only_empty", tc.onlyEmpty},
			{"get_has_any_empty", tc.anyEmpty},
		} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: chk.coll + "/d1", Old: tc.doc}, nil); got != chk.want {
				t.Errorf("%s (%s): got %v, want %v", chk.coll, tc.name, got, chk.want)
			}
		}
	}

	// 3. size() comparisons (including negations and non-zero bounds) on m.get('members', []).
	eleven := make([]any, 11)
	for i := range eleven {
		eleven[i] = fmt.Sprintf("m%d", i)
	}
	sizeCases := []struct {
		name   string
		doc    map[string]any
		eq0    bool
		notEq0 bool
		ne0    bool
		notGt0 bool
		lt3    bool
		le10   bool
		gt1    bool
	}{
		{"missing", map[string]any{}, true, false, false, true, true, true, false},
		{"empty", map[string]any{"members": []any{}}, true, false, false, true, true, true, false},
		{"one element", map[string]any{"members": []any{tagA}}, false, true, true, false, true, true, false},
		{"three elements", map[string]any{"members": []any{tagA, tagB, tagC}}, false, true, true, false, false, true, true},
		{"eleven elements", map[string]any{"members": eleven}, false, true, true, false, false, false, true},
		{"null", map[string]any{"members": nil}, false, false, false, false, false, false, false},
		{"non-empty text", map[string]any{"members": "hello"}, false, false, false, false, false, false, false},
		{"empty text", map[string]any{"members": ""}, false, false, false, false, false, false, false},
		{"map", map[string]any{"members": map[string]any{"a": 1}}, false, false, false, false, false, false, false},
	}
	for _, tc := range sizeCases {
		for _, coll := range []string{"size_eq0", "size_lt1", "size_le0"} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: coll + "/d1", Old: tc.doc}, nil); got != tc.eq0 {
				t.Errorf("%s (%s): got %v, want %v", coll, tc.name, got, tc.eq0)
			}
		}
		for _, coll := range []string{"size_ne0", "size_gt0", "size_ge1"} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: coll + "/d1", Old: tc.doc}, nil); got != tc.ne0 {
				t.Errorf("%s (%s): got %v, want %v", coll, tc.name, got, tc.ne0)
			}
		}
		for _, chk := range []struct {
			coll string
			want bool
		}{
			{"not_size_eq0", tc.notEq0},
			{"not_size_gt0", tc.notGt0},
			{"size_lt3", tc.lt3},
			{"size_le10", tc.le10},
			{"size_gt1", tc.gt1},
		} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: chk.coll + "/d1", Old: tc.doc}, nil); got != chk.want {
				t.Errorf("%s (%s): got %v, want %v", chk.coll, tc.name, got, chk.want)
			}
		}
	}

	// 4. request.resource.data.get('members', []).
	for _, tc := range []struct {
		name      string
		next      map[string]any
		wantIn    bool
		wantSize0 bool
	}{
		{"missing", map[string]any{}, false, true},
		{"empty", map[string]any{"members": []any{}}, false, true},
		{"with alice", map[string]any{"members": []any{aliceID}}, true, false},
		{"null", map[string]any{"members": nil}, false, false},
		{"text", map[string]any{"members": aliceID}, false, false},
	} {
		if got := emptyListAsk(t, res, eng, alice, "create", Op{Path: "next_doc/d1", Next: tc.next}, nil); got != tc.wantIn {
			t.Errorf("next_doc (%s): got %v, want %v", tc.name, got, tc.wantIn)
		}
		if got := emptyListAsk(t, res, eng, alice, "create", Op{Path: "next_size0/d1", Next: tc.next}, nil); got != tc.wantSize0 {
			t.Errorf("next_size0 (%s): got %v, want %v", tc.name, got, tc.wantSize0)
		}
	}

	// 5. Nested map resource.data.meta.get('members', []).
	for _, tc := range []struct {
		name      string
		doc       map[string]any
		wantIn    bool
		wantSize0 bool
	}{
		{"outer map missing", map[string]any{}, false, false},
		{"inner field missing", map[string]any{"meta": map[string]any{}}, false, true},
		{"inner empty list", map[string]any{"meta": map[string]any{"members": []any{}}}, false, true},
		{"inner has alice", map[string]any{"meta": map[string]any{"members": []any{aliceID}}}, true, false},
		{"inner null", map[string]any{"meta": map[string]any{"members": nil}}, false, false},
		{"inner text", map[string]any{"meta": map[string]any{"members": aliceID}}, false, false},
	} {
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_doc/d1", Old: tc.doc}, nil); got != tc.wantIn {
			t.Errorf("nested_doc (%s): got %v, want %v", tc.name, got, tc.wantIn)
		}
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_size0/d1", Old: tc.doc}, nil); got != tc.wantSize0 {
			t.Errorf("nested_size0 (%s): got %v, want %v", tc.name, got, tc.wantSize0)
		}
	}

	// 6. Token claims: request.auth.token.get('roles', []).
	for _, tc := range []struct {
		name      string
		tok       map[string]any
		wantIn    bool
		wantNot   bool
		wantSize0 bool
	}{
		{"missing claim", map[string]any{}, false, true, true},
		{"empty claim", map[string]any{"roles": []any{}}, false, true, true},
		{"matching claim", map[string]any{"roles": []any{tagA}}, true, false, false},
		{"null claim", map[string]any{"roles": nil}, false, false, false},
		{"text claim", map[string]any{"roles": tagA}, false, false, false},
	} {
		u := user(aliceID, tc.tok)
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "token_in/d1", Old: map[string]any{}, Token: tc.tok}, nil); got != tc.wantIn {
			t.Errorf("token_in (%s): got %v, want %v", tc.name, got, tc.wantIn)
		}
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "token_not_in/d1", Old: map[string]any{}, Token: tc.tok}, nil); got != tc.wantNot {
			t.Errorf("token_not_in (%s): got %v, want %v", tc.name, got, tc.wantNot)
		}
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "token_size0/d1", Old: map[string]any{}, Token: tc.tok}, nil); got != tc.wantSize0 {
			t.Errorf("token_size0 (%s): got %v, want %v", tc.name, got, tc.wantSize0)
		}
	}

	// 7. Numeric list default: 7 in resource.data.get('nums', []).
	for _, tc := range []struct {
		name string
		doc  map[string]any
		want bool
	}{
		{"missing", map[string]any{}, false},
		{"empty", map[string]any{"nums": []any{}}, false},
		{"contains 7", map[string]any{"nums": []any{7}}, true},
		{"contains 8", map[string]any{"nums": []any{8}}, false},
		{"null", map[string]any{"nums": nil}, false},
		{"text", map[string]any{"nums": "7"}, false},
	} {
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "num_in/d1", Old: tc.doc}, nil); got != tc.want {
			t.Errorf("num_in (%s): got %v, want %v", tc.name, got, tc.want)
		}
	}

	// 8. Looked-up document: get(/databases/.../teams/$(id)).data.get('members', []) with in, !in, and size() == 0.
	coll := []types.EntityUID{types.NewEntityUID("Collection", "teams")}
	teamDocs := map[string]map[string]any{
		"teams/t_yes":   {"members": []any{aliceID}},
		"teams/t_empty": {"members": []any{}},
		"teams/t_miss":  {},
		"teams/t_null":  {"members": nil},
		"teams/t_text":  {"members": aliceID},
	}
	loader := rules.MapLoader{}
	for p, doc := range teamDocs {
		ref, _, err := res.Manifest.Request(Op{Path: p, Old: doc})
		if err != nil {
			t.Fatalf("Manifest.Request(%s): %v", p, err)
		}
		loader[types.NewEntityUID(types.EntityType(ref.Type), types.String(ref.ID))] = rules.Loaded{
			Attrs:   ref.Properties,
			Parents: coll,
		}
	}
	eng.Loader = loader
	readTeam := func(p string) (map[string]any, error) { return teamDocs[p], nil }
	for _, tc := range []struct {
		id        string
		wantIn    bool
		wantNotIn bool
		wantSize0 bool
	}{
		{"t_yes", true, false, false},
		{"t_empty", false, true, true},
		{"t_miss", false, true, true},
		{"t_null", false, false, false},
		{"t_text", false, false, false},
		{"t_absent", false, false, false},
	} {
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "from_team/" + tc.id, Old: map[string]any{}, Read: readTeam}, nil); got != tc.wantIn {
			t.Errorf("from_team/%s: got %v, want %v", tc.id, got, tc.wantIn)
		}
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "from_team_not_in/" + tc.id, Old: map[string]any{}, Read: readTeam}, nil); got != tc.wantNotIn {
			t.Errorf("from_team_not_in/%s: got %v, want %v", tc.id, got, tc.wantNotIn)
		}
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "from_team_size0/" + tc.id, Old: map[string]any{}, Read: readTeam}, nil); got != tc.wantSize0 {
			t.Errorf("from_team_size0/%s: got %v, want %v", tc.id, got, tc.wantSize0)
		}
	}
}

// TestEmptyListHasOps checks hasOnly([]), hasAll([]), and hasAny([]) (and their
// negations) on document lists, token lists, keys(), and affectedKeys().
func TestEmptyListHasOps(t *testing.T) {
	alice := user(emptyListRand("alice_"), nil)
	tok := emptyListRand("item_")

	res, eng := emptyListImport(t,
		`function emptyArr() { return []; }`,
		`match /only_list/{id} { allow get: if resource.data.tags.hasOnly([]); }`,
		`match /not_only_list/{id} { allow get: if !resource.data.tags.hasOnly([]); }`,
		`match /all_list/{id} { allow get: if resource.data.tags.hasAll([]); }`,
		`match /not_all_list/{id} { allow get: if !resource.data.tags.hasAll([]); }`,
		`match /any_list/{id} { allow get: if resource.data.tags.hasAny([]); }`,
		`match /not_any_list/{id} { allow get: if !resource.data.tags.hasAny([]); }`,
		`match /fn_only/{id} { allow get: if resource.data.tags.hasOnly(emptyArr()); }`,
		`match /keys_only/{id} { allow get: if resource.data.keys().hasOnly([]); allow create: if request.resource.data.keys().hasOnly([]); }`,
		`match /keys_not_only/{id} { allow get: if !resource.data.keys().hasOnly([]); allow create: if !request.resource.data.keys().hasOnly([]); }`,
		`match /keys_all/{id} { allow get: if resource.data.keys().hasAll([]); }`,
		`match /keys_any/{id} { allow get: if resource.data.keys().hasAny([]); }`,
		`match /keys_not_any/{id} { allow get: if !resource.data.keys().hasAny([]); }`,
		`match /aff_only/{id} { allow update: if request.resource.data.diff(resource.data).affectedKeys().hasOnly([]); }`,
		`match /aff_not_only/{id} { allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasOnly([]); }`,
		`match /aff_all/{id} { allow update: if request.resource.data.diff(resource.data).affectedKeys().hasAll([]); }`,
		`match /aff_any/{id} { allow update: if request.resource.data.diff(resource.data).affectedKeys().hasAny([]); }`,
		`match /aff_not_any/{id} { allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny([]); }`,
		`match /tok_only/{id} { allow get: if request.auth.token.roles.hasOnly([]); }`,
		`match /tok_all/{id} { allow get: if request.auth.token.roles.hasAll([]); }`,
		`match /tok_any/{id} { allow get: if request.auth.token.roles.hasAny([]); }`,
	)
	emptyListWhole(t, res)

	// 1. Document list field (including numeric list).
	listCases := []struct {
		name    string
		doc     map[string]any
		only    bool
		notOnly bool
		all     bool
		notAll  bool
		any     bool
		notAny  bool
	}{
		{"empty list", map[string]any{"tags": []any{}}, true, false, true, false, false, true},
		{"non-empty string list", map[string]any{"tags": []any{tok}}, false, true, true, false, false, true},
		{"non-empty number list", map[string]any{"tags": []any{1, 2}}, false, true, true, false, false, true},
		{"missing field", map[string]any{}, false, false, false, false, false, false},
		{"null field", map[string]any{"tags": nil}, false, false, false, false, false, false},
		{"text field", map[string]any{"tags": tok}, false, false, false, false, false, false},
		{"number field", map[string]any{"tags": 1}, false, false, false, false, false, false},
	}
	for _, tc := range listCases {
		for _, chk := range []struct {
			coll string
			want bool
		}{
			{"only_list", tc.only},
			{"not_only_list", tc.notOnly},
			{"all_list", tc.all},
			{"not_all_list", tc.notAll},
			{"any_list", tc.any},
			{"not_any_list", tc.notAny},
			{"fn_only", tc.only},
		} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: chk.coll + "/d1", Old: tc.doc}, nil); got != chk.want {
				t.Errorf("%s (%s): got %v, want %v", chk.coll, tc.name, got, chk.want)
			}
		}
	}

	// 2. keys() on resource.data and request.resource.data.
	emptyDoc := map[string]any{}
	nonEmptyDoc := map[string]any{"a": tok}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_only/d1", Old: emptyDoc}, nil) {
		t.Errorf("keys_only empty doc: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_only/d1", Old: nonEmptyDoc}, nil) {
		t.Errorf("keys_only non-empty doc: want false")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_not_only/d1", Old: emptyDoc}, nil) {
		t.Errorf("keys_not_only empty doc: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_not_only/d1", Old: nonEmptyDoc}, nil) {
		t.Errorf("keys_not_only non-empty doc: want true")
	}
	if !emptyListAsk(t, res, eng, alice, "create", Op{Path: "keys_only/d1", Next: emptyDoc}, nil) {
		t.Errorf("keys_only create empty doc: want true")
	}
	if emptyListAsk(t, res, eng, alice, "create", Op{Path: "keys_only/d1", Next: nonEmptyDoc}, nil) {
		t.Errorf("keys_only create non-empty doc: want false")
	}
	if emptyListAsk(t, res, eng, alice, "create", Op{Path: "keys_not_only/d1", Next: emptyDoc}, nil) {
		t.Errorf("keys_not_only create empty doc: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "create", Op{Path: "keys_not_only/d1", Next: nonEmptyDoc}, nil) {
		t.Errorf("keys_not_only create non-empty doc: want true")
	}
	for _, doc := range []map[string]any{emptyDoc, nonEmptyDoc} {
		if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_all/d1", Old: doc}, nil) {
			t.Errorf("keys_all (%v): want true", doc)
		}
		if emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_any/d1", Old: doc}, nil) {
			t.Errorf("keys_any (%v): want false", doc)
		}
		if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_not_any/d1", Old: doc}, nil) {
			t.Errorf("keys_not_any (%v): want true", doc)
		}
	}

	// 3. affectedKeys() on updates.
	changedDoc := map[string]any{"a": "2"}
	for _, tc := range []struct {
		name    string
		next    map[string]any
		mask    []string
		only    bool
		notOnly bool
		all     bool
		any     bool
		notAny  bool
	}{
		{"no keys changed", nonEmptyDoc, []string{}, true, false, true, false, true},
		{"one key changed", changedDoc, []string{"a"}, false, true, true, false, true},
	} {
		op := Op{Path: "aff_only/d1", Old: nonEmptyDoc, Next: tc.next}
		if got := emptyListAsk(t, res, eng, alice, "update", op, tc.mask); got != tc.only {
			t.Errorf("aff_only (%s): got %v, want %v", tc.name, got, tc.only)
		}
		op.Path = "aff_not_only/d1"
		if got := emptyListAsk(t, res, eng, alice, "update", op, tc.mask); got != tc.notOnly {
			t.Errorf("aff_not_only (%s): got %v, want %v", tc.name, got, tc.notOnly)
		}
		op.Path = "aff_all/d1"
		if got := emptyListAsk(t, res, eng, alice, "update", op, tc.mask); got != tc.all {
			t.Errorf("aff_all (%s): got %v, want %v", tc.name, got, tc.all)
		}
		op.Path = "aff_any/d1"
		if got := emptyListAsk(t, res, eng, alice, "update", op, tc.mask); got != tc.any {
			t.Errorf("aff_any (%s): got %v, want %v", tc.name, got, tc.any)
		}
		op.Path = "aff_not_any/d1"
		if got := emptyListAsk(t, res, eng, alice, "update", op, tc.mask); got != tc.notAny {
			t.Errorf("aff_not_any (%s): got %v, want %v", tc.name, got, tc.notAny)
		}
	}

	// 4. Token list field.
	for _, tc := range []struct {
		name string
		tok  map[string]any
		only bool
		all  bool
		any  bool
	}{
		{"empty roles", map[string]any{"roles": []any{}}, true, true, false},
		{"non-empty roles", map[string]any{"roles": []any{"admin"}}, false, true, false},
		{"missing roles", map[string]any{}, false, false, false},
		{"null roles", map[string]any{"roles": nil}, false, false, false},
	} {
		u := user(emptyListRand("u_"), tc.tok)
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "tok_only/d1", Old: emptyDoc, Token: tc.tok}, nil); got != tc.only {
			t.Errorf("tok_only (%s): got %v, want %v", tc.name, got, tc.only)
		}
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "tok_all/d1", Old: emptyDoc, Token: tc.tok}, nil); got != tc.all {
			t.Errorf("tok_all (%s): got %v, want %v", tc.name, got, tc.all)
		}
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "tok_any/d1", Old: emptyDoc, Token: tc.tok}, nil); got != tc.any {
			t.Errorf("tok_any (%s): got %v, want %v", tc.name, got, tc.any)
		}
	}
}

// TestEmptyListInOperator checks x in [] and !(x in []) across literals,
// request.auth.uid, document fields, helper functions, let bindings, and
// disjunctions.
func TestEmptyListInOperator(t *testing.T) {
	alice := user(emptyListRand("alice_"), nil)
	lit := emptyListRand("lit_")

	res, eng := emptyListImport(t,
		`function inList(x, xs) { return x in xs; }`,
		`function letEmpty(x) { let none = []; return x in none; }`,
		fmt.Sprintf(`match /lit_in/{id} { allow get: if '%s' in []; }`, lit),
		fmt.Sprintf(`match /not_lit_in/{id} { allow get: if !('%s' in []); }`, lit),
		`match /uid_in/{id} { allow get: if request.auth.uid in []; }`,
		`match /not_uid_in/{id} { allow get: if !(request.auth.uid in []); }`,
		`match /field_in/{id} { allow get: if resource.data.role in []; }`,
		`match /not_field_in/{id} { allow get: if !(resource.data.role in []); }`,
		`match /claim_in/{id} { allow get: if request.auth.token.role in []; }`,
		`match /not_claim_in/{id} { allow get: if !(request.auth.token.role in []); }`,
		`match /num_in/{id} { allow get: if 42 in []; }`,
		`match /not_num_in/{id} { allow get: if !(42 in []); }`,
		`match /fn_in/{id} { allow get: if inList(request.auth.uid, []); }`,
		`match /let_in/{id} { allow get: if letEmpty(request.auth.uid); }`,
		`match /or_in/{id} { allow get: if (request.auth.uid in []) || resource.data.pub == true; }`,
	)
	emptyListWhole(t, res)

	emptyDoc := map[string]any{}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "lit_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("lit_in: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_lit_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_lit_in: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "uid_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("uid_in user: want false")
	}
	if emptyListAsk(t, res, eng, guest, "get", Op{Path: "uid_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("uid_in guest: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_uid_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_uid_in signed-in user: want true")
	}
	if emptyListAsk(t, res, eng, guest, "get", Op{Path: "not_uid_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_uid_in guest: want false (request.auth.uid errors in Firestore)")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "field_in/d1", Old: map[string]any{"role": "admin"}}, nil) {
		t.Errorf("field_in present: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_field_in/d1", Old: map[string]any{"role": "admin"}}, nil) {
		t.Errorf("not_field_in present: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_field_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_field_in missing field: want false")
	}
	roleTok := map[string]any{"role": "admin"}
	aliceWithRole := user(emptyListRand("alice_role_"), roleTok)
	if emptyListAsk(t, res, eng, aliceWithRole, "get", Op{Path: "claim_in/d1", Old: emptyDoc, Token: roleTok}, nil) {
		t.Errorf("claim_in present: want false")
	}
	if !emptyListAsk(t, res, eng, aliceWithRole, "get", Op{Path: "not_claim_in/d1", Old: emptyDoc, Token: roleTok}, nil) {
		t.Errorf("not_claim_in present: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_claim_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_claim_in missing token claim: want false (missing claim errors in Firestore)")
	}
	if emptyListAsk(t, res, eng, guest, "get", Op{Path: "not_claim_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_claim_in guest: want false")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "num_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("num_in: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "not_num_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("not_num_in: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "fn_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("fn_in: want false")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "let_in/d1", Old: emptyDoc}, nil) {
		t.Errorf("let_in: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "or_in/d1", Old: map[string]any{"pub": true}}, nil) {
		t.Errorf("or_in pub=true: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "or_in/d1", Old: map[string]any{"pub": false}}, nil) {
		t.Errorf("or_in pub=false: want false")
	}
}

// TestEmptyListEquality checks tags == [] and tags != [] (both argument orders
// and negations) on document fields, proposed fields, token claims, nested
// fields, and keys(). A missing field makes both say no; null, text, map,
// number, or bool are not an empty list so != is yes.
func TestEmptyListEquality(t *testing.T) {
	aliceID := emptyListRand("alice_")
	alice := user(aliceID, nil)
	word := emptyListRand("w_")

	res, eng := emptyListImport(t,
		`match /eq_doc/{id} { allow get: if resource.data.tags == []; }`,
		`match /eq_rev/{id} { allow get: if [] == resource.data.tags; }`,
		`match /ne_doc/{id} { allow get: if resource.data.tags != []; }`,
		`match /ne_rev/{id} { allow get: if [] != resource.data.tags; }`,
		`match /not_eq/{id} { allow get: if !(resource.data.tags == []); }`,
		`match /not_ne/{id} { allow get: if !(resource.data.tags != []); }`,
		`match /next_eq/{id} { allow create: if request.resource.data.tags == []; }`,
		`match /next_ne/{id} { allow create: if request.resource.data.tags != []; }`,
		`match /nested_eq/{id} { allow get: if resource.data.meta.tags == []; }`,
		`match /nested_ne/{id} { allow get: if resource.data.meta.tags != []; }`,
		`match /tok_eq/{id} { allow get: if request.auth.token.roles == []; }`,
		`match /tok_ne/{id} { allow get: if request.auth.token.roles != []; }`,
		`match /keys_eq/{id} { allow get: if resource.data.keys() == []; }`,
		`match /keys_ne/{id} { allow get: if resource.data.keys() != []; }`,
	)
	emptyListWhole(t, res)

	cases := []struct {
		name    string
		present bool
		val     any
		wantEq  bool
		wantNe  bool
	}{
		{"empty list", true, []any{}, true, false},
		{"non-empty string list", true, []any{word}, false, true},
		{"non-empty int list", true, []any{1, 2}, false, true},
		{"missing field", false, nil, false, false},
		{"null", true, nil, false, true},
		{"non-empty text", true, word, false, true},
		{"empty text", true, "", false, true},
		{"empty map", true, map[string]any{}, false, true},
		{"non-empty map", true, map[string]any{"k": 1}, false, true},
		{"number zero", true, 0, false, true},
		{"bool false", true, false, false, true},
	}

	makeMap := func(k string, present bool, v any) map[string]any {
		m := map[string]any{}
		if present {
			m[k] = v
		}
		return m
	}

	for _, tc := range cases {
		doc := makeMap("tags", tc.present, tc.val)
		for _, coll := range []string{"eq_doc", "eq_rev", "not_ne"} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: coll + "/d1", Old: doc}, nil); got != tc.wantEq {
				t.Errorf("%s (%s): got %v, want %v", coll, tc.name, got, tc.wantEq)
			}
		}
		for _, coll := range []string{"ne_doc", "ne_rev", "not_eq"} {
			if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: coll + "/d1", Old: doc}, nil); got != tc.wantNe {
				t.Errorf("%s (%s): got %v, want %v", coll, tc.name, got, tc.wantNe)
			}
		}
		if got := emptyListAsk(t, res, eng, alice, "create", Op{Path: "next_eq/d1", Next: doc}, nil); got != tc.wantEq {
			t.Errorf("next_eq (%s): got %v, want %v", tc.name, got, tc.wantEq)
		}
		if got := emptyListAsk(t, res, eng, alice, "create", Op{Path: "next_ne/d1", Next: doc}, nil); got != tc.wantNe {
			t.Errorf("next_ne (%s): got %v, want %v", tc.name, got, tc.wantNe)
		}
		nested := map[string]any{"meta": doc}
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_eq/d1", Old: nested}, nil); got != tc.wantEq {
			t.Errorf("nested_eq (%s): got %v, want %v", tc.name, got, tc.wantEq)
		}
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_ne/d1", Old: nested}, nil); got != tc.wantNe {
			t.Errorf("nested_ne (%s): got %v, want %v", tc.name, got, tc.wantNe)
		}
		tok := makeMap("roles", tc.present, tc.val)
		u := user(aliceID, tok)
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "tok_eq/d1", Old: map[string]any{}, Token: tok}, nil); got != tc.wantEq {
			t.Errorf("tok_eq (%s): got %v, want %v", tc.name, got, tc.wantEq)
		}
		if got := emptyListAsk(t, res, eng, u, "get", Op{Path: "tok_ne/d1", Old: map[string]any{}, Token: tok}, nil); got != tc.wantNe {
			t.Errorf("tok_ne (%s): got %v, want %v", tc.name, got, tc.wantNe)
		}
	}

	// Missing, null, or non-map outer parent makes both nested == [] and != [] say no.
	for _, tc := range []struct {
		name string
		doc  map[string]any
	}{
		{"missing outer map", map[string]any{}},
		{"null outer map", map[string]any{"meta": nil}},
		{"text outer map", map[string]any{"meta": "text"}},
	} {
		if emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_eq/d1", Old: tc.doc}, nil) {
			t.Errorf("nested_eq (%s): got true, want false", tc.name)
		}
		if emptyListAsk(t, res, eng, alice, "get", Op{Path: "nested_ne/d1", Old: tc.doc}, nil) {
			t.Errorf("nested_ne (%s): got true, want false", tc.name)
		}
	}

	// keys() == [] and keys() != [].
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_eq/d1", Old: map[string]any{}}, nil) {
		t.Errorf("keys_eq empty doc: want true")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_eq/d1", Old: map[string]any{"a": 1}}, nil) {
		t.Errorf("keys_eq non-empty doc: want false")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_ne/d1", Old: map[string]any{}}, nil) {
		t.Errorf("keys_ne empty doc: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "keys_ne/d1", Old: map[string]any{"a": 1}}, nil) {
		t.Errorf("keys_ne non-empty doc: want true")
	}
}

// TestEmptyListInvalidRuleDoesNotStopImport checks that when a rules file has
// a rule that cannot produce a Cedar policy that validates, that rule becomes
// false and is named in the report with its line, while all other rules are
// written and the whole ruleset passes validation.
func TestEmptyListInvalidRuleDoesNotStopImport(t *testing.T) {
	aliceID := emptyListRand("alice_")
	alice := user(aliceID, nil)

	// Line numbers (emptyListHead has 3 lines, so first arg is line 4):
	// Line 4: valid rule before
	// Line 5: valid empty-list rule
	// Line 6: untranslatable nested empty list
	// Line 7: match /badtype/{id} {
	// Line 8:   rule whose emitted Cedar fails strict validation (incompatible record branches in get())
	// Line 9:   sibling valid rule in the same match block
	// Line 10: }
	// Line 11: valid rule after
	res, eng := emptyListImport(t,
		`match /before/{id} { allow get: if resource.data.pub == true; }`,
		`match /rooms/{id} { allow get: if request.auth.uid in resource.data.get('members', []); }`,
		`match /badlist/{id} { allow get: if resource.data.a in [[], ['x']]; }`,
		`match /badtype/{id} {`,
		`  allow get: if resource.data.m2.other == 'z' && resource.data.get('m1', resource.data.m2).k == 'v';`,
		`  allow delete: if resource.data.owner == request.auth.uid;`,
		`}`,
		`match /after/{id} { allow get: if resource.data.owner == request.auth.uid; }`,
	)

	// Both bad rules (lines 6 and 8) must be dropped to false and reported with their lines.
	if res.Report.Dropped < 2 {
		t.Errorf("Report.Dropped = %d, want >= 2\n%s", res.Report.Dropped, res.Report.Markdown())
	}
	for _, badLine := range []int{6, 8} {
		found := false
		for _, is := range res.Report.Issues {
			if is.Line == badLine && strings.TrimSpace(is.Msg) != "" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Report.Issues = %+v, want an issue naming line %d\n%s", res.Report.Issues, badLine, res.Report.Markdown())
		}
	}

	// Bad rules must deny (become false).
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "badlist/d1", Old: map[string]any{"a": []any{"x"}}}, nil) {
		t.Errorf("badlist rule must deny after being dropped")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "badtype/d1", Old: map[string]any{
		"m1": map[string]any{"k": "v"},
		"m2": map[string]any{"other": "z", "k": "v"},
	}}, nil) {
		t.Errorf("badtype rule must deny after being dropped")
	}

	// All valid rules (before, empty-list, sibling in same match, after) must work.
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "before/d1", Old: map[string]any{"pub": true}}, nil) {
		t.Errorf("valid rule before bad rules must allow")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "before/d1", Old: map[string]any{"pub": false}}, nil) {
		t.Errorf("valid rule before bad rules must deny when pub=false")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{"members": []any{aliceID}}}, nil) {
		t.Errorf("valid empty-list rule must allow member")
	}
	if emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{}}, nil) {
		t.Errorf("valid empty-list rule must deny when missing")
	}
	if !emptyListAsk(t, res, eng, alice, "delete", Op{Path: "badtype/d1", Old: map[string]any{"owner": aliceID}}, nil) {
		t.Errorf("sibling valid rule in same match block must allow owner")
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "after/d1", Old: map[string]any{"owner": aliceID}}, nil) {
		t.Errorf("valid rule after bad rules must allow owner")
	}
}

func emptyListValuesEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	fa, okA := emptyListNum(a)
	fb, okB := emptyListNum(b)
	return okA && okB && fa == fb
}

func emptyListNum(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}

// emptyListMatchesFilter evaluates a planned rules.Filter against a stored document
// using the Data API's document filter semantics. Returns true if the document
// would be returned by a query using f.
func emptyListMatchesFilter(f *rules.Filter, doc map[string]any) bool {
	if f == nil {
		return true
	}
	if f.Const != nil {
		return *f.Const
	}
	if len(f.And) > 0 {
		for i := range f.And {
			if !emptyListMatchesFilter(&f.And[i], doc) {
				return false
			}
		}
		return true
	}
	if len(f.Or) > 0 {
		for i := range f.Or {
			if emptyListMatchesFilter(&f.Or[i], doc) {
				return true
			}
		}
		return false
	}
	if f.Not != nil {
		return !emptyListMatchesFilter(f.Not, doc)
	}
	v, ok := emptyListField(doc, f.Field)
	switch f.Op {
	case "has":
		return ok && v != nil
	case "==":
		return ok && emptyListValuesEqual(v, f.Value)
	case "!=":
		return ok && !emptyListValuesEqual(v, f.Value)
	case "array-contains":
		list, isList := v.([]any)
		if !ok || !isList {
			return false
		}
		for _, el := range list {
			if emptyListValuesEqual(el, f.Value) {
				return true
			}
		}
		return false
	case "array-contains-any":
		list, isList := v.([]any)
		want, wantList := f.Value.([]any)
		if !ok || !isList || !wantList {
			return false
		}
		for _, el := range list {
			for _, w := range want {
				if emptyListValuesEqual(el, w) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func emptyListField(doc map[string]any, dotted string) (any, bool) {
	var cur any = doc
	for seg := range strings.SplitSeq(dotted, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[seg]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

// TestEmptyListQueryPlan checks that list queries whose rules use empty lists
// on the stored document either return only documents the rule allows or are
// refused, and that token-based list rules plan cleanly.
func TestEmptyListQueryPlan(t *testing.T) {
	aliceID := emptyListRand("alice_")
	bobID := emptyListRand("bob_")
	vip := emptyListRand("vip_")

	res, eng := emptyListImport(t,
		`match /q_in/{id} { allow list: if request.auth.uid in resource.data.get('members', []); }`,
		`match /q_not_in/{id} { allow list: if !(request.auth.uid in resource.data.get('members', [])); }`,
		fmt.Sprintf(`match /q_has_any/{id} { allow list: if resource.data.get('members', []).hasAny(['%s']); }`, vip),
		`match /q_size0/{id} { allow list: if resource.data.get('members', []).size() == 0; }`,
		`match /q_nested_in/{id} { allow list: if request.auth.uid in resource.data.meta.get('members', []); }`,
		`match /q_nested_not_in/{id} { allow list: if !(request.auth.uid in resource.data.meta.get('members', [])); }`,
		`match /q_nested_size0/{id} { allow list: if resource.data.meta.get('members', []).size() == 0; }`,
		`match /q_eq/{id} { allow list: if resource.data.tags == []; }`,
		`match /q_ne/{id} { allow list: if resource.data.tags != []; }`,
		`match /q_only/{id} { allow list: if resource.data.tags.hasOnly([]); }`,
		`match /q_all/{id} { allow list: if resource.data.tags.hasAll([]); }`,
		`match /q_any/{id} { allow list: if resource.data.tags.hasAny([]); }`,
		fmt.Sprintf(`match /q_tok_in/{id} { allow list: if '%s' in request.auth.token.get('roles', []); }`, vip),
		`match /q_tok_eq/{id} { allow list: if request.auth.token.roles == []; }`,
	)
	emptyListWhole(t, res)

	alice := user(aliceID, nil)
	type cand struct {
		name string
		doc  map[string]any
	}
	memberCands := []cand{
		{"has_alice", map[string]any{"members": []any{aliceID}}},
		{"has_vip", map[string]any{"members": []any{vip}}},
		{"has_bob", map[string]any{"members": []any{bobID}}},
		{"empty", map[string]any{"members": []any{}}},
		{"missing", map[string]any{}},
		{"null", map[string]any{"members": nil}},
		{"text_alice", map[string]any{"members": aliceID}},
		{"empty_text", map[string]any{"members": ""}},
		{"map", map[string]any{"members": map[string]any{}}},
	}
	nestedCands := []cand{
		{"has_alice", map[string]any{"meta": map[string]any{"members": []any{aliceID}}}},
		{"has_bob", map[string]any{"meta": map[string]any{"members": []any{bobID}}}},
		{"empty", map[string]any{"meta": map[string]any{"members": []any{}}}},
		{"missing_inner", map[string]any{"meta": map[string]any{}}},
		{"missing_outer", map[string]any{}},
		{"null_inner", map[string]any{"meta": map[string]any{"members": nil}}},
		{"text_inner", map[string]any{"meta": map[string]any{"members": aliceID}}},
	}
	tagCands := []cand{
		{"empty", map[string]any{"tags": []any{}}},
		{"non_empty", map[string]any{"tags": []any{vip}}},
		{"missing", map[string]any{}},
		{"null", map[string]any{"tags": nil}},
		{"text", map[string]any{"tags": vip}},
		{"map", map[string]any{"tags": map[string]any{}}},
		{"bool_false", map[string]any{"tags": false}},
		{"bool_true", map[string]any{"tags": true}},
		{"number_zero", map[string]any{"tags": int64(0)}},
		{"number_one", map[string]any{"tags": int64(1)}},
	}

	checkPlan := func(coll string, cands []cand, allowedNames []string) {
		t.Helper()
		typ, rctx, err := res.Manifest.ListAs(coll, Op{UID: aliceID})
		if err != nil {
			t.Fatalf("ListAs(%s): %v", coll, err)
		}
		p, err := eng.Plan(t.Context(), rules.PlanRequest{
			Subject:      alice,
			Action:       "list",
			ResourceType: typ,
			Context:      rctx,
			Parents:      []rules.Ref{{Type: "Collection", ID: coll}},
		})
		if err != nil {
			t.Fatalf("Plan(%s): %v", coll, err)
		}
		switch p.Outcome {
		case rules.PlanDenyAll:
			// Refusing the list query is allowed.
			return
		case rules.PlanAllowAll:
			for _, c := range cands {
				if !slices.Contains(allowedNames, c.name) {
					t.Errorf("%s: PlanAllowAll leaks disallowed doc %s (%v)", coll, c.name, c.doc)
				}
			}
		case rules.PlanConditional:
			if len(p.AllowedBy) > 0 {
				for _, c := range cands {
					if !slices.Contains(allowedNames, c.name) {
						t.Errorf("%s: PlanConditional AllowedBy=%v leaks disallowed doc %s", coll, p.AllowedBy, c.name)
					}
				}
			}
			for _, perm := range p.Permits {
				if perm.Filter == nil {
					// Untranslatable residual: Data API refuses the query.
					continue
				}
				for _, c := range cands {
					if slices.Contains(allowedNames, c.name) {
						continue
					}
					if emptyListMatchesFilter(perm.Filter, c.doc) {
						t.Errorf("%s: planned filter leaks disallowed doc %s (%v): cedar=%s filter=%+v", coll, c.name, c.doc, perm.Cedar, perm.Filter)
					}
				}
			}
		}
	}

	checkPlan("q_in", memberCands, []string{"has_alice"})
	checkPlan("q_not_in", memberCands, []string{"has_vip", "has_bob", "empty", "missing"})
	checkPlan("q_has_any", memberCands, []string{"has_vip"})
	checkPlan("q_size0", memberCands, []string{"empty", "missing"})
	checkPlan("q_nested_in", nestedCands, []string{"has_alice"})
	checkPlan("q_nested_not_in", nestedCands, []string{"has_bob", "empty", "missing_inner"})
	checkPlan("q_nested_size0", nestedCands, []string{"empty", "missing_inner"})
	checkPlan("q_eq", tagCands, []string{"empty"})
	checkPlan("q_ne", tagCands, []string{"non_empty", "null", "text", "map", "bool_false", "bool_true", "number_zero", "number_one"})
	checkPlan("q_only", tagCands, []string{"empty"})
	checkPlan("q_all", tagCands, []string{"empty", "non_empty"})
	checkPlan("q_any", tagCands, nil)

	// Token-only list rules: allow all when token satisfies rule, deny when not.
	for _, tc := range []struct {
		coll string
		tok  map[string]any
		want rules.PlanOutcome
	}{
		{"q_tok_in", map[string]any{"roles": []any{vip}}, rules.PlanAllowAll},
		{"q_tok_in", map[string]any{}, rules.PlanDenyAll},
		{"q_tok_in", map[string]any{"roles": nil}, rules.PlanDenyAll},
		{"q_tok_eq", map[string]any{"roles": []any{}}, rules.PlanAllowAll},
		{"q_tok_eq", map[string]any{"roles": []any{vip}}, rules.PlanDenyAll},
		{"q_tok_eq", map[string]any{}, rules.PlanDenyAll},
	} {
		typ, rctx, err := res.Manifest.ListAs(tc.coll, Op{UID: aliceID, Token: tc.tok})
		if err != nil {
			t.Fatalf("ListAs(%s): %v", tc.coll, err)
		}
		p, err := eng.Plan(t.Context(), rules.PlanRequest{
			Subject:      user(aliceID, tc.tok),
			Action:       "list",
			ResourceType: typ,
			Context:      rctx,
			Parents:      []rules.Ref{{Type: "Collection", ID: tc.coll}},
		})
		if err != nil {
			t.Fatalf("Plan(%s): %v", tc.coll, err)
		}
		if p.Outcome != tc.want {
			t.Errorf("%s with token %v: outcome=%q, want %q", tc.coll, tc.tok, p.Outcome, tc.want)
		}
	}
}

// TestEmptyListUnchangedRules checks that rules translated before this change
// keep their exact answers alongside empty-list rules in the same ruleset.
func TestEmptyListUnchangedRules(t *testing.T) {
	aliceID := emptyListRand("alice_")
	bobID := emptyListRand("bob_")
	alice := user(aliceID, nil)
	bob := user(bobID, nil)

	res, eng := emptyListImport(t,
		`match /rooms/{id} { allow get: if request.auth.uid in resource.data.get('members', []); }`,
		`match /defaults/{id} { allow get: if resource.data.get('tags', ['news']).hasAny(['news']); }`,
		`match /posts/{id} {`,
		`  allow get: if resource.data.owner == request.auth.uid || resource.data.status in ['published', 'featured'];`,
		`  allow create: if request.resource.data.keys().hasOnly(['owner', 'title', 'tags']) && request.resource.data.tags.hasAny(['news', 'tech']) && request.resource.data.tags.size() > 0;`,
		`  allow update: if resource.data.owner == request.auth.uid && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['title']) && resource.data.get('tier', 'free') == 'pro' && resource.data.get('edits', 0) < 5;`,
		`}`,
	)
	emptyListWhole(t, res)

	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{"members": []any{aliceID}}}, nil) {
		t.Errorf("rooms member: want true")
	}
	// Non-empty list default in map.get('tags', ['news']) keeps its default when missing.
	for _, tc := range []struct {
		name string
		doc  map[string]any
		want bool
	}{
		{"missing uses default ['news']", map[string]any{}, true},
		{"empty list overrides default", map[string]any{"tags": []any{}}, false},
		{"other tag overrides default", map[string]any{"tags": []any{"sports"}}, false},
		{"matching tag", map[string]any{"tags": []any{"news"}}, true},
	} {
		if got := emptyListAsk(t, res, eng, alice, "get", Op{Path: "defaults/d1", Old: tc.doc}, nil); got != tc.want {
			t.Errorf("defaults (%s): got %v, want %v", tc.name, got, tc.want)
		}
	}
	if !emptyListAsk(t, res, eng, alice, "get", Op{Path: "posts/p1", Old: map[string]any{"owner": aliceID, "status": "draft"}}, nil) {
		t.Errorf("posts owner get: want true")
	}
	if !emptyListAsk(t, res, eng, bob, "get", Op{Path: "posts/p1", Old: map[string]any{"owner": aliceID, "status": "published"}}, nil) {
		t.Errorf("posts published get: want true")
	}
	if emptyListAsk(t, res, eng, bob, "get", Op{Path: "posts/p1", Old: map[string]any{"owner": aliceID, "status": "draft"}}, nil) {
		t.Errorf("posts draft non-owner get: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "create", Op{Path: "posts/p2", Next: map[string]any{"owner": aliceID, "title": "hi", "tags": []any{"news"}}}, nil) {
		t.Errorf("posts valid create: want true")
	}
	if emptyListAsk(t, res, eng, alice, "create", Op{Path: "posts/p2", Next: map[string]any{"owner": aliceID, "title": "hi", "tags": []any{"news"}, "extra": 1}}, nil) {
		t.Errorf("posts extra key create: want false")
	}
	if !emptyListAsk(t, res, eng, alice, "update", Op{
		Path: "posts/p1",
		Old:  map[string]any{"owner": aliceID, "tier": "pro", "title": "a"},
		Next: map[string]any{"owner": aliceID, "tier": "pro", "title": "b"},
	}, []string{"title"}) {
		t.Errorf("posts valid update with default edits=0: want true")
	}
	if emptyListAsk(t, res, eng, alice, "update", Op{
		Path: "posts/p1",
		Old:  map[string]any{"owner": aliceID, "tier": "pro", "edits": 5, "title": "a"},
		Next: map[string]any{"owner": aliceID, "tier": "pro", "edits": 5, "title": "b"},
	}, []string{"title"}) {
		t.Errorf("posts update with edits=5: want false")
	}
}

// TestEmptyListAlone asks every form of an empty list about the stored and the
// proposed document, about what get() finds and about a token's claims, one
// rule at a time, so that no rule helps another to know the type of a field.
// The answers are those of Google's emulator. size() of a text or a map, and a
// map that has the key that is looked for in a list, are left open.
func TestEmptyListAlone(t *testing.T) {
	meta := func(tags any) map[string]any { return map[string]any{"meta": map[string]any{"tags": tags}} }
	docs := map[string]map[string]any{
		"both": {"tags": []any{"a", "b"}}, "one": {"tags": []any{"a"}}, "other": {"tags": []any{"c"}},
		"three": {"tags": []any{"a", "b", "c"}}, "empty": {"tags": []any{}}, "missing": {}, "null": {"tags": nil},
		"text": {"tags": "a"}, "blank": {"tags": ""}, "map": {"tags": map[string]any{"a": int64(1)}},
		"number": {"tags": int64(0)}, "bool": {"tags": false},
		"in_both": meta([]any{"a", "b"}), "in_one": meta([]any{"a"}), "in_other": meta([]any{"c"}),
		"in_three": meta([]any{"a", "b", "c"}), "in_empty": meta([]any{}), "in_missing": {"meta": map[string]any{}},
		"in_null": meta(nil), "in_text": meta("a"), "in_map": meta(map[string]any{"a": int64(1)}),
		"meta_text": {"meta": "a"}, "meta_null": {"meta": nil},
		"absent": nil,
	}
	const looked = "get(/databases/$(database)/documents/teams/$(id)).data"
	const (
		inner = " in_both in_one in_other in_three in_empty in_missing in_null in_text in_map meta_text meta_null"
		lists = "both one other three empty"
		any1  = lists + " null text blank map number bool"
	)
	uid := emptyListRand("alice_")
	read := func(p string) (map[string]any, error) { return docs[strings.TrimPrefix(p, "teams/")], nil }
	for _, tc := range []struct{ cond, yes string }{
		{"D.get('tags', []).hasAny(['a', 'b'])", "both one three"},
		{"!D.get('tags', []).hasAny(['a', 'b'])", "other empty missing" + inner},
		{"D.get('tags', []).hasAll(['a', 'b'])", "both three"},
		{"!D.get('tags', []).hasAll(['a', 'b'])", "one other empty missing" + inner},
		{"D.get('tags', []).hasOnly(['a', 'b'])", "both one empty missing" + inner},
		{"!D.get('tags', []).hasOnly(['a', 'b'])", "other three"},
		{"D.get('tags', []).hasAll([])", lists + " missing" + inner},
		{"!D.get('tags', []).hasAll([])", ""},
		{"D.get('tags', []).hasOnly([])", "empty missing" + inner},
		{"!D.get('tags', []).hasOnly([])", "both one other three"},
		{"'a' in D.get('tags', [])", "both one three map"},
		{"!('a' in D.get('tags', []))", "other empty missing" + inner},
		{"D.get('tags', []).size() > 0", "both one other three text map"},
		{"!(D.get('tags', []).size() > 0)", "empty missing blank" + inner},
		{"D.get('tags', []).size() == 1", "one other text map"},
		{"D.get('tags', []).size() == 2", "both"},
		{"D.get('tags', []).size() != 2", "one other three empty missing text blank map" + inner},
		{"D.get('tags', []).size() > 1", "both three"},
		{"D.tags.hasOnly([])", "empty"},
		{"!D.tags.hasOnly([])", "both one other three"},
		{"D.tags.hasAll([])", lists},
		{"!D.tags.hasAll([])", ""},
		{"D.tags.hasAny([])", ""},
		{"!D.tags.hasAny([])", lists},
		{"D.tags == []", "empty"},
		{"!(D.tags == [])", "both one other three null text blank map number bool"},
		{"D.tags != []", "both one other three null text blank map number bool"},
		{"!([] != D.tags)", "empty"},
		{"D.tags in []", ""},
		{"!(D.tags in [])", any1},
		{"D.keys().hasOnly([])", "missing"},
		{"!D.keys().hasOnly([])", any1 + inner},
		{"D.keys().hasAny([])", ""},
		{"!D.keys().hasAny([])", "both one other three empty missing null text blank map number bool" + inner},
		{"'a' in D.meta.get('tags', [])", "in_both in_one in_three in_map"},
		{"!('a' in D.meta.get('tags', []))", "in_other in_empty in_missing"},
		{"D.meta.get('tags', []).hasAny(['a', 'b'])", "in_both in_one in_three"},
		{"!D.meta.get('tags', []).hasAny(['a', 'b'])", "in_other in_empty in_missing"},
		{"D.meta.get('tags', []).hasAll(['a', 'b'])", "in_both in_three"},
		{"D.meta.get('tags', []).hasOnly(['a', 'b'])", "in_both in_one in_empty in_missing"},
		{"!D.meta.get('tags', []).hasOnly(['a', 'b'])", "in_other in_three"},
		{"D.meta.get('tags', []).hasOnly([])", "in_empty in_missing"},
		{"D.meta.get('tags', []).hasAll([])", "in_both in_one in_other in_three in_empty in_missing"},
		{"D.meta.get('tags', []).size() == 0", "in_empty in_missing"},
		{"D.meta.get('tags', []).size() == 1", "in_one in_other in_text in_map"},
		{"D.meta.get('tags', []).size() == 2", "in_both"},
		{"!(D.meta.get('tags', []).size() == 2)", "in_one in_other in_three in_empty in_missing in_text in_map"},
		{"D.meta.tags == []", "in_empty"},
		{"D.meta.tags != []", "in_both in_one in_other in_three in_null in_text in_map"},
		{"!(D.meta.tags == [])", "in_both in_one in_other in_three in_null in_text in_map"},
		{"D.meta.tags.hasOnly([])", "in_empty"},
		{"!(D.meta.tags in [])", "in_both in_one in_other in_three in_empty in_null in_text in_map"},
	} {
		for _, data := range []string{looked, "resource.data", "request.resource.data", "request.auth.token"} {
			if data == "request.auth.token" && strings.Contains(tc.cond, "keys()") {
				continue // a token has claims of its own
			}
			action := "get"
			if data == "request.resource.data" {
				action = "create"
			}
			res, eng := emptyListImport(t, "match /c/{id} { allow "+action+": if "+strings.ReplaceAll(tc.cond, "D.", data+".")+"; }",
				"match /teams/{id} { allow delete; }")
			emptyListWhole(t, res)
			eng.Loader = emptyListTeams(t, res, docs)
			allowed := strings.Fields(tc.yes)
			for name, doc := range docs {
				open := strings.TrimPrefix(name, "in_")
				if open == "map" && strings.HasPrefix(tc.cond, "'a' in") || strings.Contains(tc.cond, "size()") && slices.Contains([]string{"text", "blank", "map"}, open) {
					continue
				}
				who, op := user(uid, nil), Op{Path: "c/" + name, Old: map[string]any{}, Read: read}
				switch {
				case doc == nil && data != looked:
					continue
				case data == "resource.data":
					op.Old = doc
				case data == "request.resource.data":
					op.Old, op.Next = nil, doc
				case data == "request.auth.token":
					who, op.Token = user(uid, doc), doc
				}
				got := emptyListAsk(t, res, eng, who, action, op, nil)
				if want := slices.Contains(allowed, name); got != want {
					t.Errorf("%s of %s with %s: got %v, want %v", tc.cond, data, name, got, want)
				}
			}
		}
	}

	// A value that the rules name themselves is never in [] either.
	for _, lit := range []string{"null", "true", "false", "1", "'a'"} {
		for cond, want := range map[string]bool{lit + " in []": false, "!(" + lit + " in [])": true} {
			res, eng := emptyListImport(t, "match /c/{id} { allow get: if "+cond+"; }")
			emptyListWhole(t, res)
			if got := emptyListAsk(t, res, eng, user(uid, nil), "get", Op{Path: "c/x", Old: map[string]any{}}, nil); got != want {
				t.Errorf("%s: got %v, want %v", cond, got, want)
			}
		}
	}

	// affectedKeys() with no, one and two changed fields.
	old := map[string]any{"a": "x", "b": "y"}
	for cond, yes := range map[string]string{
		"hasOnly([])": "same", "!hasOnly([])": "one two added removed",
		"hasAll([])": "same one two added removed", "!hasAll([])": "",
		"hasAny([])": "", "!hasAny([])": "same one two added removed",
	} {
		call, not := strings.CutPrefix(cond, "!")
		call = "request.resource.data.diff(resource.data).affectedKeys()." + call
		if not {
			call = "!" + call
		}
		res, eng := emptyListImport(t, "match /c/{id} { allow update: if "+call+"; }")
		emptyListWhole(t, res)
		for name, next := range map[string]map[string]any{
			"same": {"a": "x", "b": "y"}, "one": {"a": "z", "b": "y"}, "two": {"a": "z", "b": "z"},
			"added": {"a": "x", "b": "y", "c": "z"}, "removed": {"a": "x"},
		} {
			got := emptyListAsk(t, res, eng, user(uid, nil), "update", Op{Path: "c/x", Old: old, Next: next}, nil)
			if want := slices.Contains(strings.Fields(yes), name); got != want {
				t.Errorf("affectedKeys().%s with %s: got %v, want %v", cond, name, got, want)
			}
		}
	}
}

func emptyListTeams(t *testing.T, res *Result, docs map[string]map[string]any) rules.MapLoader {
	t.Helper()
	loader := rules.MapLoader{}
	for name, doc := range docs {
		if doc == nil {
			continue
		}
		ref, _, err := res.Manifest.Request(Op{Path: "teams/" + name, Old: doc})
		if err != nil {
			t.Fatalf("Manifest.Request(%s): %v", name, err)
		}
		loader[types.NewEntityUID(types.EntityType(ref.Type), types.String(ref.ID))] = rules.Loaded{
			Attrs:   ref.Properties,
			Parents: []types.EntityUID{types.NewEntityUID("Collection", "teams")},
		}
	}
	return loader
}

// TestEmptyListDemo shows importing and running Firestore rules that use empty
// lists in get(), hasOnly([]), and == / != comparisons.
func TestEmptyListDemo(t *testing.T) {
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}

	res, eng := emptyListImport(t,
		`match /rooms/{id} { allow get: if request.auth.uid in resource.data.get('members', []); }`,
		`match /items/{id} {`,
		`  allow get: if resource.data.tags == [];`,
		`  allow update: if resource.data.tags != [] && request.resource.data.diff(resource.data).affectedKeys().hasOnly([]);`,
		`}`,
	)
	say("imported %d/%d rules (issues: %d)", res.Report.Translated, res.Report.Allows, len(res.Report.Issues))

	alice := user("alice", nil)
	a1 := emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{"members": []any{"alice"}}}, nil)
	a2 := emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{}}, nil)
	a3 := emptyListAsk(t, res, eng, alice, "get", Op{Path: "rooms/r1", Old: map[string]any{"members": "alice"}}, nil)
	a4 := emptyListAsk(t, res, eng, alice, "get", Op{Path: "items/i1", Old: map[string]any{"tags": []any{}}}, nil)
	a5 := emptyListAsk(t, res, eng, alice, "get", Op{Path: "items/i1", Old: map[string]any{}}, nil)
	a6 := emptyListAsk(t, res, eng, alice, "update", Op{Path: "items/i1", Old: map[string]any{"tags": nil}, Next: map[string]any{"tags": nil}}, []string{})

	say("get rooms/r1 (members=['alice']) -> %v", a1)
	say("get rooms/r1 (members missing)   -> %v", a2)
	say("get rooms/r1 (members='alice')   -> %v", a3)
	say("get items/i1 (tags == [] on [])  -> %v", a4)
	say("get items/i1 (tags == [] absent) -> %v", a5)
	say("update items/i1 (tags=null != [], no changed keys) -> %v", a6)

	if !a1 || a2 || a3 || !a4 || a5 || !a6 {
		t.Fatalf("unexpected demo answers: a1=%v a2=%v a3=%v a4=%v a5=%v a6=%v", a1, a2, a3, a4, a5, a6)
	}
}
