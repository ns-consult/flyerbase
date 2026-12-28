package firestore

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestLookupOfTheDocumentBeingCreated: exists() and get() of the document
// that a create makes see it as missing, as in Firestore, although its
// resource is in the request.
func TestLookupOfTheDocumentBeingCreated(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore { match /databases/{database}/documents {
  match /a/{id} {
    allow create: if exists(/databases/$(database)/documents/a/$(id)) || get(/databases/$(database)/documents/a/$(id)).data.x == 1;
    allow update: if exists(/databases/$(database)/documents/a/$(id)) && get(/databases/$(database)/documents/a/$(id)).data.x == 1;
  }
  match /b/{id} { allow create: if !exists(/databases/$(database)/documents/b/$(id)); }
}}`, DefaultOptions())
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
	eng := rules.New(rs)
	who := user("u", nil)
	for _, c := range []struct {
		name, action, path string
		old, next          map[string]any
		want               bool
	}{
		{"create is not allowed by exists() of itself", "create", "a/1", nil, map[string]any{"x": 1}, false},
		{"update sees the stored document", "update", "a/1", map[string]any{"x": 1}, map[string]any{"x": 2}, true},
		{"update sees the stored field", "update", "a/1", map[string]any{"x": 3}, map[string]any{"x": 1}, false},
		{"create where !exists() of itself", "create", "b/1", nil, map[string]any{}, true},
	} {
		ref, ctx, err := res.Manifest.Request(Op{Path: c.path, Old: c.old, Next: c.next, UID: "u"})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: who, Action: c.action, Resource: ref, Context: ctx})
		if err != nil {
			t.Fatal(err)
		}
		if d.Allow != c.want {
			t.Errorf("%s: allow = %v, want %v", c.name, d.Allow, c.want)
		}
	}
}

// TestCollectionsNamedLikeTypes: a collection whose type name the schema or
// Cedar already uses still loads.
func TestCollectionsNamedLikeTypes(t *testing.T) {
	for _, coll := range []string{"bool", "boolean", "long", "string", "set", "record", "entity", "extension", "user", "guest", "agent", "workload", "collection", "action", "datetime", "duration", "decimal", "ipaddr"} {
		res, err := Translate("rules_version = '2';\nservice cloud.firestore { match /databases/{database}/documents {\n  match /"+coll+"/{id} { allow get: if resource.data.x == 1; }\n}}", DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatalf("collection %s: %v", coll, err)
		}
		ref, ctx, err := res.Manifest.Request(Op{Path: coll + "/1", Old: map[string]any{"x": 1}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := rules.New(rs).Evaluate(t.Context(), rules.Request{Subject: guest, Action: "get", Resource: ref, Context: ctx})
		if err != nil || !d.Allow {
			t.Errorf("collection %s: allow = %v, %v", coll, d.Allow, err)
		}
	}
}
