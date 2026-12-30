package dataapi

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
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
