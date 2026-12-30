package dataapi

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

const listRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function me() { return get(/databases/$(database)/documents/users/$(request.auth.uid)).data; }
    function known() { return exists(/databases/$(database)/documents/users/$(request.auth.uid)); }
    match /tenant/{id} { allow read: if request.auth.token.t == resource.data.t; }
    match /flipped/{id} { allow read: if resource.data.t == request.auth.token.t; }
    match /other/{id} { allow read: if resource.data.t != request.auth.token.t; }
    match /inlist/{id} { allow read: if resource.data.t in request.auth.token.teams; }
    match /members/{id} { allow read: if request.auth.uid in resource.data.who; }
    match /isnull/{id} { allow read: if resource.data.t == null; }
    match /notnull/{id} { allow read: if resource.data.t != null; }
    match /typed/{id} { allow read: if resource.data.t is string; }
    match /keyed/{id} { allow read: if 'who' in resource.data; }
    match /haskeys/{id} { allow read: if resource.data.keys().hasAll(['t', 'who']); }
    match /nested/{id} { allow read: if resource.data.m.t == request.auth.token.t; }
    match /orgs/{o} {
      allow read: if false;
      match /notes/{id} { allow read: if exists(/databases/$(database)/documents/orgs/$(o)/people/$(request.auth.uid)); }
      match /mine/{id} { allow read: if request.auth.token.org == o; }
    }
    match /role/{id} { allow read: if me().role == 'admin'; }
    match /byorg/{id} { allow read: if resource.data.t == me().t; }
    match /open/{id} { allow read: if !exists(/databases/$(database)/documents/blocked/$(request.auth.uid)); }
    match /tasks/{id} { allow read: if resource.data.owner == request.auth.uid || me().role == 'admin'; }
    match /self/{uid} { allow read: if uid == request.auth.uid; }
    match /notself/{uid} { allow read: if uid != request.auth.uid; }
    match /oneof/{uid} { allow read: if uid in ['ann', 'dot']; }
    match /linked/{id} { allow read: if get(/databases/$(database)/documents/users/$(resource.data.owner)).data.role == 'admin'; }
    match /unlinked/{id} { allow read: if !exists(/databases/$(database)/documents/users/$(resource.data.owner)); }
    match /half/{id} { allow read: if resource.data.owner == request.auth.uid
      || get(/databases/$(database)/documents/users/$(resource.data.owner)).data.role == 'admin'; }
    match /sized/{id} { allow read: if resource.data.who.size() == 2; }
    match /longid/{id} { allow read: if id.size() > 100; }
    match /two/{id} { allow read: if resource.data.t == request.auth.token.t && known(); }
    match /nolimit/{id} { allow read: if request.query.limit == null; }
    match /limited/{id} { allow read: if request.query.limit <= 10; }
    match /first/{id} { allow read: if request.query.offset == 0; }
    match /{path=**}/deep/{id} { allow read: if id == request.auth.uid; }
  }
}`

// A query under imported rules finds the documents that the same rules let
// the caller list one by one, and a count counts them. A rule that can't be
// turned into a filter is named, or the query refused, but not passed over.
func TestFirestoreQueriesFollowTheRules(t *testing.T) {
	f, _ := setupFirestoreRules(t, listRules)
	f.api.AllowUnindexed = true
	server := Principal{ID: "server", AuthType: event.AuthWorkload}
	var last uint64
	put := func(path string, data map[string]any) {
		t.Helper()
		d, err := f.api.Create(t.Context(), server, path, data, "")
		if err != nil {
			t.Fatal(err)
		}
		last = d.Version
	}
	put("users/ann", map[string]any{"role": "admin", "t": "t1"})
	put("users/bob", map[string]any{"role": "guest", "t": "t2"})
	put("blocked/bob", map[string]any{})
	put("orgs/o1/people/ann", map[string]any{})
	docs := map[string]map[string]any{
		"ann":     {"t": "t1", "owner": "ann", "who": []any{"ann", "bob"}, "m": map[string]any{"t": "t1"}},
		"bob":     {"t": "t2", "owner": "bob", "who": []any{"bob"}, "m": map[string]any{"t": "t2"}},
		"cid":     {"t": nil, "owner": "cid"},
		"dot":     {"t": int64(1), "m": "t1", "who": "ann"},
		"eve":     {"owner": "ann", "m": map[string]any{}},
		"fay":     {"t": "", "owner": nil, "who": []any{}},
		"gus":     {"t": map[string]any{`a"b`: []any{1.5, true, nil}, "c,d": "x\",\"y"}, "owner": `q"`, "m": map[string]any{"t": map[string]any{}}},
		"special": {"t": []any{"t1"}, "who": []any{int64(1), nil}},
	}
	colls := []string{"tenant", "flipped", "other", "inlist", "members", "isnull", "notnull", "typed", "keyed", "haskeys", "nested",
		"orgs/o1/notes", "orgs/o2/notes", "orgs/o1/mine", "orgs/o2/mine", "role", "byorg", "open", "tasks", "self", "notself", "oneof",
		"linked", "unlinked", "half", "sized", "longid", "two", "nolimit", "limited", "first", "x/y/deep"}
	for _, c := range colls {
		for id, d := range docs {
			put(c+"/"+id, d)
		}
	}
	user := func(uid string, claims map[string]any) Principal {
		return Principal{ID: uid, UID: uid, AuthType: event.AuthUser, Token: claims}
	}
	who := map[string]Principal{
		"ann":     user("ann", map[string]any{"t": "t1", "teams": []any{"t1", "t3"}, "org": "o1"}),
		"bob":     user("bob", map[string]any{"t": "t2", "teams": []any{}, "org": "o2"}),
		"noclaim": user("cid", nil),
		"null":    user("cid", map[string]any{"t": nil, "teams": nil, "org": nil}),
		"wrong":   user("cid", map[string]any{"t": int64(1), "teams": "t1", "org": int64(1)}),
		"mixed":   user("cid", map[string]any{"t": []any{"t1"}, "teams": []any{nil, int64(1), "t1"}}),
		"map":     user(`q"`, map[string]any{"t": map[string]any{`a"b`: []any{1.5, true, nil}, "c,d": "x\",\"y"}}),
		"guest":   {AuthType: event.AuthUnauthenticated},
	}
	// These can't be answered from the outside of a document.
	named := []string{"linked", "unlinked", "half", "sized", "longid", "self", "notself", "oneof", "x/y/deep"}
	seen := 0
	for _, c := range colls {
		for name, p := range who {
			t.Run(c+" as "+name, func(t *testing.T) {
				var want []string
				for id, d := range docs {
					_, ok, err := f.api.Allowed(t.Context(), p, "list", c+"/"+id, d, nil)
					if err != nil {
						t.Fatal(err)
					}
					if ok {
						want = append(want, id)
					}
				}
				slices.Sort(want)
				q := query.Query{Collection: c}
				all := QueryRequest{Query: q, MinVersion: last, Whole: &WholeQuery{}}
				res, err := f.api.Query(t.Context(), p, all)
				count, cerr := f.api.Aggregate(t.Context(), p, AggregateRequest{Query: q, MinVersion: last,
					Aggregations: []query.Aggregation{{Op: "count", Alias: "n"}}})
				if err == nil && len(res.OmittedRules) > 0 && errors.Is(cerr, ErrDenied) {
					cerr = nil // a query looks at each document again, and a count can't
				}
				if errors.Is(err, ErrDenied) != errors.Is(cerr, ErrDenied) || (err != nil && !errors.Is(err, ErrDenied)) {
					t.Fatalf("query: %v, count: %v", err, cerr)
				}
				if err != nil {
					if len(want) > 0 && !slices.Contains(named, c) {
						t.Fatalf("refused (%v), one by one %v", err, want)
					}
					if len(want) > 0 && !strings.Contains(err.Error(), "fs-L") {
						t.Fatalf("the refusal names no rule: %v", err)
					}
					return
				}
				var got []string
				for _, d := range res.Documents {
					got = append(got, strings.TrimPrefix(d.Path, c+"/"))
				}
				slices.Sort(got)
				if len(res.OmittedRules) == 0 && !slices.Equal(got, want) {
					t.Fatalf("the query finds %v, one by one %v", got, want)
				}
				if len(res.OmittedRules) > 0 && !slices.Contains(named, c) {
					t.Fatalf("left out: %v", res.OmittedRules)
				}
				if len(res.OmittedRules) > 0 {
					if n, _ := count.Result["n"].(int64); n > int64(len(got)) {
						t.Errorf("the count is %d, the query finds %d", n, len(got))
					}
					for _, id := range got {
						if !slices.Contains(want, id) {
							t.Errorf("the query finds %s, one by one it is refused", id)
						}
					}
					if c == "unlinked" && !slices.Equal(got, want) {
						t.Errorf("the query finds %v, one by one %v", got, want)
					}
				} else if n := count.Result["n"]; n != int64(len(got)) {
					t.Errorf("the count is %v, the query finds %d", n, len(got))
				}
				seen += len(got)
			})
		}
	}
	if seen < 60 {
		t.Errorf("only %d documents were found in all", seen)
	}
}

// A transaction's commit asks the rules about its queries with the limit and
// offset that the client gave, so that they let it notice what changed.
func TestQueryReadUnderLimitRules(t *testing.T) {
	f, _ := setupFirestoreRules(t, `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /notes/{id} {
      allow create: if true;
      allow list: if request.query.limit == 5 && request.query.offset == 2;
    }
  }
}`)
	q := map[string]any{"collection": "notes", "limit": 7, "whole": map[string]any{"limit": 5, "offset": 2}, "consistency": "strong"}
	st, out := f.query(t, "alice", q)
	if st != 200 {
		t.Fatalf("query: %d %v", st, out)
	}
	commit := func() (int, map[string]any) {
		return f.post(t, "alice", "/v1/transactions/commit", map[string]any{"queries": []any{asRead(q, out)}, "writes": []any{}})
	}
	if st, out := commit(); st != 200 {
		t.Errorf("nothing changed: %d %v", st, out)
	}
	if st, out := f.do(t, call{who: "bob", method: "POST", path: "notes/n1", body: map[string]any{"a": 1}}); st != 201 {
		t.Fatalf("create: %d %v", st, out)
	}
	if st, out := commit(); st != 409 {
		t.Errorf("a note was added: %d %v, want 409", st, out)
	}
}
