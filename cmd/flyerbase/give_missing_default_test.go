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

func giveMissingDefaultWriteFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func giveMissingDefaultJSONL(t *testing.T, rows ...map[string]any) string {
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

// TestGiveMissingDefaultDemo demonstrates importing and replaying Firestore
// rules that use null defaults, empty-map defaults, list keys, and comparing
// two get() calls. It prints deterministic command output before checking it.
func TestGiveMissingDefaultDemo(t *testing.T) {
	const rulesText = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /docs/{id} {
      allow get: if request.auth.token.get('tenantId', null) != null
                 && resource.data.get('options', {}).get('mode', 'light') == 'dark';
      allow update: if resource.data.get(['profile', 'plan'], 'free') == 'free'
                    && resource.data.get('org', null) == request.resource.data.get('org', null);
    }
  }
}
`
	rulesFile := giveMissingDefaultWriteFile(t, "firestore.rules", rulesText)
	rulesDir := filepath.Join(t.TempDir(), "rules")

	var impOut, impErr bytes.Buffer
	impRunErr := rulesCmd([]string{"import", "-out", rulesDir, rulesFile}, &impOut, &impErr)

	// Print the deterministic markdown portion of `flyerbase rules import`
	// (omitting the temp directory path and revision hash line).
	fmt.Println("> flyerbase rules import firestore.rules")
	for _, line := range strings.Split(strings.TrimSpace(impOut.String()), "\n") {
		if strings.HasPrefix(line, "Wrote ") {
			continue
		}
		fmt.Println(line)
	}
	if impRunErr != nil {
		t.Fatalf("rules import failed: %v\n%s", impRunErr, impErr.String())
	}

	const at = "2026-07-01T12:00:00Z"
	cases := []map[string]any{
		{
			"id":        "tenant-dark-mode",
			"auth":      map[string]any{"uid": "alice", "claims": map[string]any{"tenantId": "acme"}},
			"documents": map[string]any{"docs/d1": map[string]any{"options": map[string]any{"mode": "dark"}}},
			"get":       "docs/d1",
		},
		{
			"id":        "missing-tenant-denied",
			"auth":      map[string]any{"uid": "alice"},
			"documents": map[string]any{"docs/d1": map[string]any{"options": map[string]any{"mode": "dark"}}},
			"get":       "docs/d1",
		},
		{
			"id":        "nonmap-options-denied",
			"auth":      map[string]any{"uid": "alice", "claims": map[string]any{"tenantId": "acme"}},
			"documents": map[string]any{"docs/d1": map[string]any{"options": "dark"}},
			"get":       "docs/d1",
		},
		{
			"id":        "keylist-nonmap-and-both-org-missing",
			"auth":      map[string]any{"uid": "alice"},
			"documents": map[string]any{"docs/d1": map[string]any{"profile": "legacy", "note": "v1"}},
			"writes":    []any{map[string]any{"update": "docs/d1", "data": map[string]any{"note": "v2"}}},
		},
		{
			"id":        "keylist-pro-plan-denied",
			"auth":      map[string]any{"uid": "alice"},
			"documents": map[string]any{"docs/d1": map[string]any{"profile": map[string]any{"plan": "pro"}}},
			"writes":    []any{map[string]any{"update": "docs/d1", "data": map[string]any{"note": "v2"}}},
		},
	}
	answers := []map[string]any{
		{"id": "tenant-dark-mode", "allowed": true, "at": at},
		{"id": "missing-tenant-denied", "allowed": false, "at": at},
		{"id": "nonmap-options-denied", "allowed": false, "at": at},
		{"id": "keylist-nonmap-and-both-org-missing", "allowed": true, "at": at},
		{"id": "keylist-pro-plan-denied", "allowed": false, "at": at},
	}

	casesFile := giveMissingDefaultWriteFile(t, "cases.jsonl", giveMissingDefaultJSONL(t, cases...))
	answersFile := giveMissingDefaultWriteFile(t, "answers.jsonl", giveMissingDefaultJSONL(t, answers...))

	var repOut, repErr bytes.Buffer
	repRunErr := rulesCmd([]string{"replay", "-strict", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &repOut, &repErr)
	fmt.Println("> flyerbase rules replay -strict -cases cases.jsonl -firestore answers.jsonl rules/")
	fmt.Print(repOut.String())

	if !strings.Contains(impOut.String(), "2 allow statements: 2 translated, 0 partial, 0 dropped (coverage 100%).") {
		t.Fatalf("expected 100%% import coverage, got:\n%s", impOut.String())
	}
	if repRunErr != nil {
		t.Fatalf("rules replay -strict failed: %v\n%s", repRunErr, repErr.String())
	}
}

// TestGiveMissingDefaultReplay verifies flyerbase rules import and replay
// end-to-end with randomized names and values across all default forms,
// sources, comparisons, and dropped-rule reporting.
func TestGiveMissingDefaultReplay(t *testing.T) {
	uid := fmt.Sprintf("u_%d", rand.IntN(90000)+10000)
	tenant := fmt.Sprintf("t_%d", rand.IntN(90000)+10000)
	other := fmt.Sprintf("o_%d", rand.IntN(90000)+10000)
	dark := fmt.Sprintf("dark_%d", rand.IntN(90000)+10000)
	light := fmt.Sprintf("light_%d", rand.IntN(90000)+10000)
	freePlan := fmt.Sprintf("free_%d", rand.IntN(90000)+10000)
	proPlan := fmt.Sprintf("pro_%d", rand.IntN(90000)+10000)

	rulesText := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /docs/{id} {
      allow get: if request.auth.token.get('tenantId', null) != null
                 && request.auth.token.get('tenantId', null) is string
                 && resource.data.get('options', {}).get('mode', '%s') == '%s';
      allow create: if request.auth.token.get('tenantId', null) == null
                    && request.resource.data.get(['profile', 'plan'], '%s') == '%s';
      allow update: if resource.data.get('org', null) == request.resource.data.get('org', null)
                    && get(/databases/$(database)/documents/orgs/main).data.get(['profile', 'plan'], '%s') == '%s';
      allow delete: if request.auth.token.get('role', null) in ['%s', '%s'];
    }
  }
}
`, light, dark, freePlan, freePlan, freePlan, freePlan, tenant, other)

	rulesDir := filepath.Join(t.TempDir(), "rules")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", rulesDir, giveMissingDefaultWriteFile(t, "firestore.rules", rulesText)}, &out, &errOut); err != nil {
		t.Fatalf("rules import -min-coverage 100 failed: %v\n%s%s", err, out.String(), errOut.String())
	}

	const at = "2026-07-01T12:00:00Z"
	cases := []map[string]any{
		{
			"id":        "get-ok",
			"auth":      map[string]any{"uid": uid, "claims": map[string]any{"tenantId": tenant}},
			"documents": map[string]any{"docs/d1": map[string]any{"options": map[string]any{"mode": dark}}},
			"get":       "docs/d1",
		},
		{
			"id":        "get-nonstring-tenant",
			"auth":      map[string]any{"uid": uid, "claims": map[string]any{"tenantId": 99}},
			"documents": map[string]any{"docs/d1": map[string]any{"options": map[string]any{"mode": dark}}},
			"get":       "docs/d1",
		},
		{
			"id":        "get-nonmap-options",
			"auth":      map[string]any{"uid": uid, "claims": map[string]any{"tenantId": tenant}},
			"documents": map[string]any{"docs/d1": map[string]any{"options": 12}},
			"get":       "docs/d1",
		},
		{
			"id":        "create-missing-tenant-nonmap-profile",
			"auth":      map[string]any{"uid": uid},
			"documents": map[string]any{},
			"writes":    []any{map[string]any{"create": "docs/d2", "data": map[string]any{"profile": true}}},
		},
		{
			"id":        "create-null-tenant-missing-profile",
			"auth":      map[string]any{"uid": uid, "claims": map[string]any{"tenantId": nil}},
			"documents": map[string]any{},
			"writes":    []any{map[string]any{"create": "docs/d2", "data": map[string]any{}}},
		},
		{
			"id":        "create-guest-denied",
			"documents": map[string]any{},
			"writes":    []any{map[string]any{"create": "docs/d2", "data": map[string]any{}}},
		},
		{
			"id":        "update-both-org-missing-lookup-nonmap",
			"auth":      map[string]any{"uid": uid},
			"documents": map[string]any{"docs/d1": map[string]any{"k": 1}, "orgs/main": map[string]any{"profile": "bad"}},
			"writes":    []any{map[string]any{"update": "docs/d1", "data": map[string]any{"k": 2}}},
		},
		{
			"id":        "update-org-changed-denied",
			"auth":      map[string]any{"uid": uid},
			"documents": map[string]any{"docs/d1": map[string]any{"k": 1}, "orgs/main": map[string]any{}},
			"writes":    []any{map[string]any{"update": "docs/d1", "data": map[string]any{"org": tenant}}},
		},
		{
			"id":        "update-lookup-pro-denied",
			"auth":      map[string]any{"uid": uid},
			"documents": map[string]any{"docs/d1": map[string]any{"org": tenant}, "orgs/main": map[string]any{"profile": map[string]any{"plan": proPlan}}},
			"writes":    []any{map[string]any{"update": "docs/d1", "data": map[string]any{"org": tenant}}},
		},
		{
			"id":        "delete-role-in-list",
			"auth":      map[string]any{"uid": uid, "claims": map[string]any{"role": other}},
			"documents": map[string]any{"docs/d1": map[string]any{}},
			"writes":    []any{map[string]any{"delete": "docs/d1"}},
		},
		{
			"id":        "delete-role-missing-denied",
			"auth":      map[string]any{"uid": uid},
			"documents": map[string]any{"docs/d1": map[string]any{}},
			"writes":    []any{map[string]any{"delete": "docs/d1"}},
		},
	}
	answers := []map[string]any{
		{"id": "get-ok", "allowed": true, "at": at},
		{"id": "get-nonstring-tenant", "allowed": false, "at": at},
		{"id": "get-nonmap-options", "allowed": false, "at": at},
		{"id": "create-missing-tenant-nonmap-profile", "allowed": true, "at": at},
		{"id": "create-null-tenant-missing-profile", "allowed": true, "at": at},
		{"id": "create-guest-denied", "allowed": false, "at": at},
		{"id": "update-both-org-missing-lookup-nonmap", "allowed": true, "at": at},
		{"id": "update-org-changed-denied", "allowed": false, "at": at},
		{"id": "update-lookup-pro-denied", "allowed": false, "at": at},
		{"id": "delete-role-in-list", "allowed": true, "at": at},
		{"id": "delete-role-missing-denied", "allowed": false, "at": at},
	}

	casesFile := giveMissingDefaultWriteFile(t, "cases.jsonl", giveMissingDefaultJSONL(t, cases...))
	answersFile := giveMissingDefaultWriteFile(t, "answers.jsonl", giveMissingDefaultJSONL(t, answers...))

	out.Reset()
	errOut.Reset()
	if err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &out, &errOut); err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	var rep struct {
		Cases int `json:"cases"`
		Agree int `json:"agree"`
		Rest  []struct {
			ID   string `json:"id"`
			Says string `json:"says"`
		} `json:"rest"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode replay json: %v\n%s", err, out.String())
	}
	if rep.Cases != len(cases) || rep.Agree != len(cases) || len(rep.Rest) != 0 {
		t.Fatalf("unexpected replay report: %+v", rep)
	}

	// Verify CLI import -json still drops and reports non-empty map default and a runtime key in a list of names.
	const droppedRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /bad/{id} {
      allow get: if resource.data.get('options', {'mode': 'dark'}).get('mode', '') == 'dark';
      allow delete: if resource.data.get(['options', id], 'x') == 'x';
    }
  }
}
`
	out.Reset()
	errOut.Reset()
	badDir := filepath.Join(t.TempDir(), "bad-rules")
	if err := rulesCmd([]string{"import", "-json", "-out", badDir, giveMissingDefaultWriteFile(t, "bad.rules", droppedRules)}, &out, &errOut); err != nil {
		t.Fatalf("rules import on dropped rules failed: %v\n%s", err, errOut.String())
	}
	var impRep struct {
		Allows     int `json:"allows"`
		Translated int `json:"translated"`
		Dropped    int `json:"dropped"`
		Issues     []struct {
			Line     int    `json:"line"`
			Severity string `json:"severity"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(out.Bytes(), &impRep); err != nil {
		t.Fatalf("decode import json: %v\n%s", err, out.String())
	}
	if impRep.Allows != 2 || impRep.Translated != 0 || impRep.Dropped != 2 || len(impRep.Issues) < 2 {
		t.Fatalf("expected 2 dropped allows with issues, got %+v", impRep)
	}
}
