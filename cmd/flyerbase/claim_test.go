package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func claimReplayWriteFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func claimReplayJSONL(t *testing.T, rows ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestClaimRulesReplay verifies that flyerbase rules replay decides claims of
// another form the same way as the Data API, including owner fallback with ||,
// mixed lists, non-list in/!in, claim ==/!= literals, nested claims, and
// failing closed on map claims with in.
func TestClaimRulesReplay(t *testing.T) {
	perm := fmt.Sprintf("orders:view:%d", rand.IntN(9000)+1000)
	otherPerm := fmt.Sprintf("orders:edit:%d", rand.IntN(9000)+1000)
	roleBlocked := fmt.Sprintf("blocked-%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)
	otherUID := fmt.Sprintf("other-%d", rand.IntN(9000)+1000)

	rulesText := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orders/{id} {
      allow get: if request.auth.uid == resource.data.owner
                 || '%s' in request.auth.token.permissions;
      allow update: if request.auth.token.permissions.hasOnly(['%s']);
      allow delete: if !('%s' in request.auth.token.permissions);
    }
    match /sized/{id} {
      allow get: if request.auth.token.permissions.size() > 0;
    }
    match /roles/{id} {
      allow get: if request.auth.token.role != '%s';
      allow create: if request.auth.token.role == '%s';
    }
    match /nested/{id} {
      allow get: if request.auth.uid == resource.data.owner
                 || request.auth.token.org.level > 2;
    }
  }
}
`, perm, perm, perm, roleBlocked, roleBlocked)

	rulesDir := filepath.Join(t.TempDir(), "rules")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", rulesDir, claimReplayWriteFile(t, "firestore.rules", rulesText)}, &out, &errOut); err != nil {
		t.Fatalf("rules import failed: %v\n%s%s", err, &out, &errOut)
	}

	const at = "2026-07-01T12:00:00Z"
	docs := map[string]any{
		"orders/o1": map[string]any{"owner": uid, "note": "v1"},
		"sized/s1":  map[string]any{"ok": true},
		"roles/r1":  map[string]any{"ok": true},
		"nested/n1": map[string]any{"owner": uid},
	}
	user := func(id string, claims map[string]any) map[string]any {
		u := map[string]any{"uid": id}
		if claims != nil {
			u["claims"] = claims
		}
		return u
	}

	cases := []map[string]any{
		// Owner allowed via || despite wrong-form permissions (text, number, map, null).
		{"id": "owner-text-perm", "auth": user(uid, map[string]any{"permissions": perm}), "documents": docs, "get": "orders/o1"},
		{"id": "owner-num-perm", "auth": user(uid, map[string]any{"permissions": 7}), "documents": docs, "get": "orders/o1"},
		{"id": "owner-map-perm", "auth": user(uid, map[string]any{"permissions": map[string]any{perm: 1}}), "documents": docs, "get": "orders/o1"},
		{"id": "owner-null-perm", "auth": user(uid, map[string]any{"permissions": nil}), "documents": docs, "get": "orders/o1"},
		// Mixed list: in yes, hasOnly no, size() > 0 yes.
		{"id": "mixed-in-yes", "auth": user(otherUID, map[string]any{"permissions": []any{perm, 7}}), "documents": docs, "get": "orders/o1"},
		{"id": "mixed-hasonly-no", "auth": user(otherUID, map[string]any{"permissions": []any{perm, 7}}), "documents": docs, "writes": []any{map[string]any{"update": "orders/o1", "data": map[string]any{"note": "v2"}}}},
		{"id": "mixed-size-yes", "auth": user(otherUID, map[string]any{"permissions": []any{perm, 7}}), "documents": docs, "get": "sized/s1"},
		// Non-list with in and !in: both say no.
		{"id": "nonlist-in-no", "auth": user(otherUID, map[string]any{"permissions": perm}), "documents": docs, "get": "orders/o1"},
		{"id": "nonlist-notin-no", "auth": user(otherUID, map[string]any{"permissions": perm}), "documents": docs, "writes": []any{map[string]any{"delete": "orders/o1"}}},
		{"id": "list-without-notin-yes", "auth": user(otherUID, map[string]any{"permissions": []any{otherPerm, 7}}), "documents": docs, "writes": []any{map[string]any{"delete": "orders/o1"}}},
		// claim == 'x' is no for number, claim != 'x' is yes for number, both no when missing.
		{"id": "role-num-neq-yes", "auth": user(otherUID, map[string]any{"role": 42}), "documents": docs, "get": "roles/r1"},
		{"id": "role-num-eq-no", "auth": user(otherUID, map[string]any{"role": 42}), "documents": docs, "writes": []any{map[string]any{"create": "roles/r2", "data": map[string]any{"ok": true}}}},
		{"id": "role-missing-neq-no", "auth": user(otherUID, map[string]any{}), "documents": docs, "get": "roles/r1"},
		// Nested claim wrong form isolated from || branch.
		{"id": "nested-wrong-owner-yes", "auth": user(uid, map[string]any{"org": map[string]any{"level": "high"}}), "documents": docs, "get": "nested/n1"},
		{"id": "nested-nonmap-owner-yes", "auth": user(uid, map[string]any{"org": 99}), "documents": docs, "get": "nested/n1"},
		{"id": "nested-wrong-other-no", "auth": user(otherUID, map[string]any{"org": map[string]any{"level": "high"}}), "documents": docs, "get": "nested/n1"},
		// Map claim with in finds a key among the map's keys, as in Firestore.
		{"id": "map-in-key-yes", "auth": user(otherUID, map[string]any{"permissions": map[string]any{perm: true}}), "documents": docs, "get": "orders/o1"},
		{"id": "map-in-other-no", "auth": user(otherUID, map[string]any{"permissions": map[string]any{otherPerm: true}}), "documents": docs, "get": "orders/o1"},
	}

	answers := []map[string]any{
		{"id": "owner-text-perm", "allowed": true, "at": at},
		{"id": "owner-num-perm", "allowed": true, "at": at},
		{"id": "owner-map-perm", "allowed": true, "at": at},
		{"id": "owner-null-perm", "allowed": true, "at": at},
		{"id": "mixed-in-yes", "allowed": true, "at": at},
		{"id": "mixed-hasonly-no", "allowed": false, "at": at},
		{"id": "mixed-size-yes", "allowed": true, "at": at},
		{"id": "nonlist-in-no", "allowed": false, "at": at},
		{"id": "nonlist-notin-no", "allowed": false, "at": at},
		{"id": "list-without-notin-yes", "allowed": true, "at": at},
		{"id": "role-num-neq-yes", "allowed": true, "at": at},
		{"id": "role-num-eq-no", "allowed": false, "at": at},
		{"id": "role-missing-neq-no", "allowed": false, "at": at},
		{"id": "nested-wrong-owner-yes", "allowed": true, "at": at},
		{"id": "nested-nonmap-owner-yes", "allowed": true, "at": at},
		{"id": "nested-wrong-other-no", "allowed": false, "at": at},
		// Map claim key membership matches Firestore.
		{"id": "map-in-key-yes", "allowed": true, "at": at},
		{"id": "map-in-other-no", "allowed": false, "at": at},
	}

	casesFile := claimReplayWriteFile(t, "cases.jsonl", claimReplayJSONL(t, cases...))
	answersFile := claimReplayWriteFile(t, "answers.jsonl", claimReplayJSONL(t, answers...))

	out.Reset()
	errOut.Reset()
	err := rulesCmd([]string{"replay", "-cases", casesFile, "-firestore", answersFile, "-strict", "-json", rulesDir}, &out, &errOut)
	if err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	var report struct {
		Cases int `json:"cases"`
		Agree int `json:"agree"`
		Rest  []struct {
			ID   string `json:"id"`
			Says string `json:"says"`
		} `json:"rest"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode replay json: %v\n%s", err, out.String())
	}
	if report.Cases != len(cases) || report.Agree != len(cases) || len(report.Rest) != 0 {
		t.Fatalf("replay mismatch: got %+v", report)
	}
}
