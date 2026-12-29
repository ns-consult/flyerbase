package firestore

import (
	"context"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func user(uid string, token map[string]any) rules.Ref {
	props := map[string]any{"uid": uid, "roles": []any{}, "emailVerified": true}
	if token != nil {
		props["token"] = token
	}
	return rules.Ref{Type: "User", ID: "fb-" + uid, Properties: props}
}

var guest = rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}

// TestEvaluate checks translated rules against what Firestore decides for
// the same requests.
func TestEvaluate(t *testing.T) {
	res, rs, _ := translateFile(t, "app.rules")
	m := res.Manifest
	eng := rules.New(rs)
	coll := func(c string) []types.EntityUID {
		return []types.EntityUID{types.NewEntityUID("Collection", types.String(c))}
	}
	eng.Loader = rules.MapLoader{
		types.NewEntityUID("Users", "admin"): {Attrs: map[string]any{"role": "admin"}, Parents: coll("users")},
		types.NewEntityUID("Users", "alice"): {Attrs: map[string]any{"role": "member"}, Parents: coll("users")},
		types.NewEntityUID("Projects", "p1"): {Attrs: map[string]any{"members": []any{"alice"}}, Parents: coll("projects")},
	}
	alice, bob, admin := user("alice", nil), user("bob", nil), user("admin", nil)
	post := func(owner string, published bool) map[string]any {
		return map[string]any{"owner": owner, "published": published, "title": "t", "tags": []any{}}
	}

	cases := []struct {
		name      string
		who       rules.Ref
		action    string
		path      string
		old, next map[string]any
		mask      []string
		want      bool
	}{
		{"signed-in reads a user", alice, "get", "users/bob", map[string]any{"name": "b"}, nil, nil, true},
		{"guest cannot read users", guest, "get", "users/bob", map[string]any{"name": "b"}, nil, nil, false},
		{"create own profile", alice, "create", "users/alice", nil, map[string]any{"name": "A", "role": "member"}, nil, true},
		{"create someone else's", bob, "create", "users/alice", nil, map[string]any{"name": "A", "role": "member"}, nil, false},
		{"create as admin role", alice, "create", "users/alice", nil, map[string]any{"name": "A", "role": "admin"}, nil, false},
		{"create with extra key", alice, "create", "users/alice", nil, map[string]any{"name": "A", "role": "member", "x": 1}, nil, false},
		// Value types live in the Data API's type map (ADR-0016), not in the
		// document, so a field named like the old sidecar is a key like any other.
		{"no field is hidden from keys", alice, "create", "users/alice", nil, map[string]any{"name": "A", "role": "member", "_fstypes": map[string]any{}}, nil, false},
		{"update name", alice, "update", "users/alice", map[string]any{"name": "A", "role": "member"}, map[string]any{"name": "B", "role": "member"}, []string{"name"}, true},
		{"update role", alice, "update", "users/alice", map[string]any{"name": "A", "role": "member"}, map[string]any{"name": "A", "role": "admin"}, []string{"role"}, false},
		{"admin deletes a user", admin, "delete", "users/bob", map[string]any{"name": "b"}, nil, nil, true},
		{"member cannot delete", alice, "delete", "users/bob", map[string]any{"name": "b"}, nil, nil, false},
		{"own notes", alice, "get", "users/alice/notes/n1", map[string]any{"text": "x"}, nil, nil, true},
		{"someone else's notes", bob, "get", "users/alice/notes/n1", map[string]any{"text": "x"}, nil, nil, false},
		{"guest reads published post", guest, "get", "posts/p1", post("bob", true), nil, nil, true},
		{"guest cannot read draft", guest, "get", "posts/p1", post("bob", false), nil, nil, false},
		{"owner reads draft", bob, "get", "posts/p1", post("bob", false), nil, nil, true},
		{"admin reads draft", admin, "get", "posts/p1", post("bob", false), nil, nil, true},
		{"other cannot read draft", alice, "get", "posts/p1", post("bob", false), nil, nil, false},
		{"create post", alice, "create", "posts/p2", nil, post("alice", false), nil, true},
		{"create post for someone else", alice, "create", "posts/p2", nil, post("bob", false), nil, false},
		{"create post with numeric title", alice, "create", "posts/p2", nil, map[string]any{"owner": "alice", "title": 3.0, "tags": []any{}}, nil, false},
		{"create draft-tagged post", alice, "create", "posts/p2", nil, map[string]any{"owner": "alice", "title": "t", "tags": []any{"draft"}}, nil, false},
		{"owner keeps owner on update", bob, "update", "posts/p1", post("bob", false), post("bob", true), []string{"published"}, true},
		{"owner cannot give post away", bob, "update", "posts/p1", post("bob", false), post("alice", false), []string{"owner"}, false},
		{"project member reads task", alice, "get", "projects/p1/tasks/t1", map[string]any{}, nil, nil, true},
		{"non-member cannot read task", bob, "get", "projects/p1/tasks/t1", map[string]any{}, nil, nil, false},
		{"verified example.com user adds a task", user("carol", map[string]any{"email": "carol@example.com", "email_verified": true}), "create", "projects/p1/tasks/t2", nil, map[string]any{}, nil, true},
		{"other domain cannot add a task", user("dan", map[string]any{"email": "dan@example.org", "email_verified": true}), "create", "projects/p1/tasks/t2", nil, map[string]any{}, nil, false},
		{"no task in a missing project", user("carol", map[string]any{"email": "carol@example.com", "email_verified": true}), "create", "projects/nope/tasks/t2", nil, map[string]any{}, nil, false},
		{"guest reads public subtree", guest, "get", "public/a/b/c", map[string]any{}, nil, nil, true},
		{"admin reads anything", admin, "get", "misc/x", map[string]any{}, nil, nil, true},
		{"member cannot read misc", alice, "get", "misc/x", map[string]any{}, nil, nil, false},
		{"admin small write anywhere", admin, "create", "misc/y", nil, map[string]any{"a": 1, "b": 2}, nil, true},
		{"admin large write anywhere", admin, "create", "misc/y", nil, map[string]any{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6, "g": 7, "h": 8, "i": 9, "j": 10}, nil, false},
		{"workloads bypass rules", rules.Ref{Type: "Workload", ID: "fn", Properties: map[string]any{}}, "delete", "misc/x", map[string]any{}, nil, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			uid, _ := c.who.Properties["uid"].(string)
			token, _ := c.who.Properties["token"].(map[string]any)
			res, rctx, err := m.Request(Op{Path: c.path, Old: c.old, Next: c.next, UID: uid, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			if c.mask != nil {
				m := make([]any, len(c.mask))
				for i, f := range c.mask {
					m[i] = f
				}
				rctx["updateMask"] = m
			}
			d, err := eng.Evaluate(context.Background(), rules.Request{Subject: c.who, Action: c.action, Resource: res, Context: rctx})
			if err != nil {
				t.Fatal(err)
			}
			if d.Allow != c.want {
				t.Errorf("allow = %v, want %v (reasons %v, errors %v, resource %+v, context %v)", d.Allow, c.want, d.Reasons, d.Errors, res, rctx)
			}
		})
	}
}

// TestPlanList checks that a list rule becomes a query filter.
func TestPlanList(t *testing.T) {
	res, rs, _ := translateFile(t, "app.rules")
	eng := rules.New(rs)
	typ, rctx, err := res.Manifest.List("posts", "")
	if err != nil {
		t.Fatal(err)
	}
	rctx["limit"] = 20
	p, err := eng.Plan(context.Background(), rules.PlanRequest{Subject: guest, Action: "list", ResourceType: typ, Context: rctx,
		Parents: []rules.Ref{{Type: "Collection", ID: "posts"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Outcome != rules.PlanConditional || len(p.Permits) != 1 || p.Permits[0].Filter == nil {
		t.Fatalf("plan = %+v", p)
	}
	if f := p.Permits[0].Filter; len(f.And) != 2 || f.And[1].Field != "published" || f.And[1].Op != "==" {
		t.Errorf("filter = %+v", f)
	}

	typ, rctx, err = res.Manifest.List("users/alice/notes", "alice")
	if err != nil || typ != "Users_Notes" {
		t.Fatal(typ, err)
	}
	p, err = eng.Plan(context.Background(), rules.PlanRequest{Subject: user("alice", nil), Action: "list", ResourceType: typ, Context: rctx,
		Parents: []rules.Ref{{Type: "Collection", ID: "users"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Outcome != rules.PlanAllowAll {
		t.Errorf("own notes: plan = %+v", p)
	}
}
