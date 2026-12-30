package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"

	cedar "github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// groupedCase is what somebody gets of a group: with no documents in want, a
// refusal of a query and of a count.
type groupedCase struct {
	what, group string
	claims      map[string]any
	want        []string
}

// groupedCheck asks for each case as the person and as an agent for them, with
// rules that can be turned into a filter beforehand, and then with ones that can
// only say yes or no to one document.
func groupedCheck(t *testing.T, docs []whereverQueryDoc, lines []string, cases []groupedCase) {
	t.Helper()
	f, engine := narrowFixture(t, docs, nil, true, lines...)
	for _, c := range cases {
		narrowWant(t, f, c.what, &Claims{Sub: c.claims["sub"].(string), Custom: groupedCustom(c.claims)}, c.group, c.want)
	}
	f.api.Rules = narrowNoPlans{engine}
	for _, c := range cases {
		who := &Claims{Sub: c.claims["sub"].(string), Custom: groupedCustom(c.claims)}
		ask := func(limit int) (int, []string) {
			st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": c.group, "limit": limit})
			return st, whereverPaths(out)
		}
		// Without a filter a query that finds something of somebody else's fails.
		all := groupedOf(docs, c.group)
		status, want := http.StatusForbidden, []string{}
		if len(c.want) == len(all) {
			status, want = http.StatusOK, slices.Sorted(slices.Values(all))
		}
		if st, got := ask(50); st != status || !slices.Equal(got, want) {
			t.Errorf("%s, %s in group %s without a filter: HTTP %d with %v, want HTTP %d with %v", c.what, who.Sub, c.group, st, got, status, want)
		}
	}
}

func groupedCustom(claims map[string]any) map[string]any {
	out := maps.Clone(claims)
	delete(out, "sub")
	return out
}

// groupedOf is the paths of the documents in a group.
func groupedOf(docs []whereverQueryDoc, group string, having ...any) []string {
	var paths []string
	for _, d := range docs {
		parts := strings.Split(d.Path, "/")
		if parts[len(parts)-2] == group && (len(having) == 0 || slices.Contains(having[1:], d.Data[having[0].(string)])) {
			paths = append(paths, d.Path)
		}
	}
	return paths
}

// groupedTeams puts documents of each team in each group, at the top and deeper.
func groupedTeams(teams []string, groups ...string) []whereverQueryDoc {
	var docs []whereverQueryDoc
	for _, g := range groups {
		for i := range 2 * len(teams) {
			docs = append(docs, whereverQueryDoc{
				Path: fmt.Sprintf("%s%s/d%d", []string{"", "sites/s1/", "sites/s2/", "a/b/c/d/"}[i%4], g, i),
				Data: map[string]any{"team": teams[i%len(teams)], "level": i}, Seq: uint64(len(docs) + 1),
			})
		}
	}
	return docs
}

// Rules that look another document up go for a group as they go for the one
// collection that has all of its documents: what can be a filter is one, and
// what can't fails or leaves its documents out.
func TestWhereverQueryLooksUpAhead(t *testing.T) {
	ann, ben, cyd := groupedName("ann"), groupedName("ben"), groupedName("cyd")
	role, red := groupedName("reader"), groupedName("red")
	staff := narrowStaff{ann: {"role": role, "team": red}, ben: {"role": "guest", "team": "blue"}, "d3": {"role": "guest"}}
	me := "get(/databases/$(database)/documents/staff/$(request.auth.uid)).data"
	there := "exists(/databases/$(database)/documents/staff/$(request.auth.uid))"
	const own = "resource.data.owner == request.auth.uid"
	rules := []struct {
		text string
		may  func(who string, doc map[string]any) bool
		all  bool // nothing but a filter for everything can come of it
	}{
		{me + ".role == '" + role + "'", func(who string, _ map[string]any) bool { return who == ann }, false},
		{"resource.data.team == " + me + ".team", func(who string, doc map[string]any) bool { return doc["team"] == staff[who]["team"] }, false},
		{there, func(who string, _ map[string]any) bool { return who != cyd }, false},
		{own + " || " + me + ".role == '" + role + "'", func(who string, doc map[string]any) bool { return who == ann || doc["owner"] == who }, false},
		{there + " || " + own, func(who string, doc map[string]any) bool { return who != cyd || doc["owner"] == who }, false},
		{me + ".get('banned', 'no') == 'no'", func(string, map[string]any) bool { return true }, true},
		{own + " && " + me + ".get('banned', 'no') == 'no'", func(who string, doc map[string]any) bool { return doc["owner"] == who }, false},
		{"!" + there, func(who string, _ map[string]any) bool { return who == cyd }, false},
		{"!exists(/databases/$(database)/documents/staff/$(id))", func(_ string, doc map[string]any) bool { return doc["name"] != "d3" }, false},
		{"!exists(/databases/$(database)/documents/staff/$(resource.data.owner))", func(_ string, doc map[string]any) bool { return doc["owner"] == cyd }, false},
		{"!" + there + " || " + own, func(who string, doc map[string]any) bool { return who == cyd || doc["owner"] == who }, false},
	}
	groups := make([]string, len(rules))
	lines := []string{"match /staff/{id} { allow get: if request.auth.uid == id; }"}
	var docs []whereverQueryDoc
	for i, r := range rules {
		groups[i] = groupedName("group")
		lines = append(lines, "match /{path=**}/"+groups[i]+"/{id} { allow list: if "+r.text+"; }")
		for n, owner := range []string{ann, ben, cyd, ann, ben, cyd, cyd} {
			docs = append(docs, whereverQueryDoc{Path: fmt.Sprintf("%s/d%d", groups[i], n), Data: map[string]any{"name": fmt.Sprintf("d%d", n), "owner": owner, "team": []string{red, "blue"}[n%2]}, Seq: uint64(len(docs) + 1)})
		}
	}
	f, _ := narrowFixture(t, docs, staff, true, lines...)
	for i, r := range rules {
		for _, uid := range []string{ann, ben, cyd} {
			for _, who := range []*Claims{{Sub: uid}, {Sub: "helper", Kind: "agent", ActOnBehalf: uid}} {
				ask := func(scope string) (int, []string, int, any) {
					st, out := f.post(who, "/v1/query", map[string]any{scope: groups[i], "limit": 50})
					ast, aout := f.post(who, "/v1/aggregate", map[string]any{scope: groups[i], "aggregations": []map[string]any{{"alias": "n", "op": "count"}}})
					res, _ := aout["result"].(map[string]any)
					return st, whereverPaths(out), ast, res["n"]
				}
				st, got, ast, n := ask("collectionGroup")
				if wst, want, wast, wn := ask("collection"); st != wst || !slices.Equal(got, want) || ast != wast || n != wn {
					t.Errorf("if %s, %s for %s: the group has HTTP %d with %v and a count HTTP %d with %v, want as in the collection HTTP %d with %v and HTTP %d with %v", r.text, who.Sub, uid, st, got, ast, n, wst, want, wast, wn)
				}
				may := 0
				for _, d := range docs {
					if groupedOf([]whereverQueryDoc{d}, groups[i]) == nil {
						continue
					}
					ok := r.may(uid, d.Data)
					if ok {
						may++
					}
					if !ok && slices.Contains(got, d.Path) {
						t.Errorf("if %s, %s for %s: the group shows %s", r.text, who.Sub, uid, d.Path)
					}
				}
				// Whether a default counts where there is no document at all, is as in the collection.
				if r.all && uid != cyd && (st != http.StatusOK || len(got) != may || n != float64(may)) {
					t.Errorf("if %s, %s for %s: HTTP %d with %v and a count of %v, want all %d documents", r.text, who.Sub, uid, st, got, n, may)
				}
			}
		}
	}
}

// Rules with a text or a number that is worked out of the caller's claims.
func TestWhereverQueryWorksOut(t *testing.T) {
	trimmed, listed, joined, cut, halves := groupedName("trimmed"), groupedName("listed"), groupedName("joined"), groupedName("cut"), groupedName("halves")
	red, blue := groupedName("red"), groupedName("blue")
	docs := groupedTeams([]string{red, blue, "green"}, trimmed, listed, joined, cut, halves)
	claims := func(name string, v any) map[string]any { return map[string]any{"sub": groupedName("ann"), name: v} }
	groupedCheck(t, docs, []string{
		"match /{path=**}/" + trimmed + "/{id} { allow list: if resource.data.team == request.auth.token.team.trim(); }",
		"match /{path=**}/" + listed + "/{id} { allow list: if '" + red + "' in request.auth.token.teams; }",
		"match /{path=**}/" + joined + "/{id} { allow list: if resource.data.team == request.auth.token.first + request.auth.token.first; }",
		"match /{path=**}/" + cut + "/{id} { allow list: if request.auth.token.code[0:3] == 'abc'; }",
		"match /{path=**}/" + halves + "/{id} { allow list: if request.auth.token.share * 2 > 1.5; }",
	}, []groupedCase{
		{"a trimmed claim", trimmed, claims("team", "  "+blue+" "), groupedOf(docs, trimmed, "team", blue)},
		{"no claim to trim", trimmed, claims("other", red), nil},
		{"a list of teams", listed, claims("teams", []any{"green", red}), groupedOf(docs, listed)},
		{"a list without the team", listed, claims("teams", []any{blue, "xgreen"}), nil},
		{"an empty list", listed, claims("teams", []any{}), nil},
		{"the beginning of a claim", cut, claims("code", "abcd"), groupedOf(docs, cut)},
		{"another beginning", cut, claims("code", "xabc"), nil},
		{"a number with a fraction", halves, claims("share", 0.8), groupedOf(docs, halves)},
		{"one that is too small", halves, claims("share", 0.7), nil},
	})
}

// In a match for the documents of every collection, the collection's name is
// the group's, whatever the rules call it.
func TestWhereverQueryCollectionsName(t *testing.T) {
	one, two, three, four := groupedName("one"), groupedName("two"), groupedName("three"), groupedName("four")
	red := groupedName("red")
	docs := groupedTeams([]string{red, "green"}, one, two, three, four)
	docs = append(docs, whereverQueryDoc{Path: one + "/x/" + three + "/d9", Data: map[string]any{"team": "green", "level": 1}, Seq: uint64(len(docs) + 1)})
	ann, ben, cyd := map[string]any{"sub": "ann"}, map[string]any{"sub": "ben"}, map[string]any{"sub": "cyd", "area": four}
	groupedCheck(t, docs, []string{
		"match /{path=**}/{coll}/{id} {",
		"  allow list: if request.auth.uid == 'ann' && coll == '" + one + "';",
		"  allow list: if request.auth.uid == 'ann' && coll == '" + two + "' && resource.data.team == '" + red + "';",
		"}",
		"match /{rest=**}/{kind}/{doc} {",
		"  allow list: if request.auth.uid == 'ben' && kind in ['" + two + "', '" + three + "'];",
		"  allow list: if kind == request.auth.token.area;",
		"}",
		"match /sites/{coll}/{kind}/{id} { allow list: if true; }",
	}, []groupedCase{
		{"the group that is named", one, ann, groupedOf(docs, one)},
		{"the name and a condition", two, ann, groupedOf(docs, two, "team", red)},
		{"a group that isn't named", three, ann, nil},
		{"one below the group that is named", four, ann, nil},
		{"a group that isn't on the list", one, ben, nil},
		{"the first of a list", two, ben, groupedOf(docs, two)},
		{"the second of a list", three, ben, groupedOf(docs, three)},
		{"the group of a claim", four, cyd, groupedOf(docs, four)},
		{"not the group of the claim", one, cyd, nil},
	})
}

// A match for one document of the collection, wherever that is, doesn't show the
// document to somebody whom the match for the group doesn't let list it.
func TestWhereverQueryOneDocument(t *testing.T) {
	group, alone := groupedName("group"), groupedName("alone")
	var docs []whereverQueryDoc
	for _, g := range []string{group, alone} {
		for _, at := range []string{"", "sites/s1/", "a/b/c/d/"} {
			docs = append(docs, whereverQueryDoc{Path: at + g + "/one", Data: map[string]any{"team": "red"}, Seq: uint64(len(docs) + 1)})
		}
	}
	groupedCheck(t, docs, []string{
		"match /{path=**}/" + group + "/{id} { allow list: if request.auth.uid == 'ann'; }",
		"match /{path=**}/" + group + "/one { allow read: if true; }",
		"match /{path=**}/" + alone + "/one { allow read: if true; }",
	}, []groupedCase{
		{"one whom the group is open to", group, map[string]any{"sub": "ann"}, groupedOf(docs, group)},
		{"somebody else", group, map[string]any{"sub": "ben"}, nil},
		{"a match for one document only", alone, map[string]any{"sub": "ann"}, nil},
	})
}

// A group that no leading wildcard covers is refused also when the query finds
// nothing in it, whether or not the rules can be turned into a filter. Where one
// covers it, there is simply nothing.
func TestWhereverQueryFindsNothing(t *testing.T) {
	open, fixed, empty := groupedName("open"), groupedName("fixed"), groupedName("empty")
	docs := groupedTeams([]string{"red"}, open, fixed)
	f, engine := narrowFixture(t, docs, nil, true,
		"match /{path=**}/"+open+"/{id} { allow list: if resource.data.team == 'red' && request.auth.uid == 'ann'; }",
		"match /sites/{s}/"+fixed+"/{id} { allow read: if true; }",
		"match /"+empty+"/{id} { allow read: if true; }",
		"match /{path=**}/{s}/"+empty+"/{id} { allow read: if true; }",
	)
	planned := f.api.Rules
	for _, c := range []struct {
		group  string
		status int
	}{{open, http.StatusOK}, {fixed, http.StatusForbidden}, {empty, http.StatusForbidden}, {groupedName("nowhere"), http.StatusForbidden}} {
		for _, who := range []*Claims{{Sub: "ann"}, {Sub: "helper", Kind: "agent", ActOnBehalf: "ann"}, {Sub: "worker", Kind: "workload"}} {
			for name, az := range map[string]Authorizer{"with a filter": planned, "without one": narrowNoPlans{engine}} {
				f.api.Rules = az
				st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": c.group, "limit": 5,
					"where": []map[string]any{{"field": "team", "op": "==", "value": "none"}}})
				if st != c.status || len(whereverPaths(out)) > 0 {
					t.Errorf("%s asks for nothing in %s, %s: HTTP %d %v, want HTTP %d", who.Sub, c.group, name, st, out, c.status)
				}
			}
		}
	}
}

// groupedNear is whether two averages, or their absence, are the same.
func groupedNear(got, want any) bool {
	g, ok := got.(float64)
	w, there := want.(float64)
	if !ok || !there {
		return got == nil && want == nil
	}
	return math.Abs(g-w) < 1e-9
}

// The filters of a query, of any kind and of two at once, hold for a group as
// for one collection, and so for all that is worked out of it: a page, an order,
// a count, a sum and an average, each of what the caller may list alone.
func TestWhereverQueryKeepsItsFilters(t *testing.T) {
	group, ann, ben := groupedName("sales"), groupedName("ann"), groupedName("ben")
	docs := groupedPlaces(group, ann, ben)
	for i := range docs {
		docs[i].Data["level"] = rand.IntN(6)
		docs[i].Data["kind"] = []string{"ash", "elm", "fir", "oak"}[rand.IntN(4)]
	}
	f := newGroupedFixture(t, docs,
		"match /{path=**}/"+group+"/{id} { allow list: if request.auth != null && (resource.data.owner == request.auth.uid || resource.data.public == true); }")
	type filter struct {
		where map[string]any
		pass  func(d map[string]any) bool
	}
	level := func(op string, n int, pass func(level int) bool) filter {
		return filter{map[string]any{"field": "level", "op": op, "value": n}, func(d map[string]any) bool { return pass(d["level"].(int)) }}
	}
	n := rand.IntN(4) + 1
	filters := []filter{
		level("==", n, func(l int) bool { return l == n }),
		level("!=", n, func(l int) bool { return l != n }),
		level("<", n, func(l int) bool { return l < n }),
		level("<=", n, func(l int) bool { return l <= n }),
		level(">", n, func(l int) bool { return l > n }),
		level(">=", n, func(l int) bool { return l >= n }),
		{map[string]any{"field": "kind", "op": "in", "value": []string{"elm", "oak"}}, func(d map[string]any) bool { return d["kind"] == "elm" || d["kind"] == "oak" }},
		{map[string]any{"field": "kind", "op": ">", "value": "elm"}, func(d map[string]any) bool { return d["kind"].(string) > "elm" }},
		{map[string]any{"field": "public", "op": "==", "value": true}, func(d map[string]any) bool { return d["public"] == true }},
		{map[string]any{"field": "owner", "op": "==", "value": ben}, func(d map[string]any) bool { return d["owner"] == ben }},
	}
	for i, one := range filters {
		// One filter by itself, and with one more.
		for _, asked := range [][]filter{{one}, {one, filters[(i+1+rand.IntN(len(filters)-1))%len(filters)]}} {
			where := make([]map[string]any, len(asked))
			for k := range asked {
				where[k] = asked[k].where
			}
			for _, who := range []struct {
				claims *Claims
				uid    string
			}{{&Claims{Sub: ann}, ann}, {&Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ben}, ben}, {&Claims{Sub: "worker", Kind: "workload"}, ""}} {
				var found []whereverQueryDoc
				for _, d := range groupedModel(docs, false, func(owner string, public bool) bool { return who.uid == "" || owner == who.uid || public }) {
					if !slices.ContainsFunc(asked, func(f filter) bool { return !f.pass(d.Data) }) {
						found = append(found, d)
					}
				}
				for _, limit := range []int{0, 2} {
					first := found
					if limit > 0 {
						first = found[:min(limit, len(found))]
					}
					body := func(more map[string]any) map[string]any {
						b := map[string]any{"collectionGroup": group, "where": where, "orderBy": []map[string]any{{"field": "score"}}}
						if limit > 0 {
							b["limit"] = limit
						}
						maps.Copy(b, more)
						return b
					}
					st, out := f.post(who.claims, "/v1/query", body(nil))
					if got, want := groupedInOrder(out), groupedModelPaths(first); st != http.StatusOK || !slices.Equal(got, want) {
						t.Errorf("%s where %v, limit %d: HTTP %d with %v, want %v", who.claims.Sub, where, limit, st, got, want)
					}
					total := 0
					var mean any
					for _, d := range first {
						total += d.Data["score"].(int)
					}
					if len(first) > 0 {
						mean = float64(total) / float64(len(first))
					}
					asks := []map[string]any{{}}
					if limit == 0 {
						asks = append(asks, map[string]any{"orderBy": []map[string]any{}})
					}
					for _, more := range asks {
						more["aggregations"] = []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}, {"alias": "mean", "op": "avg", "field": "score"}}
						st, out := f.post(who.claims, "/v1/aggregate", body(more))
						res, _ := out["result"].(map[string]any)
						if st != http.StatusOK || res["n"] != float64(len(first)) || res["total"] != float64(total) || !groupedNear(res["mean"], mean) {
							t.Errorf("%s where %v, limit %d, %v: HTTP %d %v, want n=%d total=%d mean=%v", who.claims.Sub, where, limit, more["orderBy"], st, out, len(first), total, mean)
						}
					}
				}
			}
		}
	}
}

// Two opening matches that reuse the same wildcard name for different parts of
// the path do not let one binding overwrite the other, and a recursive wildcard
// name in one opening match does not shadow or clear a collection wildcard of
// the same name in another opening match.
func TestWhereverQueryWildcardClashes(t *testing.T) {
	ann, ben, cyd := groupedName("ann"), groupedName("ben"), groupedName("cyd")

	// Part A: one match binds {x} as the document id, another binds {x} as the
	// collection name. None of the document ids equals the collection name, so
	// ben must be refused in either rule order (query, count, and unplanned).
	for _, tc := range []struct {
		name  string
		first bool
	}{
		{"doc-id-match-first", true},
		{"collection-match-first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := groupedName("clash")
			var docs []whereverQueryDoc
			var annPaths []string
			for i, at := range []string{"", "sites/s1/", "sites/s2/", "a/b/c/d/"} {
				owner := ben
				if i%2 == 0 {
					owner = ann
				}
				p := fmt.Sprintf("%s%s/d%d", at, g, i)
				docs = append(docs, whereverQueryDoc{
					Path: p,
					Data: map[string]any{"owner": owner, "score": (i + 1) * 10},
					Seq:  uint64(i + 1),
				})
				if owner == ann {
					annPaths = append(annPaths, p)
				}
			}
			docMatch := "match /{q=**}/" + g + "/{x} { allow list: if x == '" + g + "'; }"
			collMatch := "match /{p=**}/{x}/{id} { allow list: if request.auth.uid == '" + ann + "' && resource.data.owner == '" + ann + "'; }"
			lines := []string{docMatch, collMatch}
			if !tc.first {
				lines = []string{collMatch, docMatch}
			}
			f, engine := narrowFixture(t, docs, nil, true, lines...)
			narrowWant(t, f, tc.name+" ann", &Claims{Sub: ann}, g, annPaths)
			narrowWant(t, f, tc.name+" ben", &Claims{Sub: ben}, g, nil)
			narrowWant(t, f, tc.name+" agent for ben", &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ben}, g, nil)

			f.api.Rules = narrowNoPlans{engine}
			if st, out := f.post(&Claims{Sub: ben}, "/v1/query", map[string]any{"collectionGroup": g, "limit": 50}); st != http.StatusForbidden || len(whereverPaths(out)) != 0 {
				t.Errorf("%s unplanned ben: HTTP %d %v, want 403", tc.name, st, out)
			}
			if st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{
				"collectionGroup": g, "limit": 50,
				"where": []map[string]any{{"field": "owner", "op": "==", "value": ann}},
			}); st != http.StatusOK || !slices.Equal(whereverPaths(out), slices.Sorted(slices.Values(annPaths))) {
				t.Errorf("%s unplanned ann: HTTP %d %v, want %v", tc.name, st, out, annPaths)
			}
		})
	}

	// Part B: one opening match names its leading recursive wildcard {x=**} and
	// another names the collection wildcard {x}. The recursive wildcard must not
	// overwrite or clash with {x} == '<group>'.
	for _, tc := range []struct {
		name  string
		first bool
	}{
		{"recursive-name-first", true},
		{"collection-name-first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := groupedName("prefix")
			docs := []whereverQueryDoc{
				{Path: g + "/d0", Data: map[string]any{"owner": ann, "public": false, "score": 10}, Seq: 1},
				{Path: "sites/s1/" + g + "/d1", Data: map[string]any{"owner": ben, "public": true, "score": 20}, Seq: 2},
				{Path: "sites/s2/" + g + "/d2", Data: map[string]any{"owner": ben, "public": false, "score": 30}, Seq: 3},
				{Path: "a/b/c/d/" + g + "/d3", Data: map[string]any{"owner": ann, "public": true, "score": 40}, Seq: 4},
			}
			pubPaths := []string{"sites/s1/" + g + "/d1", "a/b/c/d/" + g + "/d3"}
			annPaths := []string{g + "/d0", "sites/s1/" + g + "/d1", "a/b/c/d/" + g + "/d3"}
			recMatch := "match /{x=**}/" + g + "/{id} { allow list: if request.auth.uid == '" + ann + "' && resource.data.owner == '" + ann + "'; }"
			collMatch := "match /{p=**}/{x}/{id} { allow list: if x == '" + g + "' && resource.data.public == true; }"
			lines := []string{recMatch, collMatch}
			if !tc.first {
				lines = []string{collMatch, recMatch}
			}
			f, engine := narrowFixture(t, docs, nil, true, lines...)
			narrowWant(t, f, tc.name+" ben", &Claims{Sub: ben}, g, pubPaths)
			narrowWant(t, f, tc.name+" cyd", &Claims{Sub: cyd}, g, pubPaths)
			narrowWant(t, f, tc.name+" ann", &Claims{Sub: ann}, g, annPaths)

			f.api.Rules = narrowNoPlans{engine}
			if st, out := f.post(&Claims{Sub: cyd}, "/v1/query", map[string]any{
				"collectionGroup": g, "limit": 50,
				"where": []map[string]any{{"field": "public", "op": "==", "value": true}},
			}); st != http.StatusOK || !slices.Equal(whereverPaths(out), slices.Sorted(slices.Values(pubPaths))) {
				t.Errorf("%s unplanned cyd public: HTTP %d %v, want %v", tc.name, st, out, pubPaths)
			}
		})
	}
}

// A collection whose id contains a dot works as a collection group when a
// leading-wildcard match covers it (by literal, collection wildcard, or
// catch-all), and stays refused when only a fixed-location match covers it.
func TestWhereverQueryDottedGroup(t *testing.T) {
	litGroup := groupedName("v1") + "." + groupedName("notes")
	wildGroup := groupedName("app") + "." + groupedName("logs")
	catchGroup := groupedName("v2") + "." + groupedName("items")
	fixedGroup := groupedName("v1") + "." + groupedName("private")
	ann, ben := groupedName("ann"), groupedName("ben")

	makeDocs := func(groups ...string) []whereverQueryDoc {
		var docs []whereverQueryDoc
		for _, g := range groups {
			for i, at := range []string{"", "sites/s1/", "sites/s2/", "a/b/c/d/"} {
				owner := ann
				if i%2 == 1 {
					owner = ben
				}
				docs = append(docs, whereverQueryDoc{
					Path: fmt.Sprintf("%s%s/d%d", at, g, i),
					Data: map[string]any{"owner": owner, "score": (i + 1) * 5},
					Seq:  uint64(len(docs) + 1),
				})
			}
		}
		return docs
	}

	docs := makeDocs(litGroup, fixedGroup)
	f, engine := narrowFixture(t, docs, nil, true,
		"match /{path=**}/"+litGroup+"/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
		"match /sites/{s}/"+fixedGroup+"/{id} { allow read: if true; }",
	)
	narrowWant(t, f, "dotted "+litGroup+" ann", &Claims{Sub: ann}, litGroup, groupedOf(docs, litGroup, "owner", ann))
	narrowWant(t, f, "dotted "+litGroup+" agent for ann", &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ann}, litGroup, groupedOf(docs, litGroup, "owner", ann))
	narrowWant(t, f, "dotted "+litGroup+" ben", &Claims{Sub: ben}, litGroup, groupedOf(docs, litGroup, "owner", ben))
	narrowWant(t, f, "dotted "+litGroup+" workload", &Claims{Sub: "worker", Kind: "workload"}, litGroup, groupedOf(docs, litGroup))
	narrowWant(t, f, "fixed dotted ann", &Claims{Sub: ann}, fixedGroup, nil)
	narrowWant(t, f, "fixed dotted workload", &Claims{Sub: "worker", Kind: "workload"}, fixedGroup, nil)

	f.api.Rules = narrowNoPlans{engine}
	wantAnn := slices.Sorted(slices.Values(groupedOf(docs, litGroup, "owner", ann)))
	if st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{
		"collectionGroup": litGroup, "limit": 50,
		"where": []map[string]any{{"field": "owner", "op": "==", "value": ann}},
	}); st != http.StatusOK || !slices.Equal(whereverPaths(out), wantAnn) {
		t.Errorf("unplanned dotted %s ann: HTTP %d %v, want %v", litGroup, st, out, wantAnn)
	}

	wildDocs := makeDocs(wildGroup)
	wf, _ := narrowFixture(t, wildDocs, nil, true,
		"match /{path=**}/{coll}/{id} { allow list: if coll == '"+wildGroup+"' && request.auth != null && resource.data.owner == request.auth.uid; }",
	)
	narrowWant(t, wf, "wildcard dotted ann", &Claims{Sub: ann}, wildGroup, groupedOf(wildDocs, wildGroup, "owner", ann))
	narrowWant(t, wf, "wildcard dotted ben", &Claims{Sub: ben}, wildGroup, groupedOf(wildDocs, wildGroup, "owner", ben))
	narrowWant(t, wf, "wildcard dotted workload", &Claims{Sub: "worker", Kind: "workload"}, wildGroup, groupedOf(wildDocs, wildGroup))

	catchDocs := makeDocs(catchGroup)
	cf, _ := narrowFixture(t, catchDocs, nil, true,
		"match /{document=**} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
	)
	narrowWant(t, cf, "catch-all dotted ann", &Claims{Sub: ann}, catchGroup, groupedOf(catchDocs, catchGroup, "owner", ann))
	narrowWant(t, cf, "catch-all dotted ben", &Claims{Sub: ben}, catchGroup, groupedOf(catchDocs, catchGroup, "owner", ben))
}

// narrowToggleStaff wraps narrowStaff so a test can simulate a store outage on
// demand.
type narrowToggleStaff struct {
	staff narrowStaff
	err   error
}

func (s *narrowToggleStaff) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.staff.Load(ctx, uid)
}

// When reading a document that a collection-group rule looks up fails with a
// store error, the query or count must fail rather than treat the document as
// missing.
func TestWhereverQueryFailedLookup(t *testing.T) {
	gExists, gTrim, gCount := groupedName("ex"), groupedName("tr"), groupedName("ct")
	ann, cyd := groupedName("ann"), groupedName("cyd")
	staff := narrowStaff{
		ann: {"role": "guest", "name": " blocked ", "tags": []any{"a", "b"}},
	}
	var docs []whereverQueryDoc
	for _, g := range []string{gExists, gTrim, gCount} {
		for i, at := range []string{"", "sites/s1/", "a/b/c/d/"} {
			owner := ann
			if i == 1 {
				owner = cyd
			}
			docs = append(docs, whereverQueryDoc{
				Path: fmt.Sprintf("%s%s/d%d", at, g, i),
				Data: map[string]any{"owner": owner, "score": i + 1},
				Seq:  uint64(len(docs) + 1),
			})
		}
	}
	const me = "/databases/$(database)/documents/staff/$(request.auth.uid)"
	f, engine := narrowFixture(t, docs, staff, true,
		"match /staff/{id} { allow get: if request.auth.uid == id; }",
		"match /{path=**}/"+gExists+"/{id} { allow list: if !exists("+me+"); }",
		"match /{path=**}/"+gTrim+"/{id} { allow list: if get("+me+").data.name.trim() == 'ok' || resource.data.owner == request.auth.uid; }",
		"match /{path=**}/"+gCount+"/{id} { allow list: if get("+me+").data.name.matches('^ok$') || resource.data.owner == request.auth.uid; }",
	)
	loader := &narrowToggleStaff{staff: staff}
	engine.Loader = loader
	planned := f.api.Rules

	// While the store is healthy, cyd is absent from staff and ann is present.
	narrowWant(t, f, "up exists cyd", &Claims{Sub: cyd}, gExists, groupedOf(docs, gExists))
	narrowWant(t, f, "up exists ann", &Claims{Sub: ann}, gExists, nil)
	narrowWant(t, f, "up trim ann", &Claims{Sub: ann}, gTrim, groupedOf(docs, gTrim, "owner", ann))
	narrowWant(t, f, "up count ann", &Claims{Sub: ann}, gCount, groupedOf(docs, gCount, "owner", ann))

	// First break only the commit log (op.Read in decideFirestoreGroup and
	// ListGroup) while keeping the entity loader healthy: rules that read a
	// looked-up document via op.Read (trim / matches) must fail the query
	// rather than treat the failed read as missing and fall through to the
	// owner clause.
	f.api.Log = &commitlog.Log{JS: f.api.Log.JS, Scope: subject.Scope{Project: "gone", Env: "gone", Database: "gone"}}
	for _, g := range []string{gTrim, gCount} {
		for mode, az := range map[string]Authorizer{"planned": planned, "unplanned": narrowNoPlans{engine}} {
			f.api.Rules = az
			st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{
				"collectionGroup": g, "limit": 50,
				"where": []map[string]any{{"field": "owner", "op": "==", "value": ann}},
			})
			if st == http.StatusOK || len(whereverPaths(out)) > 0 {
				t.Errorf("down log lookup (%s) on %s as %s: HTTP %d %v, want error rather than treating failed lookup as missing", mode, g, ann, st, out)
			}
		}
	}

	// Now also fail the rules entity loader (for !exists planning and eval):
	// a lookup failure must never treat ann as missing or allow query or count.
	loader.err = errors.New("staff store unavailable")
	for _, who := range []*Claims{{Sub: ann}, {Sub: cyd}, {Sub: "helper", Kind: "agent", ActOnBehalf: ann}} {
		f.api.Rules = planned
		st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": gExists, "limit": 50})
		if st == http.StatusOK || len(whereverPaths(out)) > 0 {
			t.Errorf("down !exists query as %s: HTTP %d %v, want failure without documents", who.Sub, st, out)
		}
		ast, aout := f.post(who, "/v1/aggregate", map[string]any{
			"collectionGroup": gExists,
			"aggregations":    []map[string]any{{"alias": "n", "op": "count"}},
		})
		if ast == http.StatusOK {
			t.Errorf("down !exists count as %s: HTTP %d %v, want failure", who.Sub, ast, aout)
		}
	}
}

// A delegated agent whose token carries narrowed scopes still obeys the person's
// collection-group plan for queries, counts, sums, and averages.
func TestWhereverQueryScopedAgent(t *testing.T) {
	group, ann, ben := groupedName("scoped"), groupedName("ann"), groupedName("ben")
	docs := []whereverQueryDoc{
		{Path: group + "/a1", Data: map[string]any{"owner": ann, "public": false, "score": 10}, Seq: 1},
		{Path: "sites/s1/" + group + "/a2", Data: map[string]any{"owner": ann, "public": false, "score": 25}, Seq: 2},
		{Path: "sites/s2/" + group + "/b1", Data: map[string]any{"owner": ben, "public": true, "score": 5}, Seq: 3},
		{Path: "sites/s2/" + group + "/b2", Data: map[string]any{"owner": ben, "public": false, "score": 200}, Seq: 4},
		{Path: "a/b/c/d/" + group + "/b3", Data: map[string]any{"owner": ben, "public": false, "score": 400}, Seq: 5},
	}
	f := newGroupedFixture(t, docs,
		"match /{path=**}/"+group+"/{id} { allow list: if request.auth != null && (resource.data.owner == request.auth.uid || resource.data.public == true); }",
	)
	for _, tc := range []struct {
		who   *Claims
		want  []string
		count float64
		sum   float64
		avg   float64
	}{
		{&Claims{Sub: ann}, []string{group + "/a1", "sites/s1/" + group + "/a2", "sites/s2/" + group + "/b1"}, 3, 40, 40.0 / 3.0},
		{&Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ann, Scope: "read"}, []string{group + "/a1", "sites/s1/" + group + "/a2", "sites/s2/" + group + "/b1"}, 3, 40, 40.0 / 3.0},
		{&Claims{Sub: "helper2", Kind: "agent", ActOnBehalf: ann, Scope: "data:read reports:list"}, []string{group + "/a1", "sites/s1/" + group + "/a2", "sites/s2/" + group + "/b1"}, 3, 40, 40.0 / 3.0},
		{&Claims{Sub: ben}, []string{"a/b/c/d/" + group + "/b3", "sites/s2/" + group + "/b1", "sites/s2/" + group + "/b2"}, 3, 605, 605.0 / 3.0},
		{&Claims{Sub: "helper3", Kind: "agent", ActOnBehalf: ben, Scope: "read"}, []string{"a/b/c/d/" + group + "/b3", "sites/s2/" + group + "/b1", "sites/s2/" + group + "/b2"}, 3, 605, 605.0 / 3.0},
	} {
		st, out := f.post(tc.who, "/v1/query", map[string]any{"collectionGroup": group, "limit": 50})
		want := slices.Sorted(slices.Values(tc.want))
		if got := whereverPaths(out); st != http.StatusOK || !slices.Equal(got, want) {
			t.Errorf("%+v query: HTTP %d %v, want %v", *tc.who, st, got, want)
		}
		ast, aout := f.post(tc.who, "/v1/aggregate", map[string]any{
			"collectionGroup": group,
			"aggregations": []map[string]any{
				{"alias": "n", "op": "count"},
				{"alias": "total", "op": "sum", "field": "score"},
				{"alias": "mean", "op": "avg", "field": "score"},
			},
		})
		res, _ := aout["result"].(map[string]any)
		if ast != http.StatusOK || res["n"] != tc.count || res["total"] != tc.sum || !groupedNear(res["mean"], tc.avg) {
			t.Errorf("%+v aggregate: HTTP %d %v, want n=%v total=%v mean=%v", *tc.who, ast, aout, tc.count, tc.sum, tc.avg)
		}
	}
}

// Sum and average over a collection group ignore missing, null, and text values
// while count still includes every permitted document, and hidden documents
// never affect any of them.
func TestWhereverQueryMixedScores(t *testing.T) {
	mixed, nonum := groupedName("mixed"), groupedName("nonum")
	ann, ben := groupedName("ann"), groupedName("ben")
	s1, s2, s3 := rand.IntN(40)+10, rand.IntN(40)+50, rand.IntN(40)+100
	docs := []whereverQueryDoc{
		{Path: mixed + "/a1", Data: map[string]any{"owner": ann, "score": s1}, Seq: 1},
		{Path: "sites/s1/" + mixed + "/a2", Data: map[string]any{"owner": ann, "score": s2}, Seq: 2},
		{Path: "sites/s2/" + mixed + "/a3", Data: map[string]any{"owner": ann}, Seq: 3},                      // missing score
		{Path: "a/b/c/d/" + mixed + "/a4", Data: map[string]any{"owner": ann, "score": "not-a-num"}, Seq: 4}, // text score
		{Path: "a/b/" + mixed + "/a5", Data: map[string]any{"owner": ann, "score": nil}, Seq: 5},             // null score
		{Path: "sites/s1/" + mixed + "/b1", Data: map[string]any{"owner": ben, "score": s3}, Seq: 6},
		{Path: "sites/s2/" + mixed + "/b2", Data: map[string]any{"owner": ben, "score": "other"}, Seq: 7},
		// Group where ann has only missing/text scores while ben has a numeric score.
		{Path: nonum + "/a1", Data: map[string]any{"owner": ann}, Seq: 8},
		{Path: "sites/s1/" + nonum + "/a2", Data: map[string]any{"owner": ann, "score": "text"}, Seq: 9},
		{Path: "sites/s1/" + nonum + "/b1", Data: map[string]any{"owner": ben, "score": s3}, Seq: 10},
	}
	f := newGroupedFixture(t, docs,
		"match /{path=**}/"+mixed+"/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
		"match /{path=**}/"+nonum+"/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
	)
	aggs := []map[string]any{
		{"alias": "n", "op": "count"},
		{"alias": "total", "op": "sum", "field": "score"},
		{"alias": "mean", "op": "avg", "field": "score"},
	}
	annSum := float64(s1 + s2)
	annAvg := annSum / 2.0
	allSum := float64(s1 + s2 + s3)
	allAvg := allSum / 3.0

	for _, tc := range []struct {
		who       *Claims
		group     string
		allCount  float64 // standalone count includes documents missing score
		withScore float64 // aggregate with field=score includes docs where score is present (even text/null)
		sum       float64
		avg       any
	}{
		{&Claims{Sub: ann}, mixed, 5, 4, annSum, annAvg},
		{&Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ann, Scope: "read"}, mixed, 5, 4, annSum, annAvg},
		{&Claims{Sub: ben}, mixed, 2, 2, float64(s3), float64(s3)},
		{&Claims{Sub: "worker", Kind: "workload"}, mixed, 7, 6, allSum, allAvg},
		{&Claims{Sub: ann}, nonum, 2, 1, 0, nil},
		{&Claims{Sub: "worker", Kind: "workload"}, nonum, 3, 2, float64(s3), float64(s3)},
	} {
		cst, cout := f.post(tc.who, "/v1/aggregate", map[string]any{
			"collectionGroup": tc.group,
			"aggregations":    []map[string]any{{"alias": "n", "op": "count"}},
		})
		cres, _ := cout["result"].(map[string]any)
		if cst != http.StatusOK || cres["n"] != tc.allCount {
			t.Errorf("%+v count %s: HTTP %d %v, want n=%v", *tc.who, tc.group, cst, cout, tc.allCount)
		}
		st, out := f.post(tc.who, "/v1/aggregate", map[string]any{
			"collectionGroup": tc.group,
			"aggregations":    aggs,
		})
		res, _ := out["result"].(map[string]any)
		if st != http.StatusOK || res["n"] != tc.withScore || res["total"] != tc.sum || !groupedNear(res["mean"], tc.avg) {
			t.Errorf("%+v aggregate %s: HTTP %d %v, want n=%v total=%v mean=%v", *tc.who, tc.group, st, out, tc.withScore, tc.sum, tc.avg)
		}
	}
}
