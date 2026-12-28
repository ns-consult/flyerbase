package firestore

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Joined document fields or claims passed through a function or let work even
// when none of the parts is a string literal or already typed as a string.
func TestMadeIDsFunctionAndLetWithoutLiterals(t *testing.T) {
	src := madeIDsHead + `
function pair(a, b) { return a + b; }
match /fn/{id} {
  allow create: if id == pair(request.resource.data.a, request.resource.data.b);
}
match /letdoc/{id} {
  function ok() {
    let k = request.resource.data.a + request.resource.data.b;
    return id == k;
  }
  allow create: if ok();
}
match /letclaim/{id} {
  function ok() {
    let k = request.auth.token.a + request.auth.token.b;
    return id == k;
  }
  allow create: if ok();
}
match /nested/{id} {
  function ok() {
    let ab = request.resource.data.a + request.resource.data.b;
    return id == ab + '-' + request.resource.data.c;
  }
  allow create: if ok();
}
  }
}
`
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if len(res.Report.Issues) > 0 {
		t.Errorf("unexpected report issues: %+v", res.Report.Issues)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	manifest, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)

	eval := func(path string, next, token map[string]any) bool {
		t.Helper()
		r, rctx, err := manifest.Request(Op{Path: path, Next: next, UID: "alice", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{
			Subject:  user("alice", token),
			Action:   "create",
			Resource: r,
			Context:  rctx,
		})
		if err != nil {
			t.Fatalf("create %s: %v", path, err)
		}
		return d.Allow
	}

	doc := map[string]any{"a": "foo", "b": "bar", "c": "baz"}
	bad := map[string]any{"a": "foo", "b": 7, "c": "baz"}
	tok := map[string]any{"a": "org", "b": "team"}

	for _, tc := range []struct {
		name  string
		path  string
		next  map[string]any
		token map[string]any
		want  bool
	}{
		{"fn matching", "fn/foobar", doc, nil, true},
		{"fn mismatch", "fn/barfoo", doc, nil, false},
		{"fn non-string", "fn/foo7", bad, nil, false},
		{"let doc matching", "letdoc/foobar", doc, nil, true},
		{"let doc mismatch", "letdoc/other", doc, nil, false},
		{"let doc non-string", "letdoc/foo7", bad, nil, false},
		{"let claim matching", "letclaim/orgteam", nil, tok, true},
		{"let claim mismatch", "letclaim/other", nil, tok, false},
		{"let claim missing", "letclaim/org", nil, map[string]any{"a": "org"}, false},
		{"nested let matching", "nested/foobar-baz", doc, nil, true},
		{"nested let mismatch", "nested/foo-bar-baz", doc, nil, false},
		{"nested let non-string", "nested/foo7-baz", bad, nil, false},
	} {
		if got := eval(tc.path, tc.next, tc.token); got != tc.want {
			t.Errorf("%s (%s): allowed=%v, want %v", tc.name, tc.path, got, tc.want)
		}
	}
}
