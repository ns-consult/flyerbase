package dataapi

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Each rule goes through the normal import, save, reload and Data API decision.
func readEntryRule(t *testing.T, action, cond string) findKeyOfMapEnv {
	t.Helper()
	e := findKeyOfMapLoad(t, fmt.Sprintf("    match /rows/{id} { allow %s: if %s; }", action, cond))
	e.requireFull()
	if e.res.Report.Translated != 1 {
		t.Fatalf("missing rule: %s", cond)
	}
	return e
}

func TestReadEntryDemo(t *testing.T) {
	e := findKeyOfMapLoad(t, "    match /notes/{id} { allow get: if resource.data.owners[0] == request.auth.uid; }")
	fmt.Printf("Imported %d of 1 rule\n", e.res.Report.Translated)
	doc := map[string]any{"owners": []any{"mira", "jo"}}
	first := e.decide("get", "notes/n", "mira", nil, nil, doc, nil)
	second := e.decide("get", "notes/n", "jo", nil, nil, doc, nil)
	fmt.Printf("Mira, first owner, can read: %t\nJo, second owner, can read: %t\n", first, second)
	e.requireFull()
	if !first || second {
		t.Fatal("only the first owner should be able to read")
	}
}

type readEntryCase struct {
	value any
	want  bool
}

func readEntryCheck(t *testing.T, cond string, cases ...readEntryCase) {
	t.Helper()
	e := readEntryRule(t, "get", strings.ReplaceAll(cond, "@", "resource.data.a"))
	for i, c := range cases {
		doc := map[string]any{"a": c.value}
		if got := e.decide("get", fmt.Sprintf("rows/r%d", i), "viewer", nil, nil, doc, nil); got != c.want {
			t.Errorf("%s for %#v: got %t, want %t", cond, c.value, got, c.want)
		}
	}
}

func TestReadEntrySources(t *testing.T) {
	uid := findKeyOfMapID("person")
	other := findKeyOfMapID("other")
	field := findKeyOfMapID("items")
	pos := 2 + rand.IntN(6)
	for _, src := range []struct{ name, action, root string }{
		{"stored", "get", "resource.data"},
		{"new", "create", "request.resource.data"},
		{"claim", "get", "request.auth.token"},
		{"lookup", "get", "get(/databases/$(database)/documents/catalog/$(id)).data"},
	} {
		t.Run(src.name, func(t *testing.T) {
			list := src.root + ".box.inner." + field
			for _, last := range []bool{false, true} {
				sub := fmt.Sprint(pos)
				if last {
					sub = list + ".size() - 1"
				}
				e := readEntryRule(t, src.action, fmt.Sprintf("%s[%s] == request.auth.uid", list, sub))
				for _, n := range []int{0, 1, pos, pos + 1, pos + 3} {
					for _, at := range []int{0, pos, n - 1, -1} {
						values := make([]any, n)
						for i := range values {
							values[i] = other
							if i == at {
								values[i] = uid
							}
						}
						doc := map[string]any{"box": map[string]any{"inner": map[string]any{field: values}}}
						empty := map[string]any{"unrelated": true}
						var old, next, claims map[string]any
						var docs map[string]map[string]any
						old = empty
						switch src.name {
						case "stored":
							old = doc
						case "new":
							old = nil
							next = doc
						case "claim":
							claims = doc
						case "lookup":
							docs = map[string]map[string]any{"catalog/row": doc}
						}
						idx := pos
						if last {
							idx = n - 1
						}
						want := idx >= 0 && idx < n && idx == at
						if got := e.decide(src.action, "rows/row", uid, claims, docs, old, next); got != want {
							t.Errorf("%s[%s] length=%d match=%d got %t want %t", list, sub, n, at, got, want)
						}
					}
				}
			}
		})
	}
}

func TestReadEntryUpdates(t *testing.T) {
	uid := findKeyOfMapID("owner")
	e := readEntryRule(t, "update", "resource.data.people[0] == request.auth.uid && request.resource.data.people[request.resource.data.people.size()-1] == resource.data.people[0]")
	doc := func(v ...any) map[string]any { return map[string]any{"people": v} }
	for _, tc := range []struct {
		old, next map[string]any
		want      bool
	}{
		{doc(uid, "b"), doc("b", "c", uid), true}, {doc(uid), doc(uid), true},
		{doc("b", uid), doc(uid), false}, {doc(uid), doc(uid, "b"), false},
		{doc(uid), doc(), false}, {doc(), doc(uid), false},
	} {
		if got := e.decide("update", "rows/r", uid, nil, nil, tc.old, tc.next); got != tc.want {
			t.Errorf("%v to %v got %t", tc.old, tc.next, got)
		}
	}
}

func TestReadEntryKinds(t *testing.T) {
	for _, tc := range []struct {
		expr    string
		yes, no any
	}{
		{"@[1] is bool", false, "false"}, {"@[1] is string", "4", 4}, {"@[1] is int", 4, 4.25},
		{"@[1] is map", map[string]any{"a": true}, []any{"a"}},
		{"@[1] == null", nil, "null"}, {"@[1] == false", false, 0},
		{"@[1] in ['green', 'blue']", "blue", "red"}, {"!(@[1] in [1,3])", 2, 3},
		{"@[1] > 3", 3.5, 3}, {"@[1] == @[0]", "first", "second"},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			readEntryCheck(t, tc.expr, readEntryCase{[]any{"first", tc.yes}, true}, readEntryCase{[]any{"first", tc.no}, false}, readEntryCase{[]any{"first"}, false})
		})
	}
}

func TestReadEntryMap(t *testing.T) {
	item := map[string]any{"price": 2.5, "name": "cup"}
	list := func(v any) []any { return []any{map[string]any{"extra": true}, v} }
	for _, tc := range []struct {
		cond string
		bad  any
	}{
		{"@[1].price > 0", map[string]any{"price": -1}},
		{"@[1].name in ['cup','jar']", map[string]any{"name": "lid"}},
		{"@[1].keys().hasOnly(['price','name'])", map[string]any{"price": 2, "hidden": nil}},
		{"@[@.size()-1].keys().hasAll(['price','name'])", map[string]any{"price": 2}},
	} {
		t.Run(tc.cond, func(t *testing.T) {
			readEntryCheck(t, tc.cond, readEntryCase{list(item), true}, readEntryCase{list(tc.bad), false}, readEntryCase{list("cup"), false}, readEntryCase{[]any{}, false})
		})
	}
	readEntryCheck(t, "!(@[0].detail.name == 'cup')", readEntryCase{[]any{map[string]any{"detail": map[string]any{"name": "lid"}}}, true}, readEntryCase{[]any{map[string]any{"detail": map[string]any{}}}, false})
}

func TestReadEntryErrors(t *testing.T) {
	for _, index := range []string{"1", "resource.data.a.size()-1", "-1"} {
		for _, expr := range []string{"@ != 'stop'", "!(@ == 'stop')", "!(@ is int)", "!(@ in ['stop'])"} {
			cond := strings.ReplaceAll(expr, "@", "resource.data.a["+index+"]")
			t.Run(cond, func(t *testing.T) {
				e := readEntryRule(t, "get", cond)
				for _, doc := range []map[string]any{
					{"z": true}, {"a": nil}, {"a": false}, {"a": 17}, {"a": map[string]any{"1": "go"}}, {"a": []any{}}, {"a": []any{"go"}}, {"a": []any{"stop", "go"}}, {"a": []any{"go", "stop"}},
				} {
					a, _ := doc["a"].([]any)
					i := 1
					if index == "-1" {
						i = -1
					} else if index != "1" {
						i = len(a) - 1
					}
					want := i >= 0 && i < len(a) && (a[i] != "stop" || expr == "!(@ is int)")
					if got := e.decide("get", "rows/a", "u", nil, nil, doc, nil); got != want {
						t.Errorf("%s for %v got %v want %v", cond, doc, got, want)
					}
				}
			})
		}
	}
}

func TestReadEntryGuardAndText(t *testing.T) {
	readEntryCheck(t, "@.size() < 2 || @[1] == 'x'", readEntryCase{[]any{}, true}, readEntryCase{[]any{"no"}, true}, readEntryCase{[]any{"no", "x"}, true}, readEntryCase{[]any{"x", "no"}, false}, readEntryCase{[]any{"no", "no"}, false})
	readEntryCheck(t, "@[0] == 'é'", readEntryCase{"éclair", true}, readEntryCase{"café", false}, readEntryCase{"", false})
	readEntryCheck(t, "@[1] != 'b'", readEntryCase{"ab", false}, readEntryCase{"ac", true}, readEntryCase{"a", false})
	readEntryCheck(t, "@[@.size()-1] == 'z'", readEntryCase{"az", true}, readEntryCase{"za", false}, readEntryCase{"", false})
	readEntryCheck(t, "int(@.split('-')[1]) == 12", readEntryCase{"2026-12-01", true}, readEntryCase{"2026-11-12", false})
}

func TestReadEntryReport(t *testing.T) {
	// The type guard disambiguates a computed integer position from the
	// supported map lookup by a string field or claim.
	for _, bad := range []string{
		"resource.data.i is int && resource.data.tags[resource.data.i] == 'ok'",
		"request.auth.token.i is int && resource.data.tags[request.auth.token.i] == 'ok'",
		"resource.data.m['p_' + request.auth.uid] == 'ok'",
		"resource.data.m[request.auth.uid[0:2]] == 'ok'",
		"resource.data.rows[0].tags[0] == 'ok'",
		"resource.data.rows[0][0] == 'ok'",
		"resource.data.tags[resource.data.other.size() - 1] == 'ok'",
	} {
		t.Run(bad, func(t *testing.T) {
			body := "    match /rows/{id} {\n      allow get: if resource.data.tags[0] == 'ok';\n      allow delete: if " + bad + ";\n    }"
			e := findKeyOfMapLoad(t, body)
			r := e.res.Report
			if r.Translated != 1 || r.Dropped != 1 || r.Partial != 0 || len(r.Issues) == 0 {
				t.Fatal(r.Markdown())
			}
			found := false
			for _, issue := range r.Issues {
				if issue.Line == 6 && issue.Severity == firestore.SevUntranslated {
					found = true
				}
			}
			if !found {
				t.Fatal(r.Markdown())
			}
			doc := map[string]any{"tags": []any{"ok"}, "i": 0, "other": []any{true}, "m": map[string]any{"p_viewer": "ok", "vi": "ok"}, "rows": []any{map[string]any{"tags": []any{"ok"}}}}
			for _, action := range []string{"get", "delete"} {
				if got := e.decide(action, "rows/r", "viewer", map[string]any{"i": 0}, nil, doc, nil); got != (action == "get") {
					t.Errorf("unexpected %s result %t", action, got)
				}
			}
		})
	}
}

func TestReadEntryQuery(t *testing.T) {
	uid := findKeyOfMapID("person")
	for _, tc := range []struct {
		cond string
		at   int
	}{
		{"resource.data.members[0] == request.auth.uid", 0},
		{"resource.data.members[resource.data.members.size()-1] == request.auth.uid", 1},
	} {
		t.Run(tc.cond, func(t *testing.T) {
			e := readEntryRule(t, "read", tc.cond)
			plan, filter, err := e.plan("rows", uid, nil, nil)
			if err != nil && !errors.Is(err, ErrDenied) {
				t.Fatal(err)
			}
			for i, members := range [][]any{{uid, "b"}, {"b", uid}, {uid, uid}, {"b", "b"}, {}} {
				doc := map[string]any{"members": members}
				want := len(members) > 0 && members[tc.at] == uid
				if got := e.decide("get", fmt.Sprintf("rows/d%d", i), uid, nil, nil, doc, nil); got != want {
					t.Errorf("get for %v got %t want %t", members, got, want)
				}
				if want || err != nil || plan.Outcome == rules.PlanDenyAll {
					continue
				}
				if plan.Outcome == rules.PlanAllowAll || filter.pred == nil {
					t.Errorf("unrestricted query includes %v", doc)
					continue
				}
				for _, p := range plan.Permits {
					if p.Filter != nil && findKeyOfMapFilterMatches(t, p.Filter, doc) {
						t.Errorf("filter includes %v", doc)
					}
				}
			}
		})
	}
}

// Exercise the same entry operations away from the stored document, including
// a lookup whose own ID and list differ from the row being evaluated.
func TestReadEntryAcrossSources(t *testing.T) {
	tag := findKeyOfMapID("tag")
	item := func(name string) map[string]any { return map[string]any{"name": name, "price": int64(5)} }
	doc := func(values ...any) map[string]any { return map[string]any{"items": values} }
	for _, src := range []struct{ action, root string }{
		{"create", "request.resource.data.items"},
		{"get", "request.auth.token.items"},
		{"get", "get(/databases/$(database)/documents/catalog/fixed).data.items"},
	} {
		t.Run(src.root, func(t *testing.T) {
			cond := strings.ReplaceAll("@[0] is map && @[0].keys().hasOnly(['price','name']) && @[@.size()-1].price > 0 && @[0].name in ['other','"+tag+"']", "@", src.root)
			for _, rule := range []string{cond, "!(@[0].name == 'wrong')"} {
				e := readEntryRule(t, src.action, strings.ReplaceAll(rule, "@", src.root))
				for _, tc := range []struct {
					value map[string]any
					want  bool
				}{
					{doc(item(tag), item("wrong")), true},
					{doc(item("wrong"), item(tag)), false},
					{doc(), false}, {doc(nil), false}, {map[string]any{"items": nil}, false}, {map[string]any{}, false},
				} {
					old := doc(item("wrong"))
					var next, token map[string]any
					var docs map[string]map[string]any
					switch {
					case src.action == "create":
						old = nil
						next = tc.value
					case strings.HasPrefix(src.root, "get("):
						docs = map[string]map[string]any{"catalog/fixed": tc.value, "catalog/r": old}
					default:
						token = tc.value
					}
					if got := e.decide(src.action, "rows/r", "viewer", token, docs, old, next); got != tc.want {
						t.Errorf("%s for %v got %t", rule, tc.value, got)
					}
				}
			}
		})
	}
}

func TestReadEntryPositionAndMembership(t *testing.T) {
	uid := findKeyOfMapID("owner")
	group := []any{"second", uid}
	e := readEntryRule(t, "get", "resource.data.people[1] in request.auth.token.group")
	for _, v := range []struct {
		people []any
		want   bool
	}{
		{[]any{"first", uid, "third"}, true}, {[]any{uid, "absent"}, false}, {[]any{"absent", "second"}, true}, {[]any{uid}, false},
	} {
		if got := e.decide("get", "rows/r", uid, map[string]any{"group": group}, nil, map[string]any{"people": v.people}, nil); got != v.want {
			t.Errorf("%v in %v got %t", v.people, group, got)
		}
	}
	readEntryCheck(t, "@[0] != @[1]", readEntryCase{[]any{"a", "a"}, false}, readEntryCase{[]any{"b", "a"}, true}, readEntryCase{[]any{"a"}, false})
	readEntryCheck(t, "@[10] == 'target'", readEntryCase{[]any{"a", "a", "a", "a", "a", "a", "a", "a", "a", "a", "target"}, true}, readEntryCase{[]any{"target", "target"}, false})
}
