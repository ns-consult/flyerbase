package rules

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/share"
)

func shares(t testing.TB, js string) *share.Set {
	t.Helper()
	s, err := share.Parse([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const postsShare = `[{"name": "posts-for-shop", "collection": "posts",
  "to": [{"project": "shop", "env": "prod", "issuer": "https://auth.example"},
         {"project": "partner", "env": "dev", "issuer": "https://auth.partner.example"}],
  "principals": ["user", "workload"],
  "type": "Post",
  "when": "resource.visibility == \"private\"",
  "expires": "2030-01-01T00:00:00Z"}]`

func sharedEngine(t *testing.T, js string) *Engine {
	t.Helper()
	rs, err := LoadDir("testdata/ruleset", WithShares(shares(t, js)))
	if err != nil {
		t.Fatal(err)
	}
	e := New(rs)
	e.Loader = fixtureLoader(t)
	return e
}

func sharedRef(project, env, kind, id string) Ref {
	return Ref{Type: SharedPrincipalType, ID: project + "/" + env + "/" + kind + "/" + id,
		Properties: map[string]any{"project": project, "env": env, "kind": kind}}
}

func TestSharePermit(t *testing.T) {
	e := sharedEngine(t, postsShare)
	ctx := context.Background()
	post := func(coll string, visibility string, published bool) Ref {
		return Ref{Type: "Post", ID: "p9", Parents: []Ref{{Type: "Collection", ID: coll}}, Properties: map[string]any{
			"owner": "alice", "visibility": visibility, "published": published, "readers": []any{},
		}}
	}
	private := post("posts", "private", false)
	for _, c := range []struct {
		name    string
		subject Ref
		action  string
		res     Ref
		ctx     map[string]any
		allow   bool
	}{
		{"shared user reads a private post", sharedRef("shop", "prod", "user", "alice"), "get", private, nil, true},
		{"second grantee", sharedRef("partner", "dev", "user", "x"), "get", private, nil, true},
		{"shared workload lists", sharedRef("shop", "prod", "workload", "sync"), "list", private, map[string]any{"limit": 10}, true},
		{"agent not listed", sharedRef("shop", "prod", "agent", "bot"), "get", private, nil, false},
		{"other env", sharedRef("shop", "staging", "user", "alice"), "get", private, nil, false},
		{"other project", sharedRef("evil", "prod", "user", "alice"), "get", private, nil, false},
		{"other collection", sharedRef("shop", "prod", "user", "alice"), "get", post("archive", "private", false), nil, false},
		{"when fails", sharedRef("shop", "prod", "user", "alice"), "get", post("posts", "friends", false), nil, false},
		// The owner's forbids still apply: the page cap.
		{"forbid still applies", sharedRef("shop", "prod", "user", "alice"), "list", private, map[string]any{"limit": 500}, false},
		// The prefixed id is not the owner, and B's alice is not A's alice.
		{"not the owner", sharedRef("shop", "prod", "user", "alice"), "get", post("posts", "friends", false), nil, false},
		// The owner's rules that admit anyone, such as public reads, admit
		// shared callers too, as they admit guests.
		{"public read", sharedRef("evil", "prod", "user", "x"), "get", post("archive", "public", true), nil, true},
	} {
		d, err := e.Evaluate(ctx, Request{Subject: c.subject, Action: c.action, Resource: c.res, Context: c.ctx})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if d.Allow != c.allow {
			t.Errorf("%s: allow = %v (reasons %v), want %v", c.name, d.Allow, d.Reasons, c.allow)
		}
		if c.allow && c.name != "public read" && (len(d.Reasons) != 1 || d.Reasons[0] != "share:posts-for-shop") {
			t.Errorf("%s: reasons %v, want the share", c.name, d.Reasons)
		}
	}
	// Writes are never granted by a share.
	d, err := e.Evaluate(ctx, Request{Subject: sharedRef("shop", "prod", "user", "alice"), Action: "update", Resource: private})
	if err == nil && d.Allow {
		t.Error("a share granted an update")
	}
}

func TestShareExpires(t *testing.T) {
	e := sharedEngine(t, strings.Replace(postsShare, "2030-01-01T00:00:00Z", "2020-01-01T00:00:00Z", 1))
	d, err := e.Evaluate(context.Background(), Request{Subject: sharedRef("shop", "prod", "user", "alice"), Action: "get",
		Resource: Ref{Type: "Post", ID: "p9", Parents: []Ref{{Type: "Collection", ID: "posts"}}, Properties: map[string]any{
			"owner": "alice", "visibility": "private", "published": false, "readers": []any{}}}})
	if err != nil || d.Allow {
		t.Fatalf("expired share: %+v %v", d, err)
	}
}

func TestSharePlan(t *testing.T) {
	e := sharedEngine(t, postsShare)
	p, err := e.Plan(context.Background(), PlanRequest{Subject: sharedRef("shop", "prod", "user", "alice"), Action: "list",
		ResourceType: "Post", Context: map[string]any{"limit": 20}, Parents: []Ref{{Type: "Collection", ID: "posts"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Outcome != PlanConditional || !strings.Contains(ids(p.Permits), "share:posts-for-shop") {
		t.Fatalf("%+v", p)
	}
	for _, r := range p.Permits {
		if r.PolicyID == "share:posts-for-shop" && !strings.Contains(r.Cedar, "visibility") {
			t.Errorf("residual should test visibility: %s", r.Cedar)
		}
	}
	// Another project gets only what the owner's rules give anyone.
	p, err = e.Plan(context.Background(), PlanRequest{Subject: sharedRef("evil", "prod", "user", "x"), Action: "list",
		ResourceType: "Post", Context: map[string]any{"limit": 20}, Parents: []Ref{{Type: "Collection", ID: "posts"}}})
	if err != nil || strings.Contains(ids(p.Permits), "share:") {
		t.Fatalf("other project plan: %+v %v", p, err)
	}
}

func TestShareRevision(t *testing.T) {
	plain, err := LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	a, err := LoadDir("testdata/ruleset", WithShares(shares(t, postsShare)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadDir("testdata/ruleset", WithShares(shares(t, strings.Replace(postsShare, "private", "friends", 1))))
	if err != nil {
		t.Fatal(err)
	}
	if a.Revision == plain.Revision || a.Revision == b.Revision {
		t.Fatalf("revisions %s %s %s must differ", plain.Revision, a.Revision, b.Revision)
	}
	empty, err := LoadDir("testdata/ruleset", WithShares(&share.Set{}))
	if err != nil || empty.Revision != plain.Revision {
		t.Fatalf("no shares changes nothing: %v %v", empty, err)
	}
}

func TestShareRefused(t *testing.T) {
	for name, js := range map[string]string{
		"unknown field": `[{"name": "a", "collection": "posts", "type": "Post", "when": "resource.nope == 1", "to": [{"project": "b", "env": "dev", "issuer": "https://a"}]}]`,
		"two policies":  `[{"name": "a", "collection": "posts", "type": "Post", "when": "true }; permit (principal, action, resource) when { true", "to": [{"project": "b", "env": "dev", "issuer": "https://a"}]}]`,
		"unknown type":  `[{"name": "a", "collection": "posts", "type": "Nope", "to": [{"project": "b", "env": "dev", "issuer": "https://a"}]}]`,
		"not cedar":     `[{"name": "a", "collection": "posts", "type": "Post", "when": "resource.visibility ==", "to": [{"project": "b", "env": "dev", "issuer": "https://a"}]}]`,
	} {
		if _, err := LoadDir("testdata/ruleset", WithShares(shares(t, js))); !errors.Is(err, ErrInvalidRuleSet) {
			t.Errorf("%s: err = %v, want ErrInvalidRuleSet", name, err)
		}
	}
}
