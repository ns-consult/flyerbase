package firestore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestCheckInsideMapExtraFailClosed covers nested missing parents, null
// against missing, maps against lists and texts, dotted and odd keys, and
// keys() of a whole document that get() reads.
func TestCheckInsideMapExtraFailClosed(t *testing.T) {
	r := checkInsideMapImportAll(t,
		"match /c0/{id} { allow update: if request.resource.data.a.b.keys().hasOnly(['x']); }",
		"match /n0/{id} { allow update: if !(request.resource.data.a.b.keys().hasOnly(['x'])); }",
		"match /c1/{id} { allow update: if request.resource.data.a.b.size() == 1; }",
		"match /n1/{id} { allow update: if !(request.resource.data.a.b.size() == 1); }",
		"match /c2/{id} { allow update: if 'a.b' in request.resource.data.m.keys(); }",
		"match /c3/{id} { allow update: if request.resource.data.m.keys().hasAll(['two words', 'ä漢']); }",
		"match /c4/{id} { allow update: if get("+checkInsideMapPeople+"ann).data.keys().hasOnly(['n']); }",
		"match /c5/{id} { allow update: if get("+checkInsideMapPeople+"ann).data.size() == 0; }",
		"match /c6/{id} { allow update: if get("+checkInsideMapPeople+"ann).data.m.keys().hasOnly(['k']); }",
		"match /o0/{id} { allow update: if request.resource.data.a.b.keys().hasOnly(['x']) || request.auth.uid == 'ann'; }",
	)
	ask := func(next map[string]any, people map[string]map[string]any) checkInsideMapAsk {
		return checkInsideMapAsk{action: "update", old: map[string]any{}, next: next, people: people}
	}
	refuseBoth := func(coll, neg, about string, a checkInsideMapAsk) {
		t.Helper()
		r.want(t, coll, coll, about, a, false)
		r.want(t, neg, neg, about, a, false)
	}

	refuseBoth("c0", "n0", "missing parent", ask(map[string]any{}, nil))
	refuseBoth("c0", "n0", "null parent", ask(map[string]any{"a": nil}, nil))
	refuseBoth("c0", "n0", "text parent", ask(map[string]any{"a": "b"}, nil))
	refuseBoth("c0", "n0", "list parent", ask(map[string]any{"a": []any{}}, nil))
	refuseBoth("c0", "n0", "missing nested map", ask(map[string]any{"a": map[string]any{}}, nil))
	refuseBoth("c0", "n0", "null nested map", ask(map[string]any{"a": map[string]any{"b": nil}}, nil))
	refuseBoth("c1", "n1", "text where a map or list or text of size 1 would do, but missing", ask(map[string]any{"a": map[string]any{}}, nil))
	r.want(t, "c0", "c0", "map with only x", ask(map[string]any{"a": map[string]any{"b": map[string]any{"x": nil}}}, nil), true)
	r.want(t, "c1", "c1", "text of size 1", ask(map[string]any{"a": map[string]any{"b": "z"}}, nil), true)
	r.want(t, "c1", "c1", "list of size 1", ask(map[string]any{"a": map[string]any{"b": []any{nil}}}, nil), true)
	r.want(t, "c1", "c1", "map of size 1 with null", ask(map[string]any{"a": map[string]any{"b": map[string]any{"k": nil}}}, nil), true)
	r.want(t, "c1", "c1", "number", ask(map[string]any{"a": map[string]any{"b": int64(1)}}, nil), false)
	r.want(t, "o0", "o0", "broken keys still allows the other side of ||", ask(map[string]any{}, nil), true)

	r.want(t, "c2", "c2", "dotted key is one name", ask(map[string]any{"m": map[string]any{"a.b": 1}}, nil), true)
	r.want(t, "c2", "c2", "two nested names are not the dotted key", ask(map[string]any{"m": map[string]any{"a": map[string]any{"b": 1}}}, nil), false)
	r.want(t, "c3", "c3", "odd keys", ask(map[string]any{"m": map[string]any{"two words": 1, "ä漢": nil}}, nil), true)
	r.want(t, "c3", "c3", "odd keys missing one", ask(map[string]any{"m": map[string]any{"two words": 1}}, nil), false)

	r.want(t, "c4", "c4", "name-only document", ask(map[string]any{}, map[string]map[string]any{"ann": {"n": "x"}}), true)
	r.want(t, "c4", "c4", "empty document", ask(map[string]any{}, map[string]map[string]any{"ann": {}}), true)
	r.want(t, "c5", "c5", "empty document size", ask(map[string]any{}, map[string]map[string]any{"ann": {}}), true)
	r.want(t, "c4", "c4", "missing get document", ask(map[string]any{}, map[string]map[string]any{}), false)
	r.want(t, "c5", "c5", "missing get document size", ask(map[string]any{}, map[string]map[string]any{}), false)
	r.want(t, "c6", "c6", "nested map of get document", ask(map[string]any{}, map[string]map[string]any{"ann": {"m": map[string]any{"k": 1}}}), true)
	r.want(t, "c6", "c6", "get document field is a list", ask(map[string]any{}, map[string]map[string]any{"ann": {"m": []any{"k"}}}), false)
}

// TestCheckInsideMapExtraListDoesNotLeak has a list plan refuse rather than
// show a document that the nested map rule keeps out, including with ||.
func TestCheckInsideMapExtraListDoesNotLeak(t *testing.T) {
	conds := []string{
		"resource.data.m.s.size() <= 3",
		"resource.data.m.keys().hasOnly(['s'])",
		"resource.data.m.s.size() <= 3 || resource.data.owner == 'nobody'",
		"resource.data.open == true && request.auth.token.lim.size() == 1",
	}
	var lines []string
	for i, c := range conds {
		lines = append(lines, fmt.Sprintf("match /l%d/{id} { allow read: if %s; }", i, c))
	}
	r := checkInsideMapImport(t, lines...)
	bad := map[int][]map[string]any{
		0: {{"m": map[string]any{"s": "abcd"}, "owner": "ann"}, {"m": "s"}, {}},
		1: {{"m": map[string]any{"s": "abc", "x": 1}, "owner": "ann"}, {"m": []any{"s"}}, {}},
		2: {{"m": map[string]any{"s": "abcd"}, "owner": "ann"}, {"m": "s", "owner": "ann"}, {"owner": "ann"}},
		3: {{"open": false, "owner": "ann"}, {"owner": "ann"}},
	}
	for i, c := range conds {
		token := map[string]any{"lim": "x"}
		if i == 3 {
			token = map[string]any{"lim": "xy"}
		}
		typ, rctx, err := r.m.ListAs(fmt.Sprintf("l%d", i), Op{UID: "ann", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.eng.Plan(t.Context(), rules.PlanRequest{Subject: user("ann", r.m.ShapeToken(token)), Action: "list", ResourceType: typ, Context: rctx})
		if err != nil {
			t.Fatalf("list under %s: %v", c, err)
		}
		if plan.Outcome == rules.PlanAllowAll {
			t.Errorf("list under %s shows every document", c)
		}
		for _, doc := range bad[i] {
			for _, p := range plan.Permits {
				if plan.Outcome == rules.PlanConditional && p.Filter != nil && checkInsideMapCovers(t, p.Filter, doc) {
					t.Errorf("list under %s shows %v", c, doc)
				}
			}
			r.want(t, fmt.Sprintf("l%d", i), c, fmt.Sprint(doc), checkInsideMapAsk{action: "list", old: doc, claims: token}, false)
		}
	}
	r.want(t, "l0", conds[0], "get of a short nested text", checkInsideMapAsk{action: "get", old: map[string]any{"m": map[string]any{"s": "abc"}}}, true)
}

// TestCheckInsideMapExtraDiffStillDropped reports diff() inside a map with
// its line and still translates the rules around it.
func TestCheckInsideMapExtraDiffStillDropped(t *testing.T) {
	r := checkInsideMapImport(t,
		"match /ok/{id} { allow update: if request.resource.data.m.keys().hasOnly(['a']); }",
		"match /diff/{id} { allow update: if request.resource.data.m.diff(resource.data.m).affectedKeys().hasOnly(['a']); }",
		"match /also/{id} { allow update: if request.resource.data.m.a.size() <= 2; }")
	rep := r.res.Report
	if rep.Allows != 3 || rep.Translated != 2 || rep.Dropped != 1 {
		t.Fatalf("want 2 translated and 1 dropped:\n%s", rep.Markdown())
	}
	found := false
	for _, is := range rep.Issues {
		if is.Line == 5 && strings.Contains(is.Msg, "diff()") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diff() of a map should be reported on its line:\n%s", rep.Markdown())
	}
	r.want(t, "ok", "ok", "map keys", checkInsideMapAsk{action: "update", old: map[string]any{}, next: map[string]any{"m": map[string]any{"a": 1}}}, true)
	r.want(t, "also", "also", "nested size", checkInsideMapAsk{action: "update", old: map[string]any{}, next: map[string]any{"m": map[string]any{"a": "z"}}}, true)
	r.want(t, "diff", "diff", "dropped diff", checkInsideMapAsk{action: "update", old: map[string]any{"m": map[string]any{"a": 1}}, next: map[string]any{"m": map[string]any{"a": 2}}}, false)
}

// TestCheckInsideMapExtraGetFailClosed has get() of a missing document, or of
// a field that is not a map, refuse keys() and size() even under !.
func TestCheckInsideMapExtraGetFailClosed(t *testing.T) {
	r := checkInsideMapImportAll(t,
		"match /k/{id} { allow get: if get("+checkInsideMapPeople+"$(resource.data.who)).data.roles.keys().hasAny(['admin']); }",
		"match /nk/{id} { allow get: if !(get("+checkInsideMapPeople+"$(resource.data.who)).data.roles.keys().hasAny(['admin'])); }",
		"match /s/{id} { allow get: if get("+checkInsideMapPeople+"ann).data.tags.size() == 2; }",
		"match /ns/{id} { allow get: if !(get("+checkInsideMapPeople+"ann).data.tags.size() == 2); }",
	)
	missing := checkInsideMapAsk{action: "get", old: map[string]any{"who": "ann"}, people: map[string]map[string]any{}}
	r.want(t, "k", "k", "missing person", missing, false)
	r.want(t, "nk", "nk", "missing person", missing, false)
	text := checkInsideMapAsk{action: "get", old: map[string]any{"who": "ann"}, people: map[string]map[string]any{"ann": {"roles": "admin", "tags": "ab"}}}
	r.want(t, "k", "k", "roles is a text", text, false)
	r.want(t, "nk", "nk", "roles is a text", text, false)
	r.want(t, "s", "s", "tags is a text of 2", text, true)
	r.want(t, "s", "s", "tags missing", checkInsideMapAsk{action: "get", old: map[string]any{}, people: map[string]map[string]any{"ann": {}}}, false)
	r.want(t, "ns", "ns", "tags missing", checkInsideMapAsk{action: "get", old: map[string]any{}, people: map[string]map[string]any{"ann": {}}}, false)
}
