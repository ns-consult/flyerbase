package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/rules"
)

func docPaths(out map[string]any) string {
	docs, _ := out["documents"].([]any)
	var ps []string
	for _, d := range docs {
		ps = append(ps, d.(map[string]any)["path"].(string))
	}
	return strings.Join(ps, ",")
}

func (f fixture) query(t *testing.T, who string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.srv.URL+"/v1/query", bytes.NewReader(b))
	if who != "" {
		req.Header.Set(PayloadHeader, token(Claims{Sub: who}))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestQueryThroughAPI(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct{ who, id string }{{"alice", "a1"}, {"alice", "a2"}, {"bob", "b1"}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, "private", false)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}

	// Alice's own posts: every result passes the owner-only list rule.
	st, out := f.query(t, "alice", map[string]any{
		"collection": "posts", "minVersion": last, "limit": 10,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	docs := out["documents"].([]any)
	if len(docs) != 2 || docs[0].(map[string]any)["path"] != "posts/a1" || out["readAt"].(float64) < last {
		t.Fatalf("%v", out)
	}

	// Quoted field paths reach the same fields (#320), and any name parses.
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 10,
		"where": []any{map[string]any{"field": "`no such.fïeld`", "op": "!=", "value": "x"}},
	})
	if st != 200 || docPaths(out) != "" {
		t.Fatalf("%d %v", st, out)
	}
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 10,
		"where": []any{map[string]any{"field": "`owner`", "op": "==", "value": "alice"}},
	})
	if st != 200 || docPaths(out) != "posts/a1,posts/a2" {
		t.Fatalf("%d %v", st, out)
	}

	// OR and document id filters (#319); the rules still hold bob's draft back.
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 10, "orderBy": []any{map[string]any{"field": "__name__", "direction": "desc"}},
		"where": []any{map[string]any{"or": []any{
			map[string]any{"field": "owner", "op": "==", "value": "alice"},
			map[string]any{"field": "__name__", "op": "==", "value": "b1"}}}},
	})
	if st != 200 || docPaths(out) != "posts/a2,posts/a1" {
		t.Fatalf("%d %v", st, out)
	}

	// Paging carries a cursor.
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 1,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 || out["nextCursor"] == nil {
		t.Fatalf("%d %v", st, out)
	}
	st, out = f.query(t, "alice", map[string]any{
		"collection": "posts", "limit": 1, "startAfter": out["nextCursor"],
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}},
	})
	if st != 200 || out["documents"].([]any)[0].(map[string]any)["path"] != "posts/a2" {
		t.Fatalf("%d %v", st, out)
	}

	// Without a filter the rules narrow the query: alice's own posts, and
	// published ones, but not bob's draft.
	st, out = f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10})
	if got := docPaths(out); st != 200 || got != "posts/a1,posts/a2" {
		t.Fatalf("%d %v", st, out)
	}
	// The list-page-cap rule forbids pages over 50.
	if st, out = f.query(t, "alice", map[string]any{"collection": "posts",
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}}); st != 403 {
		t.Fatalf("%d %v", st, out)
	}
	// Bad queries are 400, including one that needs an undeclared index.
	for _, q := range []map[string]any{
		{"collection": "posts", "limit": 10, "orderBy": []any{map[string]any{"field": "title"}},
			"where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}},
		{"collection": "posts/p1"},
		{"collection": "posts", "where": []any{map[string]any{"field": "a b", "op": "==", "value": 1}}},
		{"collection": "posts", "where": []any{map[string]any{"field": "a", "op": "like", "value": 1}}},
		{"collection": "posts", "limit": 5000},
		{"collection": "posts", "startAfter": "nope"},
		{"collection": "posts", "bogus": true},
	} {
		if st, out = f.query(t, "alice", q); st != 400 {
			t.Errorf("%v: %d %v", q, st, out)
		}
	}
}

func TestQueryNarrowedByRules(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct {
		who, id   string
		published bool
		vis       string
	}{{"alice", "a1", false, "private"}, {"bob", "b1", false, "private"}, {"bob", "b2", true, "public"}, {"carol", "c1", true, "private"}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, c.vis, c.published)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	cases := []struct{ who, want string }{
		{"alice", "posts/a1,posts/b2,posts/c1"}, // own, or published (list-published)
		{"bob", "posts/b1,posts/b2,posts/c1"},
		{"", "posts/b2,posts/c1"}, // guests: published only
	}
	for _, c := range cases {
		st, out := f.query(t, c.who, map[string]any{"collection": "posts", "limit": 10, "minVersion": last})
		if st != 200 || docPaths(out) != c.want {
			t.Errorf("%q: %d %v, want %s", c.who, st, out, c.want)
		}
	}
	// Client filters are intersected with the rules.
	st, out := f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "bob"}}})
	if st != 200 || docPaths(out) != "posts/b2" {
		t.Errorf("%d %v", st, out)
	}
	// A type the caller can list nothing of is 403.
	if st, out := f.query(t, "alice", map[string]any{"collection": "tasks", "limit": 10}); st != 403 {
		t.Errorf("%d %v", st, out)
	}
}

// evaluateOnly hides the engine's Plan method, as a rules service without
// the plan endpoint would.
type evaluateOnly struct{ e *rules.Engine }

func (e evaluateOnly) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	return e.e.Evaluate(ctx, r)
}

func TestQueryWithoutPlannerRejects(t *testing.T) {
	f := setup(t)
	api := f.api
	api.Rules = evaluateOnly{api.Rules.(*rules.Engine)}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	defer srv.Close()
	f.srv = srv
	var last float64
	for _, c := range []struct{ who, id string }{{"alice", "a1"}, {"bob", "b1"}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, "private", false)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	st, out := f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10, "minVersion": last})
	if st != 403 {
		t.Fatalf("%d %v", st, out)
	}
	// Aggregations cannot check documents one by one, so they need a planner.
	if st, out := f.aggregate(t, "alice", map[string]any{"collection": "posts", "aggregations": []any{map[string]any{"op": "count"}}}); st != 403 {
		t.Fatalf("aggregate without a planner: %d %v", st, out)
	}
}

func TestCollectionGroupQuery(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct {
		who, path string
		published bool
	}{
		{"alice", "posts/a1/comments/x", false},
		{"bob", "posts/b1/comments/y", false},
		{"bob", "posts/b2/comments/z", true},
		{"alice", "posts/a1/notes/n", false},
		{"alice", "posts/a1/comments/x/comments/deep", false},
	} {
		vis := map[bool]string{true: "public", false: "private"}[c.published]
		st, out := f.do(t, call{who: c.who, method: "PUT", path: c.path, body: post(c.who, vis, c.published)})
		if st != 200 && st != 201 {
			t.Fatalf("%s: %d %v", c.path, st, out)
		}
		last = out["version"].(float64)
	}
	// Every "comments" collection at any depth, narrowed by the rules:
	// alice's own and published ones, not bob's draft or the notes.
	st, out := f.query(t, "alice", map[string]any{"collectionGroup": "comments", "limit": 10, "minVersion": last})
	if want := "posts/a1/comments/x,posts/a1/comments/x/comments/deep,posts/b2/comments/z"; st != 200 || docPaths(out) != want {
		t.Fatalf("%d %v, want %s", st, out, want)
	}
	st, out = f.query(t, "alice", map[string]any{"collectionGroup": "comments", "limit": 10,
		"where": []any{map[string]any{"field": "owner", "op": "==", "value": "bob"}}})
	if st != 200 || docPaths(out) != "posts/b2/comments/z" {
		t.Fatalf("%d %v", st, out)
	}
	// The page cap applies to a group as to a collection.
	if st, out := f.query(t, "alice", map[string]any{"collectionGroup": "comments"}); st != 403 {
		t.Errorf("%d %v", st, out)
	}
	// Any collection id will do, one no index can be declared for included;
	// the group still limits what comes back.
	if st, out := f.query(t, "alice", map[string]any{"collectionGroup": "9 b", "limit": 10}); st != 200 || docPaths(out) != "" {
		t.Errorf("a group with an odd id: %d %v", st, out)
	}
	// An equality filter with an order needs a COLLECTION_GROUP index.
	st, out = f.query(t, "alice", map[string]any{"collectionGroup": "comments", "limit": 10,
		"orderBy": []any{map[string]any{"field": "title"}},
		"where":   []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}})
	if msg, _ := out["error"].(string); st != 400 || !strings.Contains(msg, "COLLECTION_GROUP") {
		t.Errorf("%d %v", st, out)
	}
	for _, q := range []map[string]any{
		{"collection": "posts", "collectionGroup": "comments", "limit": 10},
		{"collectionGroup": "a/b", "limit": 10},
	} {
		if st, out := f.query(t, "alice", q); st != 400 {
			t.Errorf("%v: %d %v", q, st, out)
		}
	}
}

func (f fixture) aggregate(t *testing.T, who string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", f.srv.URL+"/v1/aggregate", bytes.NewReader(b))
	if who != "" {
		req.Header.Set(PayloadHeader, token(Claims{Sub: who}))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// TestAggregateThroughAPI: count over HTTP, narrowed by the rules as a
// query is (#321).
func TestAggregateThroughAPI(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct {
		who, id string
		pub     bool
	}{{"alice", "a1", false}, {"alice", "a2", false}, {"bob", "b1", false}, {"bob", "b2", true}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, "private", c.pub)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	// Without a limit, the rules' page cap (context has limit && ...) refuses
	// the count, as Firestore's request.query.limit would.
	if st, out := f.aggregate(t, "alice", map[string]any{"collection": "posts", "minVersion": last,
		"aggregations": []any{map[string]any{"op": "count"}}}); st != 403 {
		t.Fatalf("%d %v", st, out)
	}
	// Alice may list her own posts and published ones: 3 of 4.
	st, out := f.aggregate(t, "alice", map[string]any{"collection": "posts", "limit": 50,
		"aggregations": []any{map[string]any{"alias": "n", "op": "count"}, map[string]any{"op": "count", "upTo": 2}}})
	if st != 200 || out["readAt"].(float64) < last {
		t.Fatalf("%d %v", st, out)
	}
	if r := out["result"].(map[string]any); r["n"] != 3.0 || r["aggregate_1"] != 2.0 {
		t.Fatalf("%v", out)
	}
	st, out = f.aggregate(t, "alice", map[string]any{"collection": "posts", "limit": 50,
		"where":        []any{map[string]any{"or": []any{map[string]any{"field": "owner", "op": "==", "value": "bob"}, map[string]any{"field": "__name__", "op": "==", "value": "a1"}}}},
		"aggregations": []any{map[string]any{"alias": "n", "op": "count"}, map[string]any{"alias": "s", "op": "sum", "field": "owner"}}})
	if st != 200 || out["result"].(map[string]any)["n"] != 2.0 || out["result"].(map[string]any)["s"] != 0.0 {
		t.Fatalf("%d %v", st, out)
	}
	for _, body := range []map[string]any{
		{"collection": "posts"},
		{"collection": "posts", "aggregations": []any{map[string]any{"op": "max", "field": "x"}}},
		{"collection": "posts", "aggregations": []any{map[string]any{"op": "count"}}, "limit": -1},
	} {
		if st, out := f.aggregate(t, "alice", body); st != 400 {
			t.Errorf("%v: %d %v", body, st, out)
		}
	}
	if st, out := f.aggregate(t, "alice", map[string]any{"collection": "tasks", "limit": 10, "aggregations": []any{map[string]any{"op": "count"}}}); st != 403 {
		t.Errorf("%d %v", st, out)
	}
}

// Types["*"] gives every collection without a type of its own that type,
// rules and all, for gets, writes and collection group queries; without
// it such a collection is closed.
func TestDefaultCollectionType(t *testing.T) {
	f := setup(t)
	if st, out := f.do(t, call{who: "alice", method: "PUT", path: "stuff/s1", body: post("alice", "private", false)}); st != 403 {
		t.Fatalf("untyped collection: %d %v, want 403", st, out)
	}
	f.api.Types = maps.Clone(types)
	f.api.Types["*"] = "Post"
	var last float64
	for _, c := range []struct{ who, path string }{
		{"alice", "stuff/s1"},
		{"alice", "stuff/s1/comments/x"},
		{"bob", "stuff/s2/comments/y"},
		{"bob", "posts/b1/comments/z"},
	} {
		st, out := f.do(t, call{who: c.who, method: "PUT", path: c.path, body: post(c.who, "private", false)})
		if st != 200 && st != 201 {
			t.Fatalf("%s: %d %v", c.path, st, out)
		}
		last = out["version"].(float64)
	}
	if st, out := f.do(t, call{who: "bob", method: "GET", path: fmt.Sprintf("stuff/s1?minVersion=%d", int(last))}); st != 403 {
		t.Fatalf("bob reads alice's draft under the default type: %d %v", st, out)
	}
	if st, out := f.do(t, call{who: "bob", method: "PUT", path: "stuff/s3", body: post("alice", "private", false)}); st != 403 {
		t.Fatalf("bob writes a post for alice under the default type: %d %v", st, out)
	}
	st, out := f.query(t, "bob", map[string]any{"collectionGroup": "comments", "limit": 10, "minVersion": last})
	if want := "posts/b1/comments/z,stuff/s2/comments/y"; st != 200 || docPaths(out) != want {
		t.Fatalf("group under named and default types: %d %v, want %s", st, out, want)
	}
}

// widePlan lets every document through its filter, as a translation wider
// than the rule would, and counts the calls that decide.
type widePlan struct {
	*rules.Client
	calls *int
}

func (w widePlan) Plan(context.Context, rules.PlanRequest) (rules.Plan, error) {
	return rules.Plan{Outcome: rules.PlanAllowAll}, nil
}

func (w widePlan) EvaluateAll(ctx context.Context, rs []rules.Request) ([]rules.Decision, error) {
	*w.calls++
	return w.Client.EvaluateAll(ctx, rs)
}

func (w widePlan) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	*w.calls++
	return w.Client.Evaluate(ctx, r)
}

// A page is checked in one call, keeps its order, and loses only the
// documents that the rules deny.
func TestQueryChecksPageAtOnce(t *testing.T) {
	f := setup(t)
	var last float64
	for _, c := range []struct {
		who, id   string
		published bool
	}{{"bob", "p1", true}, {"bob", "p2", false}, {"alice", "p3", false}, {"bob", "p4", false}, {"bob", "p5", true}} {
		st, out := f.do(t, call{who: c.who, method: "POST", path: "posts/" + c.id, body: post(c.who, "private", c.published)})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	rs := httptest.NewServer(rules.Handler(f.api.Rules.(*rules.Engine)))
	defer rs.Close()
	calls := 0
	f.api.Rules = widePlan{&rules.Client{BaseURL: rs.URL}, &calls}
	st, out := f.query(t, "alice", map[string]any{"collection": "posts", "limit": 10, "minVersion": last})
	if st != 200 || docPaths(out) != "posts/p1,posts/p3,posts/p5" {
		t.Errorf("%d %v", st, out)
	}
	if calls != 1 {
		t.Errorf("%d calls to the rules for one page", calls)
	}
}
