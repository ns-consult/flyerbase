package firestore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

const checkInsideMapPeople = "/databases/$(database)/documents/people/"

// checkInsideMapRules is an imported rules file, as it is once it was written
// to a directory and read again.
type checkInsideMapRules struct {
	res *Result
	eng *rules.Engine
	m   *Manifest
}

func checkInsideMapImport(t *testing.T, lines ...string) *checkInsideMapRules {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	return &checkInsideMapRules{res: res, eng: rules.New(rs), m: m}
}

func checkInsideMapImportAll(t *testing.T, lines ...string) *checkInsideMapRules {
	t.Helper()
	r := checkInsideMapImport(t, lines...)
	if rep := r.res.Report; rep.Translated != rep.Allows || rep.Dropped != 0 || rep.Partial != 0 {
		t.Fatalf("%d of %d rules were translated:\n%s", rep.Translated, rep.Allows, rep.Markdown())
	}
	return r
}

// checkInsideMapAsk is one request. Its people are the documents that get()
// finds, by their ids.
type checkInsideMapAsk struct {
	action    string
	old, next map[string]any
	guest     bool
	claims    map[string]any
	people    map[string]map[string]any
}

type checkInsideMapLoader struct {
	m    *Manifest
	docs map[string]map[string]any
}

func (l checkInsideMapLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	for _, ti := range l.m.Types {
		if ti.Name != string(uid.Type) || ti.Collection == "" {
			continue
		}
		if doc := l.docs[ti.Collection+"/"+string(uid.ID)]; doc != nil {
			return &rules.Loaded{Attrs: doc, Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(ti.Collection))}}, nil
		}
	}
	return nil, nil
}

// decide is the rules' answer. That they can't be asked is an error, which the
// Data API answers with a 400.
func (r *checkInsideMapRules) decide(t *testing.T, coll string, a checkInsideMapAsk) (bool, error) {
	t.Helper()
	docs := map[string]map[string]any{}
	for id, doc := range a.people {
		docs["people/"+id] = doc
	}
	r.eng.Loader = checkInsideMapLoader{m: r.m, docs: docs}
	op := Op{Path: coll + "/d", Old: a.old, Next: a.next, Read: func(path string) (map[string]any, error) { return docs[path], nil }}
	who := guest
	if !a.guest {
		op.UID, op.Token = "ann", a.claims
		who = user("ann", r.m.ShapeToken(a.claims))
	}
	ref, rctx, err := r.m.Request(op)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	d, err := r.eng.Evaluate(ctx, rules.Request{Subject: who, Action: a.action, Resource: ref, Context: rctx})
	return d.Allow, err
}

func (r *checkInsideMapRules) want(t *testing.T, coll, rule, about string, a checkInsideMapAsk, want bool) {
	t.Helper()
	got, err := r.decide(t, coll, a)
	if err != nil {
		t.Errorf("%s with %s: got an error and no answer: %v", rule, about, err)
	} else if got != want {
		t.Errorf("%s with %s: got %v, want %v", rule, about, got, want)
	}
}

func checkInsideMapName() string {
	b := make([]byte, 5)
	for i := range b {
		b[i] = byte('a' + rand.IntN(26))
	}
	return "f" + string(b)
}

func checkInsideMapNames(n int) []string {
	var out []string
	for len(out) < n {
		if s := checkInsideMapName(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func checkInsideMapText(n int) string {
	letters := []rune("abcxyzäß漢 .'\"/")
	out := make([]rune, n)
	for i := range out {
		out[i] = letters[rand.IntN(len(letters))]
	}
	return string(out)
}

func checkInsideMapList(n int) []any {
	kinds := []any{"a", "a", int64(1), int64(1), true, nil, 2.5, map[string]any{"a": "b"}, []any{"x", "y"}}
	out := make([]any, n)
	for i := range out {
		out[i] = kinds[rand.IntN(len(kinds))]
	}
	return out
}

func checkInsideMapMap(names ...string) map[string]any {
	kinds := []any{"a", int64(1), true, nil, "", 2.5, map[string]any{"a": "b"}, []any{"x", "y"}}
	out := map[string]any{}
	for _, name := range names {
		out[name] = kinds[rand.IntN(len(kinds))]
	}
	return out
}

// errCheckInsideMapGone stands for a field that isn't there.
var errCheckInsideMapGone = errors.New("no such field")

// checkInsideMapPlace is somewhere a rule reads a value.
type checkInsideMapPlace struct {
	expr string
	in   string // resource, next, claims or people
	path []string
}

// checkInsideMapPut is a document with v at path. Beside it, at each level, is another field.
func checkInsideMapPut(path []string, v any) map[string]any {
	out := map[string]any{"beside": "x"}
	if len(path) > 1 {
		out[path[0]] = checkInsideMapPut(path[1:], v)
	} else if gone, ok := v.(error); !ok || !errors.Is(gone, errCheckInsideMapGone) {
		out[path[0]] = v
	}
	return out
}

func checkInsideMapPlaces() []checkInsideMapPlace {
	var out []checkInsideMapPlace
	for _, root := range []struct {
		expr, in string
		depths   []int
	}{
		{"resource.data", "resource", []int{2, 4}},
		{"request.resource.data", "next", []int{2, 3}},
		{"request.auth.token", "claims", []int{1, 2, 3}},
		{"get(" + checkInsideMapPeople + "ann).data", "people", []int{1, 2, 3}},
	} {
		for i, depth := range root.depths {
			p := checkInsideMapPlace{in: root.in, path: checkInsideMapNames(depth), expr: root.expr}
			for k, name := range p.path {
				if i == 1 && k == depth-1 {
					p.expr += "['" + name + "']"
				} else {
					p.expr += "." + name
				}
			}
			out = append(out, p)
		}
	}
	return out
}

// ask is a request with v in this place, and decoy in the same place of
// everything else that a rule can read.
func (p checkInsideMapPlace) ask(whole func(v any) map[string]any, v, decoy any) checkInsideMapAsk {
	in := func(name string) map[string]any {
		if name == p.in {
			return whole(v)
		}
		return whole(decoy)
	}
	return checkInsideMapAsk{action: "update", old: in("resource"), next: in("next"), claims: in("claims"),
		people: map[string]map[string]any{"ann": in("people"), "ben": whole(decoy)}}
}

type checkInsideMapCase struct {
	about string
	v     any
}

type checkInsideMapDoc struct {
	about string
	doc   map[string]any
}

// set has a's rule read doc where p is.
func (p checkInsideMapPlace) set(a *checkInsideMapAsk, doc map[string]any) {
	switch p.in {
	case "resource":
		a.old = doc
	case "next":
		a.next = doc
	case "claims":
		a.claims = doc
	case "people":
		a.people["ann"] = doc
	}
}

// checkInsideMapNoMaps are values that have no keys.
func checkInsideMapNoMaps(name string) []checkInsideMapCase {
	return []checkInsideMapCase{
		{"a text", name}, {"an empty text", ""}, {"a list", []any{name}}, {"an empty list", []any{}},
		{"a number", int64(3)}, {"a fraction", 2.5}, {"a boolean", true}, {"null", nil}, {"nothing", errCheckInsideMapGone},
	}
}

// checkInsideMapBroken puts something that isn't a map on the way to the
// place, or nothing.
func checkInsideMapBroken(p checkInsideMapPlace) []checkInsideMapDoc {
	var out []checkInsideMapDoc
	last := p.path[len(p.path)-1]
	for n := 1; n < len(p.path); n++ {
		for _, c := range checkInsideMapNoMaps(last) {
			out = append(out, checkInsideMapDoc{fmt.Sprintf("%s at step %d of the way", c.about, n), checkInsideMapPut(p.path[:n], c.v)})
		}
	}
	if len(p.path) > 1 {
		// The field is elsewhere, and not in the map that the rule names.
		there := checkInsideMapPut(p.path, errCheckInsideMapGone)
		there[last] = map[string]any{last: "abc"}
		there[strings.Join(p.path, ".")] = map[string]any{last: "abc"}
		out = append(out, checkInsideMapDoc{"the field outside of its map", there})
	}
	return out
}

// checkInsideMapMatches is a match for each of conds, for each with ! before it,
// and for each with another reason to say yes behind it.
func checkInsideMapMatches(conds []string, action string) []string {
	var out []string
	for i, c := range conds {
		out = append(out, fmt.Sprintf("match /c%d/{id} { allow %s: if %s; }", i, action, c),
			fmt.Sprintf("match /n%d/{id} { allow %s: if !(%s); }", i, action, c),
			fmt.Sprintf("match /o%d/{id} { allow %s: if %s || request.auth.uid == 'ann'; }", i, action, c))
	}
	return out
}

// checkInsideMapEach asks each of conds, with and without a ! before it and
// with another reason to say yes behind it. An answer that is nil is one that
// Firestore gives none for: a no, also with a !.
func checkInsideMapEach(t *testing.T, r *checkInsideMapRules, conds []string, about string, a checkInsideMapAsk, answer func(i int) *bool) {
	t.Helper()
	for i, c := range conds {
		yes := answer(i)
		r.want(t, fmt.Sprintf("c%d", i), c, about, a, yes != nil && *yes)
		r.want(t, fmt.Sprintf("n%d", i), "!("+c+")", about, a, yes != nil && !*yes)
		r.want(t, fmt.Sprintf("o%d", i), c+" || true", about, a, true)
	}
}

func checkInsideMapVerdict(yes bool) string {
	if yes {
		return "allowed"
	}
	return "refused"
}

// TestCheckInsideMapDemo writes addresses under the rule of the item.
func TestCheckInsideMapDemo(t *testing.T) {
	r := checkInsideMapImport(t,
		"match /shops/{id} {",
		"  allow update: if request.resource.data.address.keys().hasOnly(['street', 'city'])",
		"    && request.resource.data.address.street.size() <= 20;",
		"}")
	fmt.Printf("%d of %d rules translated\n", r.res.Report.Translated, r.res.Report.Allows)
	for _, c := range []struct {
		about   string
		address any
		want    bool
	}{
		{"street and city", map[string]any{"street": "Main Street 1", "city": "Basel"}, true},
		{"only a street", map[string]any{"street": "Main Street 1"}, true},
		{"a street of 21 letters", map[string]any{"street": strings.Repeat("a", 21), "city": "Basel"}, false},
		{"a field too many", map[string]any{"street": "Main Street 1", "admin": true}, false},
		{"no street", map[string]any{"city": "Basel"}, false},
		{"an address that is a text", "Main Street 1", false},
	} {
		yes, err := r.decide(t, "shops", checkInsideMapAsk{action: "update", old: map[string]any{}, next: map[string]any{"address": c.address}})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("address with %-24s %s\n", c.about+":", checkInsideMapVerdict(yes))
		if yes != c.want {
			t.Errorf("%s: got %s", c.about, checkInsideMapVerdict(yes))
		}
	}
}

// TestCheckInsideMapSizes compares size() of a value of each kind, in each
// place, with numbers just below, at and above it.
func TestCheckInsideMapSizes(t *testing.T) {
	ops := []struct {
		op, flip string
		holds    func(a, b int) bool
	}{
		{"==", "==", func(a, b int) bool { return a == b }},
		{"!=", "!=", func(a, b int) bool { return a != b }},
		{"<", ">", func(a, b int) bool { return a < b }},
		{"<=", ">=", func(a, b int) bool { return a <= b }},
		{">", "<", func(a, b int) bool { return a > b }},
		{">=", "<=", func(a, b int) bool { return a >= b }},
	}
	for at, p := range checkInsideMapPlaces() {
		n := 2 + rand.IntN(5)
		if at%3 == 2 {
			n = 100 + rand.IntN(200)
		}
		var conds []string
		for i, o := range ops {
			if i%2 == rand.IntN(2) {
				conds = append(conds, fmt.Sprintf("%d %s %s.size()", n, o.flip, p.expr))
			} else {
				conds = append(conds, fmt.Sprintf("%s.size() %s %d", p.expr, o.op, n))
			}
		}
		// Nothing, and whether there is anything, are numbers like others.
		for _, o := range ops {
			conds = append(conds, fmt.Sprintf("%s.size() %s 0", p.expr, o.op))
		}
		r := checkInsideMapImportAll(t, checkInsideMapMatches(conds, "update")...)
		check := func(about string, a checkInsideMapAsk, size int) {
			t.Helper()
			checkInsideMapEach(t, r, conds, about, a, func(i int) *bool {
				if size < 0 {
					return nil
				}
				limit := n
				if i >= len(ops) {
					limit = 0
				}
				yes := ops[i%len(ops)].holds(size, limit)
				return &yes
			})
		}
		sized := func(size int) []checkInsideMapCase {
			return []checkInsideMapCase{
				{fmt.Sprintf("a text of %d", size), checkInsideMapText(size)},
				{fmt.Sprintf("a list of %d", size), checkInsideMapList(size)},
				{fmt.Sprintf("a map of %d", size), checkInsideMapMap(checkInsideMapNames(size)...)},
			}
		}
		whole := func(v any) map[string]any { return checkInsideMapPut(p.path, v) }
		for _, size := range []int{0, 1, n - 1, n, n + 1, 300 + rand.IntN(100)} {
			for _, c := range sized(size) {
				// What else can be read has another size, so that only the right
				// place gives the right answer.
				other := []int{0, n - 1, n, n + 1}[rand.IntN(4)]
				if other == size {
					other = n + 2
				}
				check(c.about, p.ask(whole, c.v, sized(other)[rand.IntN(3)].v), size)
			}
		}
		decoy := func() any { return sized([]int{0, n - 1, n, n + 1}[rand.IntN(4)])[rand.IntN(3)].v }
		for _, c := range checkInsideMapNoMaps("x")[4:] {
			check(c.about, p.ask(whole, c.v, decoy()), -1)
		}
		for _, c := range checkInsideMapBroken(p) {
			a := p.ask(whole, errCheckInsideMapGone, decoy())
			p.set(&a, c.doc)
			check(c.about, a, -1)
		}
		if p.in == "claims" {
			a := p.ask(whole, checkInsideMapText(n), checkInsideMapText(n))
			a.guest = true
			for i, c := range conds {
				r.want(t, fmt.Sprintf("c%d", i), c, "a guest", a, false)
				r.want(t, fmt.Sprintf("n%d", i), "!("+c+")", "a guest", a, false)
			}
		}
		if p.in == "people" {
			a := p.ask(whole, checkInsideMapText(n), checkInsideMapText(n))
			delete(a.people, "ann")
			check("a document that isn't there", a, -1)
		}
	}
}

// TestCheckInsideMapTextsLikeAtTheTop has size() count special letters as it
// does for a field of the document itself.
func TestCheckInsideMapTextsLikeAtTheTop(t *testing.T) {
	var lines []string
	for n := range 12 {
		lines = append(lines,
			fmt.Sprintf("match /top%d/{id} { allow get: if resource.data.s.size() == %d; }", n, n),
			fmt.Sprintf("match /doc%d/{id} { allow get: if resource.data.m.s.size() == %d; }", n, n),
			fmt.Sprintf("match /claim%d/{id} { allow get: if request.auth.token.m.s.size() == %d; }", n, n),
			fmt.Sprintf("match /got%d/{id} { allow get: if get(%sann).data.m.s.size() == %d; }", n, checkInsideMapPeople, n))
	}
	r := checkInsideMapImportAll(t, lines...)
	for _, s := range []string{"abc", "äöü", "e\u0301", "漢字", "😀", "a😀b", "👨‍👩‍👧", " a ", "\n\t", checkInsideMapText(1 + rand.IntN(9))} {
		doc := map[string]any{"s": s, "m": map[string]any{"s": s}}
		a := checkInsideMapAsk{action: "get", old: doc, claims: doc, people: map[string]map[string]any{"ann": doc}}
		seen := 0
		for n := range 12 {
			top, err := r.decide(t, fmt.Sprintf("top%d", n), a)
			if err != nil {
				t.Fatal(err)
			}
			if top {
				seen++
			}
			for _, coll := range []string{"doc", "claim", "got"} {
				r.want(t, fmt.Sprintf("%s%d", coll, n), fmt.Sprintf("%s: size() == %d", coll, n), fmt.Sprintf("%q", s), a, top)
			}
		}
		if seen != 1 {
			t.Errorf("%q (%d units) has %d sizes at the top", s, len(utf16.Encode([]rune(s))), seen)
		}
	}
}

// TestCheckInsideMapKeys compares the keys of a map in each place, and of a
// whole document that get() reads, with names.
func TestCheckInsideMapKeys(t *testing.T) {
	places := checkInsideMapPlaces()
	places = append(places, checkInsideMapPlace{expr: "get(" + checkInsideMapPeople + "ann).data", in: "people"})
	for _, p := range places {
		n := checkInsideMapNames(4)
		n[2] = []string{"two words", "a.b", "ä漢", "keys", "0", "a-b"}[rand.IntN(6)]
		q := func(names ...string) string { return "['" + strings.Join(names, "', '") + "']" }
		k := p.expr + ".keys()"
		conds := []string{
			k + ".hasOnly(" + q(n[0], n[1], n[2]) + ")",
			k + ".hasOnly(" + q(n[0]) + ")",
			k + ".hasAll(" + q(n[0], n[1]) + ")",
			k + ".hasAll(" + q(n[2]) + ")",
			k + ".hasAny(" + q(n[0], n[2]) + ")",
			k + ".hasAny(" + q(n[1]) + ")",
			"'" + n[0] + "' in " + k,
			"'" + n[2] + "' in " + k,
		}
		all := func(has map[string]any, names ...string) bool {
			return !slices.ContainsFunc(names, func(s string) bool { _, ok := has[s]; return !ok })
		}
		only := func(has map[string]any, names ...string) bool {
			for s := range has {
				if !slices.Contains(names, s) {
					return false
				}
			}
			return true
		}
		answers := func(has map[string]any) []bool {
			return []bool{
				only(has, n[0], n[1], n[2]), only(has, n[0]),
				all(has, n[0], n[1]), all(has, n[2]),
				all(has, n[0]) || all(has, n[2]), all(has, n[1]),
				all(has, n[0]), all(has, n[2]),
			}
		}
		r := checkInsideMapImportAll(t, checkInsideMapMatches(conds, "update")...)
		check := func(about string, a checkInsideMapAsk, has map[string]any) {
			t.Helper()
			checkInsideMapEach(t, r, conds, about, a, func(i int) *bool {
				if has == nil {
					return nil
				}
				return &answers(has)[i]
			})
		}
		whole := func(v any) map[string]any {
			if len(p.path) == 0 {
				m, _ := v.(map[string]any)
				return m
			}
			return checkInsideMapPut(p.path, v)
		}
		maps16 := []checkInsideMapCase{}
		for bits := range 16 {
			var names []string
			for i := range 4 {
				if bits&(1<<i) != 0 {
					names = append(names, n[i])
				}
			}
			maps16 = append(maps16, checkInsideMapCase{"the keys " + q(names...), checkInsideMapMap(names...)})
		}
		maps16 = append(maps16,
			checkInsideMapCase{"a key with null", map[string]any{n[0]: nil}},
			checkInsideMapCase{"names one level down", map[string]any{n[3]: map[string]any{n[0]: "x", n[1]: "x", n[2]: "x"}}},
			checkInsideMapCase{"names as values", map[string]any{n[3]: n[0], "z" + n[3]: []any{n[1], n[2]}}},
			checkInsideMapCase{"a name in capitals", map[string]any{strings.ToUpper(n[0]): "x"}},
			checkInsideMapCase{"longer and shorter names", map[string]any{n[0] + "x": "x", n[1][1:]: "x"}})
		decoy := func() any { return maps16[rand.IntN(16)].v }
		for _, c := range maps16 {
			has := c.v.(map[string]any)
			check(c.about, p.ask(whole, maps.Clone(has), decoy()), has)
		}
		if len(p.path) == 0 {
			a := p.ask(whole, decoy(), decoy())
			delete(a.people, "ann")
			check("a document that isn't there", a, nil)
			continue
		}
		for _, c := range checkInsideMapNoMaps(n[0]) {
			check(c.about, p.ask(whole, c.v, decoy()), nil)
		}
		for _, c := range checkInsideMapBroken(p) {
			a := p.ask(whole, errCheckInsideMapGone, decoy())
			p.set(&a, c.doc)
			check(c.about, a, nil)
		}
		if p.in == "claims" {
			a := p.ask(whole, checkInsideMapMap(n[0]), checkInsideMapMap(n[0]))
			a.guest = true
			for i, c := range conds {
				r.want(t, fmt.Sprintf("c%d", i), c, "a guest", a, false)
				r.want(t, fmt.Sprintf("n%d", i), "!("+c+")", "a guest", a, false)
			}
		}
	}
}

// TestCheckInsideMapFunctions hands maps and what is in them to functions,
// from each place.
func TestCheckInsideMapFunctions(t *testing.T) {
	f := checkInsideMapNames(5)
	fns := []string{
		fmt.Sprintf("function okAddress(a) { return a.keys().hasOnly(['%s', '%s']); }", f[1], f[2]),
		"function short(v, n) { return v.size() <= n; }",
		fmt.Sprintf("function okAll(d) { let a = d.%s; return okAddress(a) && short(a.%s, 4); }", f[0], f[1]),
		fmt.Sprintf("function person() { return get(%sann).data; }", checkInsideMapPeople),
	}
	roots := map[string]string{"resource": "resource.data", "next": "request.resource.data", "claims": "request.auth.token", "people": "person()"}
	lines := fns
	for in, root := range roots {
		lines = append(lines,
			fmt.Sprintf("match /address%s/{id} { allow update: if okAddress(%s.%s); }", in, root, f[0]),
			fmt.Sprintf("match /not%s/{id} { allow update: if !okAddress(%s.%s); }", in, root, f[0]),
			fmt.Sprintf("match /all%s/{id} { allow update: if okAll(%s); }", in, root))
	}
	r := checkInsideMapImportAll(t, lines...)
	good, long, more := map[string]any{f[1]: "abcd"}, map[string]any{f[1]: "abcde", f[2]: nil}, map[string]any{f[1]: "abcd", f[3]: "x"}
	for in := range roots {
		p := checkInsideMapPlace{in: in, path: f[:1]}
		whole := func(v any) map[string]any { return checkInsideMapPut(p.path, v) }
		for _, c := range []struct {
			about        string
			v, decoy     any
			ok, not, all bool
		}{
			{"a short text", good, more, true, false, true},
			{"a list of four", map[string]any{f[1]: checkInsideMapList(4), f[2]: "x"}, more, true, false, true},
			{"a long text", long, good, true, false, false},
			{"a name too many", more, good, false, true, false},
			{"an empty map", map[string]any{}, good, true, false, false},
			{"a list in place of the map", []any{f[1]}, good, false, false, false},
			{"no map", errCheckInsideMapGone, good, false, false, false},
		} {
			a := p.ask(whole, c.v, c.decoy)
			r.want(t, "address"+in, "okAddress of "+roots[in], c.about, a, c.ok)
			r.want(t, "not"+in, "!okAddress of "+roots[in], c.about, a, c.not)
			r.want(t, "all"+in, "okAll of "+roots[in], c.about, a, c.all)
		}
	}
}

// TestCheckInsideMapTogether has rules that ask several things about a field,
// or the same about several fields and documents.
func TestCheckInsideMapTogether(t *testing.T) {
	ann, other := "get("+checkInsideMapPeople+"ann).data", "get("+checkInsideMapPeople+"$(resource.data.who)).data"
	conds := []string{
		"resource.data.m.s is string && resource.data.m.s.size() <= 3",
		"resource.data.m.s.size() < 4 && resource.data.m.s == 'abc'",
		"resource.data.m.tags.size() == 2 && 'x' in resource.data.m.tags",
		"resource.data.m.o.keys().hasAll(['a', 'b']) && resource.data.m.o.a == 'yes' && resource.data.m.o.b.size() == 2",
		"resource.data.m.s.size() == 3 && resource.data.n.s.size() == 1 && resource.data.s.size() == 5",
		"resource.data.m.s.size() == 3 && request.resource.data.m.s.size() == 2 && request.auth.token.m.s.size() == 4",
		ann + ".m.s.size() == 1 && " + other + ".m.s.size() == 6",
		ann + ".tags.size() == 1 && " + other + ".tags.size() == 3",
		"'ann' in " + ann + ".keys() && !('ann' in " + other + ".keys())",
		"request.auth.uid in resource.data.m.o.keys()",
		"!(request.auth.uid in resource.data.m.n.keys())",
		other + ".m.kind == 'k' && " + other + ".m.s.size() == 6",
		"resource.data.m.o.a.size() == 3 && resource.data.m.o.b.size() == 2",
		"resource.data.m.o.size() == 3 && resource.data.m.o.keys().hasAll(['a', 'ann'])",
		"resource.data.m.deep.a.keys().hasOnly(['x']) && resource.data.m.deep.b.keys().hasOnly(['y'])",
	}
	var lines []string
	for i, c := range conds {
		lines = append(lines, fmt.Sprintf("match /c%d/{id} { allow read, update: if %s; }", i, c))
	}
	r := checkInsideMapImportAll(t, lines...)
	doc := func() map[string]any {
		return map[string]any{"who": "ben", "s": "abcde", "n": map[string]any{"s": "z"}, "m": map[string]any{"s": "abc", "tags": []any{"x", "y"},
			"o": map[string]any{"a": "yes", "b": []any{int64(1), "z"}, "ann": nil}, "n": map[string]any{"ben": "ann"},
			"deep": map[string]any{"a": map[string]any{"x": "1"}, "b": map[string]any{"y": "2"}}}}
	}
	ask := func() checkInsideMapAsk {
		return checkInsideMapAsk{action: "update", old: doc(), next: map[string]any{"m": map[string]any{"s": "ab"}},
			claims: map[string]any{"m": map[string]any{"s": "four"}},
			people: map[string]map[string]any{
				"ann": {"ann": true, "m": map[string]any{"s": "1"}, "tags": "t"},
				"ben": {"m": map[string]any{"kind": "k", "s": []any{"1", "2", int64(3), nil, true, "6"}}, "tags": map[string]any{"a": "1", "b": int64(2), "c": nil}},
			}}
	}
	for i, c := range conds {
		r.want(t, fmt.Sprintf("c%d", i), c, "all as it should be", ask(), true)
	}
	in := func(d map[string]any, names ...string) map[string]any {
		for _, name := range names {
			d = d[name].(map[string]any)
		}
		return d
	}
	for _, c := range []struct {
		about string
		wrong []int
		do    func(a *checkInsideMapAsk)
	}{
		{"a longer text", []int{0, 1, 4, 5}, func(a *checkInsideMapAsk) { in(a.old, "m")["s"] = "abcd" }},
		{"another text", []int{1}, func(a *checkInsideMapAsk) { in(a.old, "m")["s"] = "abd" }},
		{"a list for a text", []int{0, 1}, func(a *checkInsideMapAsk) { in(a.old, "m")["s"] = []any{"a", "b", "c"} }},
		{"one tag twice", []int{2}, func(a *checkInsideMapAsk) { in(a.old, "m")["tags"] = []any{"x", "x", "y"} }},
		{"other tags", []int{2}, func(a *checkInsideMapAsk) { in(a.old, "m")["tags"] = []any{"y", "z"} }},
		{"a missing name", []int{3, 12, 13}, func(a *checkInsideMapAsk) { delete(in(a.old, "m", "o"), "b") }},
		{"another value", []int{3, 12}, func(a *checkInsideMapAsk) { in(a.old, "m", "o")["a"] = "no" }},
		{"a longer text in the second map", []int{4}, func(a *checkInsideMapAsk) { in(a.old, "n")["s"] = "zz" }},
		{"a longer text at the top", []int{4}, func(a *checkInsideMapAsk) { a.old["s"] = "abcdef" }},
		{"a longer text to write", []int{5}, func(a *checkInsideMapAsk) { in(a.next, "m")["s"] = "abc" }},
		{"a longer claim", []int{5}, func(a *checkInsideMapAsk) { in(a.claims, "m")["s"] = "fives" }},
		{"the two documents swapped", []int{6, 7, 8, 11}, func(a *checkInsideMapAsk) { a.people["ann"], a.people["ben"] = a.people["ben"], a.people["ann"] }},
		{"one document twice", []int{6, 7, 8, 11}, func(a *checkInsideMapAsk) { a.old["who"] = "ann" }},
		{"no second document", []int{6, 7, 8, 11}, func(a *checkInsideMapAsk) { delete(a.people, "ben") }},
		{"the same names in two maps", []int{14}, func(a *checkInsideMapAsk) { in(a.old, "m", "deep")["b"] = map[string]any{"x": "1"} }},
		{"the caller under the other name", []int{9, 10, 13}, func(a *checkInsideMapAsk) {
			m := in(a.old, "m")
			delete(in(m, "o"), "ann")
			in(m, "n")["ann"] = "ben"
		}},
	} {
		a := ask()
		c.do(&a)
		for i, cond := range conds {
			r.want(t, fmt.Sprintf("c%d", i), cond, c.about, a, !slices.Contains(c.wrong, i))
		}
	}
	// A rule for read is asked for a get, too.
	a := ask()
	a.action, a.next = "get", nil
	for i, c := range conds {
		r.want(t, fmt.Sprintf("c%d", i), c, "a get", a, i != 5)
	}
}

// TestCheckInsideMapStays has what a map's diff() was, and the document's own
// keys() and size(), stay as they were beside the new uses.
func TestCheckInsideMapStays(t *testing.T) {
	name := checkInsideMapName()
	r := checkInsideMapImport(t,
		"match /inner/{id} { allow update: if request.resource.data."+name+".keys().hasOnly(['a']); }",
		"match /diff/{id} { allow update: if request.resource.data."+name+".diff(resource.data."+name+").affectedKeys().hasOnly(['a']); }",
		"match /fields/{id} { allow update: if request.resource.data.keys().hasOnly(['"+name+"', 'b']) && request.resource.data.size() == 1; }",
		"match /whole/{id} { allow update: if request.resource.data.diff(resource.data).affectedKeys().hasOnly(['b']); }",
		"match /list/{id} { allow update: if resource.data."+name+".size() == 2 && resource.data."+name+".toSet().size() == 1; }")
	rep := r.res.Report
	if rep.Allows != 5 || rep.Translated != 4 || rep.Dropped != 1 || len(rep.Issues) != 1 || rep.Issues[0].Line != 5 || !strings.Contains(rep.Issues[0].Msg, "diff()") {
		t.Fatalf("only the diff() of a map in line 5 should be reported as dropped:\n%s", rep.Markdown())
	}
	twice := map[string]any{name: []any{"x", "x"}}
	for _, c := range []struct {
		coll      string
		old, next map[string]any
		want      bool
	}{
		{"inner", map[string]any{}, map[string]any{name: map[string]any{"a": "x"}}, true},
		{"inner", map[string]any{}, map[string]any{name: map[string]any{"b": "x"}}, false},
		{"diff", map[string]any{name: map[string]any{"a": "x"}}, map[string]any{name: map[string]any{"a": "y"}}, false},
		{"diff", map[string]any{name: map[string]any{"a": "x"}}, map[string]any{name: map[string]any{"a": "x"}}, false},
		{"fields", map[string]any{}, map[string]any{name: map[string]any{"c": "x", "d": "y"}}, true},
		{"fields", map[string]any{}, map[string]any{"c": "x"}, false},
		{"fields", map[string]any{}, map[string]any{name: "x", "b": "y"}, false},
		{"whole", map[string]any{name: map[string]any{"b": "x"}}, map[string]any{name: map[string]any{"b": "y"}}, false},
		{"whole", map[string]any{name: "x"}, map[string]any{name: "x", "b": "y"}, true},
		{"list", twice, twice, true},
		{"list", map[string]any{name: []any{"x", "y"}}, twice, false},
	} {
		r.want(t, c.coll, "the rule for "+c.coll, fmt.Sprint(c.old, " and then ", c.next), checkInsideMapAsk{action: "update", old: c.old, next: c.next}, c.want)
	}
}

// checkInsideMapCovers tells whether f, by itself, lets doc through.
func checkInsideMapCovers(t *testing.T, f *rules.Filter, doc map[string]any) bool {
	t.Helper()
	each := func(fs []rules.Filter, want bool) bool {
		return slices.ContainsFunc(fs, func(f rules.Filter) bool { return checkInsideMapCovers(t, &f, doc) == want })
	}
	var v any = doc
	for name := range strings.SplitSeq(f.Field, ".") {
		m, _ := v.(map[string]any)
		v = m[name]
	}
	switch {
	case f.Const != nil:
		return *f.Const
	case len(f.And) > 0:
		return !each(f.And, false)
	case len(f.Or) > 0:
		return each(f.Or, true)
	case f.Not != nil:
		return !checkInsideMapCovers(t, f.Not, doc)
	case f.Op == "has":
		return v != nil
	case f.Op == "==":
		return v != nil && v == f.Value
	case f.Op == "!=":
		return v != nil && v != f.Value
	}
	t.Fatalf("a filter that this test doesn't know: %+v", f)
	return false
}

// TestCheckInsideMapList has a query let through no more than the rule allows,
// before anybody asks the rule again for each document: a count can't do that.
func TestCheckInsideMapList(t *testing.T) {
	conds := []string{
		"resource.data.m.s.size() <= 3",
		"!(resource.data.m.s.size() > 3)",
		"resource.data.m.s.size() != 4",
		"resource.data.m.keys().hasOnly(['s', 't'])",
		"!('x' in resource.data.m.keys())",
		"resource.data.open == true || resource.data.m.s.size() <= 3",
		"resource.data.open == true && resource.data.m.keys().hasOnly(['s', 't'])",
	}
	lines := []string{"match /get/{id} { allow get: if resource.data.m.s.size() == 3; }"}
	for i, c := range conds {
		lines = append(lines, fmt.Sprintf("match /c%d/{id} { allow read: if %s; }", i, c))
	}
	r := checkInsideMapImport(t, lines...)
	r.want(t, "get", "resource.data.m.s.size() == 3", "a text of 3", checkInsideMapAsk{action: "get", old: map[string]any{"m": map[string]any{"s": "abc"}}}, true)
	// Each document is one that none of the rules lets anybody read.
	docs := []map[string]any{
		{"open": false, "m": map[string]any{"s": "abcd", "x": "y"}},
		{"open": false, "m": map[string]any{"s": []any{"a", "b", "c", "d"}, "x": nil}},
		{"open": false, "m": "s"},
		{"open": false, "m": []any{"s"}},
		{"open": false},
		{},
	}
	for i, c := range conds {
		typ, rctx, err := r.m.ListAs(fmt.Sprintf("c%d", i), Op{UID: "ann"})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := r.eng.Plan(t.Context(), rules.PlanRequest{Subject: user("ann", map[string]any{}), Action: "list", ResourceType: typ, Context: rctx})
		if err != nil {
			t.Fatalf("a list under %s: %v", c, err)
		}
		if plan.Outcome == rules.PlanAllowAll {
			t.Errorf("a list under %s shows every document", c)
		}
		for _, doc := range docs {
			for _, p := range plan.Permits {
				if plan.Outcome == rules.PlanConditional && p.Filter != nil && checkInsideMapCovers(t, p.Filter, doc) {
					t.Errorf("a list under %s shows %v", c, doc)
				}
			}
			r.want(t, fmt.Sprintf("c%d", i), c, fmt.Sprint("a list and ", doc), checkInsideMapAsk{action: "list", old: doc}, false)
		}
	}
}
