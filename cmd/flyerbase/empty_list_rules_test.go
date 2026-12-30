package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func emptyListCLILoad(t *testing.T, dir string) (*firestore.Manifest, *rules.Engine) {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir(%s): %v", dir, err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("firestore.LoadManifest(%s): %v", dir, err)
	}
	return m, rules.New(rs)
}

func emptyListCLIEval(t *testing.T, m *firestore.Manifest, eng *rules.Engine, who rules.Ref, action string, op firestore.Op) bool {
	t.Helper()
	if who.Type == "User" && op.UID == "" {
		op.UID, _ = who.Properties["uid"].(string)
	}
	ref, rctx, err := m.Request(op)
	if err != nil {
		t.Fatalf("Manifest.Request(%s): %v", op.Path, err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
		Subject:  who,
		Action:   action,
		Resource: ref,
		Context:  rctx,
	})
	if rules.IsBadInput(err) {
		return false
	}
	if err != nil {
		t.Fatalf("Evaluate(%s, %s): %v", action, op.Path, err)
	}
	return d.Allow
}

// TestEmptyListCLIImportAndCheck checks that `flyerbase rules import` imports
// rules using empty lists and rules files containing a single rule that cannot
// validate without failing the import, writes the other rules and a report
// naming the bad line, and produces a ruleset accepted by `flyerbase rules check`
// whose written policies evaluate to the expected allow/deny answers.
func TestEmptyListCLIImportAndCheck(t *testing.T) {
	alice := rules.Ref{
		Type:       "User",
		ID:         "fb-alice",
		Properties: map[string]any{"uid": "alice", "roles": []any{}, "emailVerified": true},
	}
	guest := rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}

	// 1. Rules file with empty lists in get(), hasOnly/hasAll/hasAny, in, ==, !=.
	goodSrc := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /rooms/{id} {
      allow get: if request.auth.uid in resource.data.get('members', []);
      allow list: if resource.data.get('members', []).size() == 0;
    }
    match /items/{id} {
      allow get: if resource.data.tags == [] || resource.data.tags != [];
      allow create: if request.resource.data.tags.hasOnly([]) && request.resource.data.keys().hasAll([]) && !request.resource.data.keys().hasAny([]);
      allow delete: if !(request.auth.uid in []);
    }
  }
}
`
	tmp := t.TempDir()
	goodFile := filepath.Join(tmp, "good.rules")
	goodOut := filepath.Join(tmp, "good-out")
	if err := os.WriteFile(goodFile, []byte(goodSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", goodOut, goodFile}, &out, &errBuf); err != nil {
		t.Fatalf("rules import good.rules failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "100%") {
		t.Errorf("expected 100%% coverage in report:\n%s", out.String())
	}
	out.Reset()
	errBuf.Reset()
	if err := rulesCmd([]string{"check", goodOut}, &out, &errBuf); err != nil {
		t.Fatalf("rules check good-out failed: %v\nstderr:\n%s", err, errBuf.String())
	}
	goodManifest, goodEng := emptyListCLILoad(t, goodOut)
	if !emptyListCLIEval(t, goodManifest, goodEng, alice, "get", firestore.Op{Path: "rooms/r1", Old: map[string]any{"members": []any{"alice"}}}) {
		t.Error("good-out rooms get with matching member: got false, want true")
	}
	if emptyListCLIEval(t, goodManifest, goodEng, alice, "get", firestore.Op{Path: "rooms/r1", Old: map[string]any{}}) {
		t.Error("good-out rooms get with missing members: got true, want false")
	}
	if emptyListCLIEval(t, goodManifest, goodEng, alice, "get", firestore.Op{Path: "rooms/r1", Old: map[string]any{"members": nil}}) {
		t.Error("good-out rooms get with nil members: got true, want false")
	}
	if !emptyListCLIEval(t, goodManifest, goodEng, alice, "get", firestore.Op{Path: "items/i1", Old: map[string]any{"tags": []any{}}}) {
		t.Error("good-out items get with empty tags: got false, want true")
	}
	if emptyListCLIEval(t, goodManifest, goodEng, alice, "get", firestore.Op{Path: "items/i1", Old: map[string]any{}}) {
		t.Error("good-out items get with missing tags: got true, want false")
	}
	if !emptyListCLIEval(t, goodManifest, goodEng, alice, "create", firestore.Op{Path: "items/i1", Next: map[string]any{"tags": []any{}}}) {
		t.Error("good-out items create with empty tags: got false, want true")
	}
	if emptyListCLIEval(t, goodManifest, goodEng, alice, "create", firestore.Op{Path: "items/i1", Next: map[string]any{"tags": []any{"a"}}}) {
		t.Error("good-out items create with non-empty tags: got true, want false")
	}
	if !emptyListCLIEval(t, goodManifest, goodEng, alice, "delete", firestore.Op{Path: "items/i1"}) {
		t.Error("good-out items delete as signed-in user: got false, want true")
	}
	if emptyListCLIEval(t, goodManifest, goodEng, guest, "delete", firestore.Op{Path: "items/i1"}) {
		t.Error("good-out items delete as guest: got true, want false")
	}

	// 2. Rules file mixing valid rules with two rules that cannot validate (lines 6 and 9).
	mixedSrc := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /rooms/{id} {
      allow get: if request.auth.uid in resource.data.get('members', []);
      allow create: if request.resource.data.a in [[], ['x']];
    }
    match /badtype/{id} {
      allow get: if resource.data.m2.other == 'z' && resource.data.get('m1', resource.data.m2).k == 'v';
      allow delete: if resource.data.owner == request.auth.uid;
    }
  }
}
`
	mixedFile := filepath.Join(tmp, "mixed.rules")
	mixedOut := filepath.Join(tmp, "mixed-out")
	if err := os.WriteFile(mixedFile, []byte(mixedSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if err := rulesCmd([]string{"import", "-out", mixedOut, mixedFile}, &out, &errBuf); err != nil {
		t.Fatalf("rules import mixed.rules failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errBuf.String())
	}
	rep := out.String()
	for _, wantLine := range []string{"| 6 |", "| 9 |"} {
		if !strings.Contains(rep, wantLine) {
			t.Errorf("report should name failing line %s:\n%s", wantLine, rep)
		}
	}
	out.Reset()
	errBuf.Reset()
	if err := rulesCmd([]string{"check", mixedOut}, &out, &errBuf); err != nil {
		t.Fatalf("rules check mixed-out failed: %v\nstderr:\n%s", err, errBuf.String())
	}
	mixedManifest, mixedEng := emptyListCLILoad(t, mixedOut)
	if !emptyListCLIEval(t, mixedManifest, mixedEng, alice, "get", firestore.Op{Path: "rooms/r1", Old: map[string]any{"members": []any{"alice"}}}) {
		t.Error("mixed-out rooms get with matching member: got false, want true")
	}
	if emptyListCLIEval(t, mixedManifest, mixedEng, alice, "get", firestore.Op{Path: "rooms/r1", Old: map[string]any{}}) {
		t.Error("mixed-out rooms get with missing members: got true, want false")
	}
	if emptyListCLIEval(t, mixedManifest, mixedEng, alice, "create", firestore.Op{Path: "rooms/r1", Next: map[string]any{"a": []any{}}}) {
		t.Error("mixed-out dropped rooms create rule: got true, want false")
	}
	if emptyListCLIEval(t, mixedManifest, mixedEng, alice, "get", firestore.Op{Path: "badtype/b1", Old: map[string]any{"m2": map[string]any{"other": "z", "k": "v"}}}) {
		t.Error("mixed-out dropped badtype get rule: got true, want false")
	}
	if !emptyListCLIEval(t, mixedManifest, mixedEng, alice, "delete", firestore.Op{Path: "badtype/b1", Old: map[string]any{"owner": "alice"}}) {
		t.Error("mixed-out badtype delete as owner: got false, want true")
	}
	if emptyListCLIEval(t, mixedManifest, mixedEng, alice, "delete", firestore.Op{Path: "badtype/b1", Old: map[string]any{"owner": "bob"}}) {
		t.Error("mixed-out badtype delete as non-owner: got true, want false")
	}
}
