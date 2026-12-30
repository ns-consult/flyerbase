package dataapi

import (
	"slices"
	"testing"
)

// Under imported rules an answer never says more about a document than the
// rules do, in a batch and in a get that asks for it: a caller whom they refuse isn't told whether it is there.
func TestRulesBeforePreconditions(t *testing.T) {
	f, _ := setupFirestoreRules(t, `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /mine/{id} { allow read, write: if request.auth.uid == 'alice'; }
    match /created/{id} { allow create: if request.auth != null; }
    match /updated/{id} { allow update: if request.auth != null; }
    match /deleted/{id} { allow delete: if request.auth != null; }
  }
}`)
	some := map[string]any{"a": 1}
	st, out := f.do(t, call{who: "alice", method: "POST", path: "mine/here", body: some})
	if st != 201 {
		t.Fatalf("seed: %d %v", st, out)
	}
	if st, out := f.do(t, call{who: "bob", method: "POST", path: "created/here", body: some}); st != 201 {
		t.Fatalf("seed: %d %v", st, out)
	}
	for _, s := range []struct {
		name string
		c    call
		want int
	}{
		{"create what is there", call{who: "alice", method: "create", path: "mine/here"}, 409},
		{"create what is there, refused", call{who: "bob", method: "create", path: "mine/here"}, 403},
		{"create what is there, only creates allowed", call{who: "bob", method: "create", path: "created/here"}, 409},
		{"update what is missing", call{who: "alice", method: "update", path: "mine/gone"}, 404},
		{"update what is missing, refused", call{who: "bob", method: "update", path: "mine/gone"}, 403},
		{"update what is missing, only updates allowed", call{who: "bob", method: "update", path: "updated/gone"}, 404},
		{"update what is missing, only creates allowed", call{who: "bob", method: "update", path: "created/gone"}, 403},
		{"delete what is missing", call{who: "alice", method: "delete", path: "mine/gone"}, 404},
		{"delete what is missing, refused", call{who: "bob", method: "delete", path: "mine/gone"}, 403},
		{"delete what is missing, only deletes allowed", call{who: "bob", method: "delete", path: "deleted/gone"}, 404},
		{"get what is missing", call{who: "bob", method: "GET", path: "mine/gone"}, 404},
		{"get what is missing, ask the rules", call{who: "alice", method: "GET", path: "mine/gone?missing=rules"}, 404},
		{"get what is missing, ask the rules, refused", call{who: "bob", method: "GET", path: "mine/gone?missing=rules"}, 403},
	} {
		ask := func() (int, map[string]any) { return f.do(t, s.c) }
		if s.c.method != "GET" {
			w := map[string]any{"op": s.c.method, "path": s.c.path}
			if s.c.method != "delete" {
				w["data"] = some
			}
			ask = func() (int, map[string]any) {
				return f.post(t, s.c.who, "/v1/batch", map[string]any{"writes": []any{w}})
			}
		}
		if st, out := ask(); st != s.want {
			t.Errorf("%s: %d, want %d: %v", s.name, st, s.want, out)
		}
	}
}

// A batch names all the missing documents that it deletes, once the rules
// allow every write of it, and writes nothing.
func TestBatchNamesMissingDeletes(t *testing.T) {
	f, _ := setupFirestoreRules(t, `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /open/{id} { allow read, write: if true; }
  }
}`)
	set := map[string]any{"op": "set", "path": "open/new", "data": map[string]any{"a": 1}}
	del := func(path string) map[string]any { return map[string]any{"op": "delete", "path": path} }
	st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{del("open/a"), set, del("open/b")}})
	missing, _ := out["missing"].([]any)
	if st != 404 || !slices.Equal(missing, []any{"open/a", "open/b"}) {
		t.Errorf("a batch with two missing deletes: %d %v", st, out)
	}
	if st, out := f.do(t, call{who: "alice", method: "GET", path: "open/new?consistency=strong"}); st != 404 {
		t.Errorf("the refused batch wrote: %d %v", st, out)
	}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{del("open/a"), set, del("closed/b")}}); st != 403 || out["missing"] != nil {
		t.Errorf("a batch with a refused delete: %d %v, want 403 and no names", st, out)
	}
}
