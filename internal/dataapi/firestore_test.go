package dataapi

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const firestoreRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function isAdmin() {
      return get(/databases/$(database)/documents/users/$(request.auth.uid)).data.admin == true;
    }
    match /users/{uid} {
      allow read: if request.auth != null;
      allow create, update: if request.auth.uid == uid && request.resource.data.keys().hasOnly(['name', 'admin']);
      match /notes/{note} {
        allow read, write: if request.auth.uid == uid;
      }
    }
    match /posts/{id} {
      allow read: if resource.data.published == true || request.auth.uid == resource.data.owner;
      allow create: if request.resource.data.owner == request.auth.uid;
      allow update: if request.auth.uid == resource.data.owner
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['published', 'title']);
      allow delete: if isAdmin();
    }
  }
}`

func setupFirestore(t *testing.T) fixture {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })

	res, err := firestore.Translate(firestoreRules, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	colls := map[string]string{}
	for _, kv := range strings.Split(m.EntitiesFlag(), ",") {
		k, v, _ := strings.Cut(kv, "=")
		colls[k] = v
	}
	eng := rules.New(rs)
	eng.Loader = projection.RulesLoader{Store: st, Collections: colls}
	api := &API{Log: l, Store: st, Rules: eng, Firestore: m, Source: "//flyerbase/projects/acme/envs/dev/databases/default", TrustPayloadHeader: true}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	t.Cleanup(srv.Close)
	return fixture{srv: srv, log: l, api: api}
}

func TestFirestoreRuleset(t *testing.T) {
	f := setupFirestore(t)
	steps := []struct {
		name string
		c    call
		want int
	}{
		{"create own profile", call{who: "alice", method: "POST", path: "users/alice", body: map[string]any{"name": "Alice"}}, 201},
		{"create someone else's profile", call{who: "bob", method: "POST", path: "users/carol", body: map[string]any{"name": "C"}}, 403},
		{"profile with a key outside the list", call{who: "bob", method: "POST", path: "users/bob", body: map[string]any{"name": "B", "x": 1}}, 403},
		{"admin profile", call{who: "root", method: "POST", path: "users/root", body: map[string]any{"name": "R", "admin": true}}, 201},
		{"signed in reads a profile", call{who: "bob", method: "GET", path: "users/alice"}, 200},
		{"guest cannot read profiles", call{method: "GET", path: "users/alice"}, 403},
		{"own note", call{who: "alice", method: "POST", path: "users/alice/notes/n1", body: map[string]any{"text": "hi"}}, 201},
		{"note under someone else", call{who: "bob", method: "POST", path: "users/alice/notes/n2", body: map[string]any{"text": "hi"}}, 403},
		{"read own note", call{who: "alice", method: "GET", path: "users/alice/notes/n1"}, 200},
		{"read someone else's note", call{who: "bob", method: "GET", path: "users/alice/notes/n1"}, 403},
		{"create post", call{who: "alice", method: "POST", path: "posts/p1", body: map[string]any{"owner": "alice", "published": false, "title": "t"}}, 201},
		{"create post for someone else", call{who: "alice", method: "POST", path: "posts/p2", body: map[string]any{"owner": "bob"}}, 403},
		{"other cannot read draft", call{who: "bob", method: "GET", path: "posts/p1"}, 403},
		{"owner reads draft", call{who: "alice", method: "GET", path: "posts/p1"}, 200},
		{"owner cannot change owner", call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=owner", body: map[string]any{"owner": "bob"}}, 403},
		{"owner publishes", call{who: "alice", method: "PATCH", path: "posts/p1?updateMask=published", body: map[string]any{"published": true}}, 200},
		{"anyone reads published", call{who: "bob", method: "GET", path: "posts/p1"}, 200},
		{"non-admin cannot delete", call{who: "alice", method: "DELETE", path: "posts/p1"}, 403},
		{"admin deletes via get()", call{who: "root", method: "DELETE", path: "posts/p1"}, 200},
		{"no match statement", call{who: "alice", method: "POST", path: "other/x", body: map[string]any{}}, 403},
	}
	var last float64
	for _, s := range steps {
		if s.c.method == "GET" || s.c.method == "DELETE" {
			// Reads and get() lookups go to the projection: wait for the writes.
			if _, out := f.do(t, call{who: "root", method: "GET", path: fmt.Sprintf("users/root?minVersion=%d", int64(last))}); out == nil {
				t.Fatal("no response")
			}
			if s.c.method == "GET" {
				s.c.path += fmt.Sprintf("?minVersion=%d", int64(last))
			}
		}
		st, out := f.do(t, s.c)
		if st != s.want {
			t.Fatalf("%s: status %d, want %d: %v", s.name, st, s.want, out)
		}
		if v, ok := out["version"].(float64); ok && v > last {
			last = v
		}
	}
}

func TestFirestoreRulesetQuery(t *testing.T) {
	f := setupFirestore(t)
	var last float64
	for _, p := range []struct {
		id, owner string
		pub       bool
	}{{"a", "alice", true}, {"b", "alice", false}, {"c", "bob", false}} {
		st, out := f.do(t, call{who: p.owner, method: "POST", path: "posts/" + p.id, body: map[string]any{"owner": p.owner, "published": p.pub}})
		if st != 201 {
			t.Fatalf("%d %v", st, out)
		}
		last = out["version"].(float64)
	}
	st, out := f.query(t, "bob", map[string]any{"collection": "posts", "minVersion": last, "limit": 10})
	if st != 200 {
		t.Fatalf("%d %v", st, out)
	}
	if got := docPaths(out); got != "posts/a,posts/c" {
		t.Errorf("bob sees %s, want posts/a,posts/c", got)
	}
}

func TestVisibleMask(t *testing.T) {
	got := visibleMask([]any{"published", "_fstypes", "_fstypes.published", "title"})
	if fmt.Sprint(got) != "[published title]" {
		t.Errorf("mask = %v", got)
	}
}
