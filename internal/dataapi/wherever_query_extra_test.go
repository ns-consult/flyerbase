package dataapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Two covering matches that bind the same wildcard name to different parts of
// the path must not let a count or a sum include documents the caller may not
// list.
func TestWhereverQuerySameNameInTwoMatches(t *testing.T) {
	g, ann, ben := groupedName("same"), groupedName("ann"), groupedName("ben")
	docs := []whereverQueryDoc{
		{Path: g + "/d0", Data: map[string]any{"owner": ann, "score": 10}, Seq: 1},
		{Path: "sites/s1/" + g + "/d1", Data: map[string]any{"owner": ben, "score": 20}, Seq: 2},
		{Path: "sites/s2/" + g + "/d2", Data: map[string]any{"owner": ann, "score": 30}, Seq: 3},
		{Path: "a/b/" + g + "/d3", Data: map[string]any{"owner": ben, "score": 40}, Seq: 4},
	}
	annPaths := groupedOf(docs, g, "owner", ann)
	for _, lines := range [][]string{
		{
			"match /{q=**}/" + g + "/{team} { allow list: if team == '" + g + "'; }",
			"match /{p=**}/{team}/{id} { allow list: if request.auth.uid == '" + ann + "' && resource.data.owner == '" + ann + "'; }",
		},
		{
			"match /{p=**}/{team}/{id} { allow list: if request.auth.uid == '" + ann + "' && resource.data.owner == '" + ann + "'; }",
			"match /{q=**}/" + g + "/{team} { allow list: if team == '" + g + "'; }",
		},
	} {
		f, engine := narrowFixture(t, docs, nil, true, lines...)
		narrowWant(t, f, "same name ann", &Claims{Sub: ann}, g, annPaths)
		narrowWant(t, f, "same name ben", &Claims{Sub: ben}, g, nil)
		st, out := f.post(&Claims{Sub: ann}, "/v1/aggregate", map[string]any{
			"collectionGroup": g,
			"aggregations": []map[string]any{
				{"alias": "n", "op": "count"},
				{"alias": "total", "op": "sum", "field": "score"},
			},
		})
		res, _ := out["result"].(map[string]any)
		if st != http.StatusOK || res["n"] != float64(2) || res["total"] != float64(40) {
			t.Errorf("ann count/sum with same wildcard name: HTTP %d %v, want n=2 total=40", st, out)
		}
		st, out = f.post(&Claims{Sub: ben}, "/v1/aggregate", map[string]any{
			"collectionGroup": g,
			"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}},
		})
		if st == http.StatusOK {
			t.Errorf("ben count/sum with same wildcard name: HTTP %d %v, want refused", st, out)
		}
		f.api.Rules = narrowNoPlans{engine}
		if st, out := f.post(&Claims{Sub: ben}, "/v1/query", map[string]any{"collectionGroup": g, "limit": 50}); st != http.StatusForbidden || len(whereverPaths(out)) != 0 {
			t.Errorf("unplanned ben with same wildcard name: HTTP %d %v, want 403", st, out)
		}
	}
}

// A get() whose document cannot be read must fail the group query rather than
// treating the looked-up document as missing.
func TestWhereverQueryExtraFailedLookup(t *testing.T) {
	g, ann := groupedName("look"), groupedName("ann")
	staff := narrowStaff{ann: {"role": "reader", "name": "ok"}}
	docs := []whereverQueryDoc{
		{Path: g + "/a1", Data: map[string]any{"owner": ann, "score": 3}, Seq: 1},
		{Path: "sites/s1/" + g + "/a2", Data: map[string]any{"owner": ann, "score": 4}, Seq: 2},
	}
	me := "get(/databases/$(database)/documents/staff/$(request.auth.uid)).data"
	f, engine := narrowFixture(t, docs, staff, true,
		"match /staff/{id} { allow get: if request.auth.uid == id; }",
		"match /{path=**}/"+g+"/{id} { allow list: if "+me+".name.trim() == 'ok' || resource.data.owner == request.auth.uid; }",
	)
	narrowWant(t, f, "lookup up", &Claims{Sub: ann}, g, groupedOf(docs, g))
	planned := f.api.Rules
	f.api.Log = &commitlog.Log{JS: f.api.Log.JS, Scope: subject.Scope{Project: "gone", Env: "gone", Database: "gone"}}
	for _, az := range []any{planned, narrowNoPlans{engine}} {
		switch r := az.(type) {
		case narrowNoPlans:
			f.api.Rules = r
		default:
			f.api.Rules = planned
		}
		st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{"collectionGroup": g, "limit": 10})
		if st == http.StatusOK || len(whereverPaths(out)) > 0 {
			t.Errorf("failed lookup query: HTTP %d %v, want an error", st, out)
		}
		st, out = f.post(&Claims{Sub: ann}, "/v1/aggregate", map[string]any{
			"collectionGroup": g, "aggregations": []map[string]any{{"alias": "n", "op": "count"}},
		})
		if st == http.StatusOK {
			t.Errorf("failed lookup count: HTTP %d %v, want an error", st, out)
		}
	}
}

// A delegated agent with a narrowed scope still counts and sums only what the
// person may list.
func TestWhereverQueryExtraScopedAgent(t *testing.T) {
	g, ann, ben := groupedName("scope"), groupedName("ann"), groupedName("ben")
	docs := []whereverQueryDoc{
		{Path: g + "/a1", Data: map[string]any{"owner": ann, "score": 7}, Seq: 1},
		{Path: "rooms/r1/" + g + "/b1", Data: map[string]any{"owner": ben, "score": 11}, Seq: 2},
		{Path: "rooms/r2/" + g + "/a2", Data: map[string]any{"owner": ann, "score": 13}, Seq: 3},
	}
	f := newGroupedFixture(t, docs,
		"match /{path=**}/"+g+"/{id} { allow list: if request.auth != null && resource.data.owner == request.auth.uid; }",
	)
	agent := &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ann, Scope: "read"}
	st, out := f.post(agent, "/v1/aggregate", map[string]any{
		"collectionGroup": g,
		"aggregations": []map[string]any{
			{"alias": "n", "op": "count"},
			{"alias": "total", "op": "sum", "field": "score"},
			{"alias": "mean", "op": "avg", "field": "score"},
		},
	})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(2) || res["total"] != float64(20) || !groupedNear(res["mean"], 10.0) {
		t.Errorf("scoped agent aggregate: HTTP %d %v, want n=2 total=20 mean=10", st, out)
	}
}

// Collection ids with a dot, recursive folder prefixes, mixed scores, and an
// average with no permitted documents.
func TestWhereverQueryExtraDotsPrefixMixedAvg(t *testing.T) {
	dotted := groupedName("v1") + "." + groupedName("notes")
	plain, folder, ann, ben := groupedName("notes"), groupedName("eu"), groupedName("ann"), groupedName("ben")
	docs := []whereverQueryDoc{
		{Path: dotted + "/d0", Data: map[string]any{"owner": ann, "score": 2}, Seq: 1},
		{Path: "sites/s1/" + dotted + "/d1", Data: map[string]any{"owner": ben, "score": 9}, Seq: 2},
		{Path: "orgs/" + folder + "/" + plain + "/p1", Data: map[string]any{"owner": ann, "score": 5, "region": folder}, Seq: 3},
		{Path: "orgs/us/" + plain + "/p2", Data: map[string]any{"owner": ann, "score": 8, "region": "us"}, Seq: 4},
		{Path: plain + "/m1", Data: map[string]any{"owner": ann, "score": 4, "region": ""}, Seq: 5},
		{Path: "xxxx/" + plain + "/m2", Data: map[string]any{"owner": ann, "region": "xxxx"}, Seq: 6},
		{Path: "yyyy/" + plain + "/m3", Data: map[string]any{"owner": ann, "score": "text", "region": "yyyy"}, Seq: 7},
		{Path: "zzzz/" + plain + "/m4", Data: map[string]any{"owner": ben, "score": 100, "region": "zzzz"}, Seq: 8},
	}
	f := newGroupedFixture(t, docs,
		"match /{path=**}/"+dotted+"/{id} { allow list: if request.auth.uid == resource.data.owner; }",
		"match /{path=**}/"+plain+"/{id} { allow list: if request.auth.uid == resource.data.owner && resource.data.region != '"+folder+"'; }",
		"match /orgs/{region}/"+plain+"/{id} { allow list: if true; }",
	)
	narrowWant(t, f, "dotted ann", &Claims{Sub: ann}, dotted, groupedOf(docs, dotted, "owner", ann))
	narrowWant(t, f, "dotted ben", &Claims{Sub: ben}, dotted, groupedOf(docs, dotted, "owner", ben))

	st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{"collectionGroup": plain, "limit": 20})
	want := []string{plain + "/m1", "orgs/us/" + plain + "/p2", "xxxx/" + plain + "/m2", "yyyy/" + plain + "/m3"}
	if st != http.StatusOK || !slices.Equal(whereverPaths(out), slices.Sorted(slices.Values(want))) {
		t.Errorf("folder prefix query: HTTP %d %v, want %v", st, whereverPaths(out), want)
	}

	st, out = f.post(&Claims{Sub: ann}, "/v1/aggregate", map[string]any{
		"collectionGroup": plain,
		"aggregations": []map[string]any{
			{"alias": "n", "op": "count"},
			{"alias": "total", "op": "sum", "field": "score"},
			{"alias": "mean", "op": "avg", "field": "score"},
		},
	})
	res, _ := out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(3) || res["total"] != float64(12) || !groupedNear(res["mean"], 6.0) {
		t.Errorf("mixed scores: HTTP %d %v, want n=3 total=12 mean=6", st, out)
	}

	empty := groupedName("emptyavg")
	ef := newGroupedFixture(t, []whereverQueryDoc{
		{Path: empty + "/h1", Data: map[string]any{"owner": ben, "score": 50}, Seq: 1},
	}, "match /{path=**}/"+empty+"/{id} { allow list: if request.auth.uid == resource.data.owner; }")
	st, out = ef.post(&Claims{Sub: ann}, "/v1/aggregate", map[string]any{
		"collectionGroup": empty,
		"aggregations": []map[string]any{
			{"alias": "n", "op": "count"},
			{"alias": "mean", "op": "avg", "field": "score"},
		},
	})
	res, _ = out["result"].(map[string]any)
	if st != http.StatusOK || res["n"] != float64(0) || res["mean"] != nil {
		t.Errorf("avg with no permitted docs: HTTP %d %v, want n=0 mean=null", st, out)
	}
}
