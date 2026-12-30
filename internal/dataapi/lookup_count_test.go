package dataapi

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// planLookupRules is a ruleset with one collection, c0, c1 and so on, for each of
// the list rules.
func planLookupRules(list []string) string {
	var b strings.Builder
	b.WriteString("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n")
	for i, r := range list {
		fmt.Fprintf(&b, "    match /c%d/{id} { allow list: if %s; }\n", i, r)
	}
	b.WriteString("    match /people/{id} { allow get: if request.auth.uid == id; }\n  }\n}\n")
	return b.String()
}

const (
	lookupMe       = "/databases/$(database)/documents/people/$(request.auth.uid)"
	lookupDocument = "/databases/$(database)/documents/people/$(id)"
	lookupOwner    = "/databases/$(database)/documents/people/$(resource.data.owner)"
)

// lookupFixture serves n collections with the documents ann, ben, cyd and dan,
// each owned by who has its name, and people without cyd and dan.
func lookupFixture(t *testing.T, list []string) (*API, uint64) {
	t.Helper()
	f, _ := setupFirestoreRules(t, planLookupRules(list))
	w := Principal{AuthType: event.AuthWorkload, ID: "srv"}
	docs := map[string]map[string]any{
		"people/ann": {"role": "reader", "name": " ann ", "tags": []any{"a", "b"}},
		"people/ben": {"role": "guest", "name": "ben", "tags": []any{"b", "b"}, "banned": "yes"},
	}
	for i := range list {
		for _, who := range []string{"ann", "ben", "cyd", "dan"} {
			docs[fmt.Sprintf("c%d/%s", i, who)] = map[string]any{"owner": who, "open": who == "dan"}
		}
	}
	var last uint64
	for path, d := range docs {
		r, err := f.api.Create(t.Context(), w, path, d, "")
		if err != nil {
			t.Fatal(err)
		}
		last = max(last, r.Version)
	}
	f.api.AllowUnindexed = true
	return f.api, last
}

func lookupCount(t *testing.T, a *API, p Principal, coll string, version uint64) (int64, error) {
	t.Helper()
	res, err := a.Aggregate(t.Context(), p, AggregateRequest{
		Query: query.Query{Collection: coll}, Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}}, MinVersion: version,
	})
	if err != nil {
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("count of %s for %s: %v", coll, p.UID, err)
		}
		return 0, err
	}
	n, ok := res.Result["n"].(int64)
	if !ok {
		t.Fatalf("count of %s is a %T", coll, res.Result["n"])
	}
	return n, nil
}

func lookupUser(uid string) Principal {
	return Principal{AuthType: event.AuthUser, ID: uid, UID: uid}
}

// A count goes by what is stored in the documents that the rules look up, and
// is refused where which document that is depends on the one that is counted.
func TestCountGoesByWhatRulesLookUp(t *testing.T) {
	const refused = -1
	cases := []struct {
		rule          string
		ann, ben, cyd int64
	}{
		{"exists(" + lookupMe + ")", 4, 4, refused},
		{"!exists(" + lookupMe + ")", refused, refused, 4},
		{"existsAfter(" + lookupMe + ")", 4, 4, refused},
		{"!existsAfter(" + lookupMe + ")", refused, refused, 4},
		{"get(" + lookupMe + ").data.role == 'reader'", 4, refused, refused},
		{"get(" + lookupMe + ").data.get('banned', 'no') == 'no'", 4, refused, refused},
		{"'a' in get(" + lookupMe + ").data.tags", 4, refused, refused},
		{"get(" + lookupMe + ").data.name.trim() == 'ann'", 4, refused, refused},
		{"!exists(" + lookupMe + ") || resource.data.owner == request.auth.uid", 1, 1, 4},
		{"!exists(" + lookupMe + ") && resource.data.open == true", refused, refused, 1},
		{"exists(" + lookupDocument + ")", refused, refused, refused},
		{"!exists(" + lookupDocument + ")", refused, refused, refused},
		{"!existsAfter(" + lookupDocument + ")", refused, refused, refused},
		{"!exists(" + lookupOwner + ")", refused, refused, refused},
		{"get(" + lookupDocument + ").data.get('banned', 'no') == 'no'", refused, refused, refused},
		{"!exists(" + lookupDocument + ") && exists(" + lookupMe + ")", refused, refused, refused},
		{"resource.data.open == true", 1, 1, 1},
	}
	list := make([]string, len(cases))
	for i, c := range cases {
		list[i] = c.rule
	}
	a, last := lookupFixture(t, list)
	for i, c := range cases {
		for uid, want := range map[string]int64{"ann": c.ann, "ben": c.ben, "cyd": c.cyd} {
			coll := fmt.Sprintf("c%d", i)
			for _, p := range []Principal{lookupUser(uid), {ID: "helper", AuthType: event.AuthAgent, OnBehalfOf: uid}} {
				got, err := lookupCount(t, a, p, coll, last)
				if err != nil {
					got = refused
				}
				if got != want {
					t.Errorf("list if %s: a count for %s (%s) is %d, want %d (%d is refused)", c.rule, uid, p.AuthType, got, want, refused)
				}
			}
		}
	}

	// A query still finds what such a rule allows, since it looks at each document.
	res, err := a.Query(t.Context(), lookupUser("cyd"), QueryRequest{Query: query.Query{Collection: "c11", Limit: 10}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range res.Documents {
		got = append(got, d.Path)
	}
	slices.Sort(got)
	if want := []string{"c11/cyd", "c11/dan"}; !slices.Equal(got, want) {
		t.Errorf("a query finds %v, want %v", got, want)
	}
}

// Whatever the rules look up, a plan alone lets through only documents that
// they allow one by one.
func TestPlanAllowsNoMoreThanEachDocument(t *testing.T) {
	seed := rand.Uint64()
	rnd := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // made-up rules, not secrets
	atoms := []string{"resource.data.owner == request.auth.uid", "resource.data.open == true", "id != 'ann'", "id.size() > 2", "request.auth.uid == 'cyd'"}
	for _, path := range []string{lookupMe, lookupDocument, lookupOwner} {
		for _, after := range []string{"", "After"} {
			get := "get" + after + "(" + path + ").data"
			atoms = append(atoms, "exists"+after+"("+path+")", get+".role == 'reader'", get+".get('banned', 'no') == 'no'", "'a' in "+get+".tags")
		}
		atoms = append(atoms, "get("+path+").data.name.trim() == 'ann'")
	}
	var rule func(depth int) string
	rule = func(depth int) string {
		switch n := rnd.IntN(4); {
		case depth == 0 || n == 0:
			return atoms[rnd.IntN(len(atoms))]
		case n == 1:
			return "!(" + rule(depth-1) + ")"
		default:
			return "(" + rule(depth-1) + []string{" && ", " || "}[n-2] + rule(depth-1) + ")"
		}
	}
	list := make([]string, 60)
	for i := range list {
		list[i] = rule(3)
	}
	a, last := lookupFixture(t, list)
	a.TrustQueryFilters = true
	for i, r := range list {
		coll := fmt.Sprintf("c%d", i)
		for _, uid := range []string{"ann", "ben", "cyd"} {
			p := lookupUser(uid)
			res, err := a.Query(t.Context(), p, QueryRequest{Query: query.Query{Collection: coll, Limit: 10}, MinVersion: last})
			if err != nil && !errors.Is(err, ErrDenied) {
				t.Fatal(err)
			}
			for _, d := range res.Documents {
				if _, ok, err := a.Allowed(t.Context(), p, "list", d.Path, d.Data, map[string]any{"limit": 10}); err != nil || !ok {
					t.Errorf("seed %d: list if %s: the plan for %s lets %s through, which the rules refuse (%v)", seed, r, uid, d.Path, err)
				}
			}
			if n, _ := lookupCount(t, a, p, coll, last); n != int64(len(res.Documents)) {
				t.Errorf("seed %d: list if %s: a count for %s is %d, and a query finds %d", seed, r, uid, n, len(res.Documents))
			}
		}
	}
}

// A document that can't be read isn't one that is missing.
func TestCountFailsWhenALookUpFails(t *testing.T) {
	a, last := lookupFixture(t, []string{"!existsAfter(" + lookupMe + ")"})
	if n, err := lookupCount(t, a, lookupUser("cyd"), "c0", last); err != nil || n != 4 {
		t.Fatalf("a count for cyd: %d, %v; want 4", n, err)
	}
	a.Log = &commitlog.Log{JS: a.Log.JS, Scope: subject.Scope{Project: "gone", Env: "gone", Database: "gone"}}
	res, err := a.Aggregate(t.Context(), lookupUser("ann"), AggregateRequest{
		Query: query.Query{Collection: "c0"}, Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}},
	})
	if err == nil {
		t.Errorf("a count is %v though what the rules look up can't be read", res.Result["n"])
	}
}
