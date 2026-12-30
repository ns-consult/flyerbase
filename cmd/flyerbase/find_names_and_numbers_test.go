package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func findNamesAndNumbersWriteFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func findNamesAndNumbersJSONL(t *testing.T, rows ...map[string]any) string {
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

// TestFindNamesAndNumbersCLIImportAndReplay runs `flyerbase rules import -min-coverage 100`
// and `flyerbase rules replay -strict -json` on rules checking mixed texts and
// whole numbers across claims, stored/new document fields, and get() documents.
func TestFindNamesAndNumbersCLIImportAndReplay(t *testing.T) {
	perm := fmt.Sprintf("orders:view:%d", rand.IntN(9000)+1000)
	code := rand.IntN(500) + 10
	codeStr := strconv.Itoa(code)
	owner := fmt.Sprintf("owner-%d", rand.IntN(9000)+1000)
	other := fmt.Sprintf("other-%d", rand.IntN(9000)+1000)

	rulesText := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orders/{id} {
      allow read: if '%[1]s' in request.auth.token.permissions
                  || %[2]d in request.auth.token.permissions
                  || request.auth.uid == resource.data.owner;
      allow update: if request.auth.token.permissions.hasAny(['%[1]s', %[2]d]);
      allow delete: if request.auth.token.permissions.hasOnly(['%[1]s', %[2]d]);
    }
    match /items/{id} {
      allow get: if resource.data.tags.hasAll(['%[1]s', %[2]d]);
      allow create: if request.resource.data.tags.hasAny(['%[1]s', %[2]d])
                    && request.resource.data.tags.hasOnly(['%[1]s', %[2]d]);
    }
    match /via_get/{id} {
      allow get: if '%[1]s' in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.permissions
                 || %[2]d in get(/databases/$(database)/documents/roles/$(request.auth.uid)).data.permissions;
    }
  }
}
`, perm, code)

	rulesDir := filepath.Join(t.TempDir(), "rules")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", rulesDir, findNamesAndNumbersWriteFile(t, "firestore.rules", rulesText)}, &out, &errOut); err != nil {
		t.Fatalf("rules import failed: %v\n%s%s", err, &out, &errOut)
	}

	const at = "2026-07-01T12:00:00Z"
	docs := map[string]any{
		"orders/o1":    map[string]any{"owner": owner, "note": "v1"},
		"items/both":   map[string]any{"tags": []any{perm, code, true}},
		"items/strnum": map[string]any{"tags": []any{perm, codeStr}},
		"via_get/g1":   map[string]any{"ok": true},
		"roles/" + other: map[string]any{
			"permissions": []any{code, nil},
		},
		"roles/" + owner: map[string]any{
			"permissions": map[string]any{perm: false},
		},
	}
	user := func(id string, claims map[string]any) map[string]any {
		u := map[string]any{"uid": id}
		if claims != nil {
			u["claims"] = claims
		}
		return u
	}

	cases := []map[string]any{
		{"id": "claim-name-yes", "auth": user(other, map[string]any{"permissions": []any{perm}}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-num-yes", "auth": user(other, map[string]any{"permissions": []any{code}}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-text-num-no", "auth": user(other, map[string]any{"permissions": []any{codeStr}}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-map-key-yes", "auth": user(other, map[string]any{"permissions": map[string]any{perm: nil}}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-map-num-no", "auth": user(other, map[string]any{"permissions": map[string]any{codeStr: true}}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-wrong-owner-yes", "auth": user(owner, map[string]any{"permissions": 999}), "documents": docs, "get": "orders/o1"},
		{"id": "claim-hasany-extra-yes", "auth": user(other, map[string]any{"permissions": []any{code, true}}), "documents": docs,
			"writes": []any{map[string]any{"update": "orders/o1", "data": map[string]any{"note": "v2"}}}},
		{"id": "claim-hasonly-extra-no", "auth": user(other, map[string]any{"permissions": []any{perm, code, true}}), "documents": docs,
			"writes": []any{map[string]any{"delete": "orders/o1"}}},
		{"id": "claim-hasonly-empty-yes", "auth": user(other, map[string]any{"permissions": []any{}}), "documents": docs,
			"writes": []any{map[string]any{"delete": "orders/o1"}}},
		{"id": "doc-old-hasall-yes", "auth": user(other, nil), "documents": docs, "get": "items/both"},
		{"id": "doc-old-hasall-textnum-no", "auth": user(other, nil), "documents": docs, "get": "items/strnum"},
		{"id": "doc-new-mixed-yes", "auth": user(other, nil), "documents": docs,
			"writes": []any{map[string]any{"create": "items/n1", "data": map[string]any{"tags": []any{perm, code}}}}},
		{"id": "doc-new-extra-no", "auth": user(other, nil), "documents": docs,
			"writes": []any{map[string]any{"create": "items/n2", "data": map[string]any{"tags": []any{perm, code, nil}}}}},
		{"id": "get-mixed-list-yes", "auth": user(other, nil), "documents": docs, "get": "via_get/g1"},
		{"id": "get-map-key-yes", "auth": user(owner, nil), "documents": docs, "get": "via_get/g1"},
	}

	answers := []map[string]any{
		{"id": "claim-name-yes", "allowed": true, "at": at},
		{"id": "claim-num-yes", "allowed": true, "at": at},
		{"id": "claim-text-num-no", "allowed": false, "at": at},
		{"id": "claim-map-key-yes", "allowed": true, "at": at},
		{"id": "claim-map-num-no", "allowed": false, "at": at},
		{"id": "claim-wrong-owner-yes", "allowed": true, "at": at},
		{"id": "claim-hasany-extra-yes", "allowed": true, "at": at},
		{"id": "claim-hasonly-extra-no", "allowed": false, "at": at},
		{"id": "claim-hasonly-empty-yes", "allowed": true, "at": at},
		{"id": "doc-old-hasall-yes", "allowed": true, "at": at},
		{"id": "doc-old-hasall-textnum-no", "allowed": false, "at": at},
		{"id": "doc-new-mixed-yes", "allowed": true, "at": at},
		{"id": "doc-new-extra-no", "allowed": false, "at": at},
		{"id": "get-mixed-list-yes", "allowed": true, "at": at},
		{"id": "get-map-key-yes", "allowed": true, "at": at},
	}

	casesFile := findNamesAndNumbersWriteFile(t, "cases.jsonl", findNamesAndNumbersJSONL(t, cases...))
	answersFile := findNamesAndNumbersWriteFile(t, "answers.jsonl", findNamesAndNumbersJSONL(t, answers...))

	out.Reset()
	errOut.Reset()
	if err := rulesCmd([]string{"replay", "-cases", casesFile, "-firestore", answersFile, "-strict", "-json", rulesDir}, &out, &errOut); err != nil {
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
