package firestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestCheckInsideMapOtherKinds has other rules use the same fields as a list,
// a text, a number and a map. What kind of value is there still decides nothing
// but the answer: there is one, and it is the right one.
func TestCheckInsideMapOtherKinds(t *testing.T) {
	f := checkInsideMapName()
	ann := "get(" + checkInsideMapPeople + "ann).data"
	uses := []string{
		"%s.hasAny(['a', 'b'])", "'a' in %s", "%s == 'abc'", "%s > 1", "%s == true", "%s.a == 'b'", "%s.a.b == 'c'", "%s.a.hasAll(['b'])",
	}
	asks := []struct {
		cond string
		yes  func(v any) *bool
	}{
		{"%s.size() == 3", func(v any) *bool {
			n, ok := checkInsideMapSizeOf(v)
			return checkInsideMapIf(ok, n == 3)
		}},
		{"%s.keys().hasOnly(['a', 'b', 'c'])", func(v any) *bool {
			m, ok := v.(map[string]any)
			yes := true
			for k := range m {
				yes = yes && slices.Contains([]string{"a", "b", "c"}, k)
			}
			return checkInsideMapIf(ok, yes)
		}},
		{"'a' in %s.keys()", func(v any) *bool {
			m, ok := v.(map[string]any)
			_, yes := m["a"]
			return checkInsideMapIf(ok, yes)
		}},
	}
	values := []checkInsideMapCase{
		{"a text", "abc"}, {"a longer text", "abcd"}, {"a list of texts", []any{"a", "b", "c"}}, {"a list of all kinds", []any{"a", int64(1), nil}},
		{"a list of maps", []any{map[string]any{"a": "b"}}}, {"a map", map[string]any{"a": "b", "b": int64(1), "c": nil}},
		{"another map", map[string]any{"a": map[string]any{"b": "c"}, "x": []any{"b"}}}, {"a map with a list", map[string]any{"a": []any{"b"}}},
		{"an empty map", map[string]any{}}, {"an empty list", []any{}},
		{"a number", int64(3)}, {"a fraction", 2.5}, {"a boolean", true}, {"null", nil}, {"nothing", errCheckInsideMapGone},
	}
	for _, place := range []struct{ about, field, other string }{
		{"the document that get() reads, under its own rules", ann + "." + f, "match /people/{id} { allow read, update: if %s; }"},
		{"the document that get() reads, under other rules", ann + "." + f, "match /other/{id} { allow read, update: if %s; }"},
		{"a claim", "request.auth.token." + f, "match /other/{id} { allow read, update: if %s; }"},
		{"the document", "resource.data." + f, "match /c0/{id} { allow get, delete: if %s; }\nmatch /c1/{id} { allow get, delete: if %[1]s; }\nmatch /c2/{id} { allow get, delete: if %[1]s; }"},
		{"a map in the document", "resource.data.m." + f, "match /c0/{id} { allow get, delete: if %s; }\nmatch /c1/{id} { allow get, delete: if %[1]s; }\nmatch /c2/{id} { allow get, delete: if %[1]s; }"},
	} {
		field := place.field
		if strings.HasPrefix(place.other, "match /people") {
			field = "resource.data." + f
		}
		for _, use := range uses {
			lines := []string{fmt.Sprintf(place.other, fmt.Sprintf(use, field))}
			var conds []string
			for _, a := range asks {
				conds = append(conds, fmt.Sprintf(a.cond, place.field))
			}
			lines = append(lines, checkInsideMapMatches(conds, "update")...)
			r := checkInsideMapImportAll(t, lines...)
			for _, c := range values {
				doc := checkInsideMapPut([]string{f}, c.v)
				a := checkInsideMapAsk{action: "update", old: map[string]any{}, next: map[string]any{}, people: map[string]map[string]any{"ann": {}}}
				switch {
				case strings.HasPrefix(place.field, "get("):
					a.people["ann"] = doc
				case strings.HasPrefix(place.field, "request.auth"):
					a.claims = doc
				case strings.HasPrefix(place.field, "resource.data.m."):
					a.old = map[string]any{"m": doc}
				default:
					a.old = doc
				}
				checkInsideMapEach(t, r, conds, fmt.Sprintf("%s in %s, where another rule asks %s", c.about, place.about, fmt.Sprintf(use, "it")), a,
					func(i int) *bool { return asks[i].yes(c.v) })
			}
			if t.Failed() {
				return
			}
		}
	}
}

func checkInsideMapIf(ok, yes bool) *bool {
	if !ok {
		return nil
	}
	return &yes
}

func checkInsideMapSizeOf(v any) (int, bool) {
	switch v := v.(type) {
	case string:
		return len([]rune(v)), true
	case []any:
		return len(v), true
	case map[string]any:
		return len(v), true
	}
	return 0, false
}

// TestCheckInsideMapNumbersFromElsewhere compares size() with numbers that
// aren't written in the rule as a whole number, and with other sizes.
func TestCheckInsideMapNumbersFromElsewhere(t *testing.T) {
	ann := "get(" + checkInsideMapPeople + "ann).data"
	for _, p := range checkInsideMapPlaces() {
		s := p.expr + ".size()"
		n := 3 + rand.IntN(5)
		conds := []string{
			s + " <= resource.data.limit", s + " == request.resource.data.limits.most", "request.auth.token.limit > " + s, s + " != " + ann + ".limit",
			s + " > -1", s + " <= -1", fmt.Sprintf("%s < %d.5", s, n), fmt.Sprintf("%s == %d.0", s, n), fmt.Sprintf("%s >= %d.5", s, n),
			s + " == resource.data.like.size()", s + " < request.resource.data.likes.one.size()",
		}
		r := checkInsideMapImportAll(t, checkInsideMapMatches(conds, "update")...)
		for size := n - 1; size <= n+1; size++ {
			for _, v := range []any{checkInsideMapText(size), checkInsideMapList(size), checkInsideMapMap(checkInsideMapNames(size)...)} {
				whole := func(v any) map[string]any { return checkInsideMapPut(p.path, v) }
				a := p.ask(whole, v, "x")
				a.old["limit"], a.old["like"] = int64(n), checkInsideMapText(n)
				a.next["limits"], a.next["likes"] = map[string]any{"most": int64(n)}, map[string]any{"one": checkInsideMapList(n)}
				a.claims["limit"], a.people["ann"]["limit"] = int64(n), int64(n)
				answers := []bool{size <= n, size == n, n > size, size != n, true, false, size <= n, size == n, size > n, size == n, size < n}
				checkInsideMapEach(t, r, conds, fmt.Sprintf("a %T of %d beside %d", v, size, n), a, func(i int) *bool { return &answers[i] })
			}
		}
	}
}

// TestCheckInsideMapNamesFromElsewhere compares keys() with names that the
// request, the document or the path has.
func TestCheckInsideMapNamesFromElsewhere(t *testing.T) {
	ann := "get(" + checkInsideMapPeople + "ann).data"
	for _, p := range checkInsideMapPlaces() {
		k := p.expr + ".keys()"
		conds := []string{
			k + ".hasOnly(resource.data.names)", k + ".hasAll(request.auth.token.names)", k + ".hasAny(" + ann + ".names)", k + ".hasOnly(request.resource.data.in.names)",
			"id in " + k, "resource.data.name in " + k, "request.auth.token.name in " + k, ann + ".name in " + k, "request.resource.data.in.name in " + k,
			k + ".hasAny([request.auth.uid, 'nobody'])", k + ".hasOnly(['one', resource.data.name])", k + ".hasAll([resource.data.name, 'one'])",
		}
		r := checkInsideMapImportAll(t, checkInsideMapMatches(conds, "update")...)
		names := []any{"one", "two"}
		for _, c := range []struct {
			has     []string
			answers []bool
		}{
			{[]string{"one", "two"}, []bool{true, true, true, true, false, true, true, true, true, false, true, true}},
			{[]string{"one"}, []bool{true, false, true, true, false, false, false, false, false, false, true, false}},
			{[]string{"one", "two", "d", "ann"}, []bool{false, true, true, false, true, true, true, true, true, true, false, true}},
			{[]string{"d"}, []bool{false, false, false, false, true, false, false, false, false, false, false, false}},
			{[]string{}, []bool{true, false, false, true, false, false, false, false, false, false, true, false}},
		} {
			whole := func(v any) map[string]any { return checkInsideMapPut(p.path, v) }
			a := p.ask(whole, checkInsideMapMap(c.has...), map[string]any{"other": "x"})
			for _, doc := range []map[string]any{a.old, a.claims, a.people["ann"]} {
				doc["names"], doc["name"] = names, "two"
			}
			a.next["in"] = map[string]any{"names": names, "name": "two"}
			checkInsideMapEach(t, r, conds, fmt.Sprintf("the keys %q", c.has), a, func(i int) *bool { return &c.answers[i] })
		}
	}
}

// TestCheckInsideMapDeepAndDotted looks into maps at many levels, with names on
// the way that have a dot: such a name isn't two.
func TestCheckInsideMapDeepAndDotted(t *testing.T) {
	n := checkInsideMapNames(6)
	in := func(v any, path ...string) map[string]any {
		for _, name := range slices.Backward(path) {
			v = map[string]any{name: v}
		}
		return v.(map[string]any)
	}
	for _, root := range []struct{ expr, in string }{
		{"resource.data", "resource"}, {"request.resource.data", "next"}, {"request.auth.token", "claims"}, {"get(" + checkInsideMapPeople + "ann).data", "people"},
	} {
		dotted := n[0] + "." + n[1]
		deep := root.expr + "." + strings.Join(n, ".")
		conds := []string{
			fmt.Sprintf("%s.m['%s'].s.size() == 3", root.expr, dotted), fmt.Sprintf("%s.m['%s'].keys().hasOnly(['s'])", root.expr, dotted),
			fmt.Sprintf("%s['%s'].s.size() == 3", root.expr, dotted), fmt.Sprintf("'s' in %s['%s'].keys()", root.expr, dotted),
			deep + ".size() == 3", deep + ".keys().hasAll(['s'])",
		}
		r := checkInsideMapImportAll(t, checkInsideMapMatches(conds, "update")...)
		s := map[string]any{"s": "abc"}
		yes, no := true, false
		for _, c := range []struct {
			about string
			doc   map[string]any
			want  []*bool
		}{
			{"a name with a dot in a map", in(s, "m", dotted), []*bool{&yes, &yes, nil, nil, nil, nil}},
			{"two names in place of one in a map", in(s, "m", n[0], n[1]), []*bool{nil, nil, nil, nil, nil, nil}},
			{"a name with a dot", in(s, dotted), []*bool{nil, nil, &yes, &yes, nil, nil}},
			{"two names in place of one", in(s, n[0], n[1]), []*bool{nil, nil, nil, nil, nil, nil}},
			{"a text six levels down", in("abc", n...), []*bool{nil, nil, nil, nil, &yes, nil}},
			{"a map six levels down", in(s, n...), []*bool{nil, nil, nil, nil, &no, &yes}},
			{"a map five levels down", in(s, n[:5]...), []*bool{nil, nil, nil, nil, nil, nil}},
			{"one name for all the levels", map[string]any{strings.Join(n, "."): s}, []*bool{nil, nil, nil, nil, nil, nil}},
		} {
			a := checkInsideMapAsk{action: "update", old: map[string]any{}, next: map[string]any{}, people: map[string]map[string]any{"ann": {}}}
			checkInsideMapPlace{in: root.in}.set(&a, c.doc)
			checkInsideMapEach(t, r, conds, c.about, a, func(i int) *bool { return c.want[i] })
		}
	}
}

// TestCheckInsideMapNewTexts has a text that somebody writes be as long inside
// a map as at the top.
func TestCheckInsideMapNewTexts(t *testing.T) {
	var lines []string
	for n := range 12 {
		lines = append(lines,
			fmt.Sprintf("match /top%d/{id} { allow update: if request.resource.data.s.size() == %d; }", n, n),
			fmt.Sprintf("match /in%d/{id} { allow update: if request.resource.data.m.s.size() == %d; }", n, n),
			fmt.Sprintf("match /deep%d/{id} { allow update: if request.resource.data.m.n.s.size() == %d; }", n, n))
	}
	r := checkInsideMapImportAll(t, lines...)
	for _, s := range []string{"", "abc", "äöü", "e\u0301", "漢字", "😀", "a😀b", "👨‍👩‍👧", "𝒳𝒴", " a ", checkInsideMapText(1 + rand.IntN(9))} {
		a := checkInsideMapAsk{action: "update", old: map[string]any{"s": "other", "m": map[string]any{"s": "other"}},
			next: map[string]any{"s": s, "m": map[string]any{"s": s, "n": map[string]any{"s": s}}}}
		seen := 0
		for n := range 12 {
			top, err := r.decide(t, fmt.Sprintf("top%d", n), a)
			if err != nil {
				t.Fatal(err)
			}
			if top {
				seen++
			}
			for _, coll := range []string{"in", "deep"} {
				r.want(t, fmt.Sprintf("%s%d", coll, n), fmt.Sprintf("%s: size() == %d", coll, n), fmt.Sprintf("%q", s), a, top)
			}
		}
		if seen != 1 {
			t.Errorf("%q has %d sizes at the top", s, seen)
		}
	}
}

// TestCheckInsideMapFunctionsWhole hands a whole document to functions, and a
// limit that isn't written in the rule.
func TestCheckInsideMapFunctionsWhole(t *testing.T) {
	f := checkInsideMapNames(3)
	r := checkInsideMapImportAll(t,
		fmt.Sprintf("function person() { return get(%sann).data; }", checkInsideMapPeople),
		fmt.Sprintf("function ok(a) { return a.keys().hasOnly(['%s', '%s']); }", f[0], f[1]),
		"function short(v, n) { return v.size() <= n; }",
		"match /whole/{id} { allow update: if ok(person()); }",
		"match /not/{id} { allow update: if !ok(person()); }",
		fmt.Sprintf("match /doc/{id} { allow update: if short(resource.data.m.%s, resource.data.limit); }", f[0]),
		fmt.Sprintf("match /claim/{id} { allow update: if short(person().%s, request.auth.token.limit); }", f[0]))
	for _, c := range []struct {
		about                 string
		person                map[string]any
		whole, not, doc, clai bool
	}{
		{"a short text", map[string]any{f[0]: "abc"}, true, false, true, true},
		{"a text at the limit and null", map[string]any{f[0]: "abcd", f[1]: nil}, true, false, true, true},
		{"a longer text", map[string]any{f[0]: "abcde"}, true, false, false, false},
		{"a list and a name too many", map[string]any{f[0]: []any{"a", int64(1)}, f[2]: "x"}, false, true, true, true},
		{"nothing in it", map[string]any{}, true, false, false, false},
		{"no document", nil, false, false, false, false},
	} {
		a := checkInsideMapAsk{action: "update", old: map[string]any{"m": c.person, "limit": int64(4)}, next: map[string]any{}, claims: map[string]any{"limit": int64(4)}}
		if c.person != nil {
			a.people = map[string]map[string]any{"ann": c.person}
		}
		r.want(t, "whole", "ok(person())", c.about, a, c.whole)
		r.want(t, "not", "!ok(person())", c.about, a, c.not)
		r.want(t, "doc", "short() of the document", c.about, a, c.doc)
		r.want(t, "claim", "short() of get()", c.about, a, c.clai)
	}
}

// TestCheckInsideMapListOfSeveral has rules that ask a map and something
// else. What a list is planned with may leave out neither.
func TestCheckInsideMapListOfSeveral(t *testing.T) {
	keys, size, none := "resource.data.m.keys().hasOnly(['s', 't'])", "resource.data.m.s.size() <= 3", "!('x' in resource.data.m.keys())"
	open, mine := "resource.data.open == true", "resource.data.owner == request.auth.uid"
	good := map[string]any{"s": "abc"}
	type listed struct {
		cond string
		no   []map[string]any
	}
	bad := func(ms ...any) []map[string]any {
		out := []map[string]any{{"open": true, "owner": "ann"}, {"open": true, "owner": "ann", "m": "s"}, {"open": true, "owner": "ann", "m": []any{"s"}}, {"open": true, "owner": "ann", "m": nil}, {}}
		for _, m := range ms {
			out = append(out, map[string]any{"open": true, "owner": "ann", "m": m})
		}
		return append(out, map[string]any{"open": false, "owner": "ben", "m": map[string]any{"s": "abcd", "x": "y"}})
	}
	tooMany, tooLong := map[string]any{"s": "abc", "x": "y"}, map[string]any{"s": "abcd"}
	neither := []map[string]any{{"open": false, "owner": "ben", "m": good}, {"m": good}}
	var cases []listed
	for _, c := range []struct {
		ask string
		no  []map[string]any
	}{{keys, bad(tooMany)}, {size, bad(tooLong, map[string]any{"s": int64(1)}, map[string]any{"t": "x"})}, {none, bad(tooMany)}} {
		both := append(slices.Clone(c.no), neither...)
		cases = append(cases,
			listed{open + " && " + c.ask, both}, listed{c.ask + " && " + open, both}, listed{c.ask + " && " + mine, both},
			listed{"!(!(" + c.ask + ") || " + "resource.data.open != true)", both},
			listed{open + " && " + mine + " && " + c.ask, both},
			listed{"(" + c.ask + " && " + open + ") || (" + c.ask + " && " + mine + ")", both},
			listed{open + " && (" + c.ask + " || resource.data.owner == 'nobody')", both},
			listed{"request.auth.uid == 'ann' && " + c.ask, c.no},
			listed{"(" + c.ask + ") || resource.data.owner == 'nobody'", c.no})
	}
	var lines []string
	for i, c := range cases {
		lines = append(lines, fmt.Sprintf("match /l%d/{id} { allow read: if %s; }", i, c.cond))
	}
	r := checkInsideMapImport(t, lines...)
	for i, c := range cases {
		typ, rctx, err := r.m.ListAs(fmt.Sprintf("l%d", i), Op{UID: "ann"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.eng.Plan(t.Context(), rules.PlanRequest{Subject: user("ann", map[string]any{}), Action: "list", ResourceType: typ, Context: rctx})
		if err != nil {
			t.Fatalf("a list under %s: %v", c.cond, err)
		}
		if plan.Outcome == rules.PlanAllowAll {
			t.Errorf("a list under %s shows every document", c.cond)
		}
		for _, doc := range c.no {
			for _, p := range plan.Permits {
				if plan.Outcome == rules.PlanConditional && p.Filter != nil && checkInsideMapCovers(t, p.Filter, doc) {
					t.Errorf("a list under %s shows %v", c.cond, doc)
				}
			}
			for _, action := range []string{"list", "get"} {
				r.want(t, fmt.Sprintf("l%d", i), c.cond, fmt.Sprint("a ", action, " and ", doc), checkInsideMapAsk{action: action, old: doc}, false)
			}
		}
	}
	r.want(t, "l0", cases[0].cond, "a get of a good document", checkInsideMapAsk{action: "get", old: map[string]any{"open": true, "m": good}}, true)
}
