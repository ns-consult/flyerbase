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

func claimLookupCLIRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func claimLookupWriteJSONL(t *testing.T, path string, items []any) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, item := range items {
		if err := enc.Encode(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func claimLookupImportCLI(t *testing.T, src string, extraArgs ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "firestore.rules")
	outDir := filepath.Join(dir, "imported")
	if err := os.WriteFile(rulesFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"import", "-out", outDir}, extraArgs...)
	args = append(args, rulesFile)
	var out, errOut bytes.Buffer
	err := rulesCmd(args, &out, &errOut)
	return outDir, out.String(), err
}

// TestClaimLookupReplay checks flyerbase rules import and flyerbase rules
// replay -strict end-to-end for claims, nested claims, nested document fields,
// map.get() defaults, missing vs non-string/null/empty/slash values, and
// reporting of dropped unsupported path parts.
func TestClaimLookupReplay(t *testing.T) {
	u1 := claimLookupCLIRand("u")
	tGood := claimLookupCLIRand("ten")
	tDef := claimLookupCLIRand("def")
	tMiss := claimLookupCLIRand("miss")
	jGood := claimLookupCLIRand("job")
	subDoc := tGood + "/sub/doc"

	rulesSrc := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /claim_ex/{id} {
      allow read: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));
    }
    match /claim_nex/{id} {
      allow get: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));
    }
    match /claim_get/{id} {
      allow get: if get(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)).data.active == true;
    }
    match /claim_null/{id} {
      allow get: if get(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)) == null;
    }
    match /claim_mid/{id} {
      allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId)/sub/$(request.auth.token.sub));
    }
    match /nested_claim/{id} {
      allow get: if get(/databases/$(database)/documents/jobs/$(request.auth.token.job.id)).data.open == true;
    }
    match /nested_doc/{id} {
      allow get: if exists(/databases/$(database)/documents/tenants/$(resource.data.meta.tenantId));
      allow create: if exists(/databases/$(database)/documents/tenants/$(request.resource.data.meta.tenantId));
    }
    match /claim_default/{id} {
      allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', '%s')));
      allow delete: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', '%s')));
    }
    match /doc_default/{id} {
      allow get: if exists(/databases/$(database)/documents/tenants/$(resource.data.meta.get('tenantId', '%s')));
    }
  }
}
`, tDef, tDef, tDef)

	rulesDir, importOut, err := claimLookupImportCLI(t, rulesSrc, "-min-coverage", "100")
	if err != nil {
		t.Fatalf("rules import -min-coverage 100 failed: %v\n%s", err, importOut)
	}

	// Unsupported parts must still fail -min-coverage 100 and report issues.
	const badSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /a/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId[0:3])); }
    match /b/{id} { allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId.lower())); }
    match /c/{id} { allow get: if exists(/databases/$(database)/documents/h6/$(get(/databases/$(database)/documents/h5/$(get(/databases/$(database)/documents/h4/$(get(/databases/$(database)/documents/h3/$(get(/databases/$(database)/documents/h2/$(get(/databases/$(database)/documents/h1/$(request.auth.uid)).data.next)).data.next)).data.next)).data.next)).data.next)); }
  }
}
`
	if _, badOut, err := claimLookupImportCLI(t, badSrc, "-min-coverage", "100"); err == nil {
		t.Fatalf("expected rules import -min-coverage 100 to fail on unsupported path parts:\n%s", badOut)
	}

	docs := map[string]any{
		"tenants/" + tGood:               map[string]any{"active": true},
		"tenants/" + tDef:                map[string]any{"active": true},
		"tenants/" + subDoc:              map[string]any{"active": true},
		"claim_null/d1":                  map[string]any{"v": 1},
		"claim_mid/d1":                   map[string]any{"v": 1},
		"tenants/" + subDoc + "/sub/doc": map[string]any{"active": true},
		"tenants/<nil>":                  map[string]any{"active": true},
		"jobs/" + jGood:                  map[string]any{"open": true},
		"claim_ex/d1":                    map[string]any{"v": 1},
		"claim_nex/d1":                   map[string]any{"v": 1},
		"claim_get/d1":                   map[string]any{"v": 1},
		"nested_claim/d1":                map[string]any{"v": 1},
		"nested_doc/ok":                  map[string]any{"meta": map[string]any{"tenantId": tGood}},
		"nested_doc/slash":               map[string]any{"meta": map[string]any{"tenantId": subDoc}},
		"claim_default/d1":               map[string]any{"v": 1},
		"doc_default/empty":              map[string]any{"meta": map[string]any{}},
		"doc_default/invalid":            map[string]any{"meta": map[string]any{"tenantId": 42}},
		"doc_default/badmap":             map[string]any{"meta": "nope"},
	}

	auth := func(claims map[string]any) map[string]any {
		a := map[string]any{"uid": u1}
		if claims != nil {
			a["claims"] = claims
		}
		return a
	}

	type entry struct {
		id      string
		body    map[string]any
		allowed bool
	}
	entries := []entry{
		{"claim-valid", map[string]any{"auth": auth(map[string]any{"tenantId": tGood}), "get": "claim_ex/d1", "documents": docs}, true},
		{"claim-missing-exists", map[string]any{"auth": auth(map[string]any{}), "get": "claim_ex/d1", "documents": docs}, false},
		{"claim-missing-not-exists", map[string]any{"auth": auth(map[string]any{}), "get": "claim_nex/d1", "documents": docs}, false},
		{"claim-guest-not-exists", map[string]any{"get": "claim_nex/d1", "documents": docs}, false},
		{"claim-int-exists", map[string]any{"auth": auth(map[string]any{"tenantId": 42}), "get": "claim_ex/d1", "documents": docs}, false},
		{"claim-int-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": 42}), "get": "claim_nex/d1", "documents": docs}, true},
		{"claim-int-get-field", map[string]any{"auth": auth(map[string]any{"tenantId": 42}), "get": "claim_get/d1", "documents": docs}, false},
		{"claim-null-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": nil}), "get": "claim_nex/d1", "documents": docs}, true},
		{"claim-empty-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": ""}), "get": "claim_nex/d1", "documents": docs}, true},
		{"claim-slash-exists", map[string]any{"auth": auth(map[string]any{"tenantId": subDoc}), "get": "claim_ex/d1", "documents": docs}, false},
		{"claim-slash-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": subDoc}), "get": "claim_nex/d1", "documents": docs}, true},
		{"claim-slash-get-field", map[string]any{"auth": auth(map[string]any{"tenantId": subDoc}), "get": "claim_get/d1", "documents": docs}, false},
		{"claim-list-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": []any{tGood}}), "get": "claim_nex/d1", "documents": docs}, false},
		{"claim-padded-exists", map[string]any{"auth": auth(map[string]any{"tenantId": " " + tGood + " "}), "get": "claim_ex/d1", "documents": docs}, false},
		{"claim-dot-not-exists", map[string]any{"auth": auth(map[string]any{"tenantId": "."}), "get": "claim_nex/d1", "documents": docs}, true},
		{"claim-missing-null", map[string]any{"auth": auth(map[string]any{}), "get": "claim_null/d1", "documents": docs}, false},
		{"claim-nobody-null", map[string]any{"auth": auth(map[string]any{"tenantId": tMiss}), "get": "claim_null/d1", "documents": docs}, true},
		{"claim-middle", map[string]any{"auth": auth(map[string]any{"tenantId": tGood, "sub": "doc"}), "get": "claim_mid/d1", "documents": docs}, true},
		{"claim-middle-slash", map[string]any{"auth": auth(map[string]any{"tenantId": subDoc, "sub": "doc"}), "get": "claim_mid/d1", "documents": docs}, false},
		{"nested-claim-valid", map[string]any{"auth": auth(map[string]any{"job": map[string]any{"id": jGood}}), "get": "nested_claim/d1", "documents": docs}, true},
		{"nested-claim-missing", map[string]any{"auth": auth(map[string]any{"job": map[string]any{}}), "get": "nested_claim/d1", "documents": docs}, false},
		{"nested-doc-valid", map[string]any{"auth": auth(nil), "get": "nested_doc/ok", "documents": docs}, true},
		{"nested-doc-slash", map[string]any{"auth": auth(nil), "get": "nested_doc/slash", "documents": docs}, false},
		{"nested-req-create", map[string]any{"auth": auth(nil), "documents": docs, "writes": []any{map[string]any{"create": "nested_doc/new1", "data": map[string]any{"meta": map[string]any{"tenantId": tGood}}}}}, true},
		{"nested-req-create-miss", map[string]any{"auth": auth(nil), "documents": docs, "writes": []any{map[string]any{"create": "nested_doc/new2", "data": map[string]any{"meta": map[string]any{"tenantId": tMiss}}}}}, false},
		{"claim-default-fallback", map[string]any{"auth": auth(map[string]any{}), "get": "claim_default/d1", "documents": docs}, true},
		{"claim-default-present-int", map[string]any{"auth": auth(map[string]any{"tenantId": 42}), "get": "claim_default/d1", "documents": docs}, false},
		{"claim-default-present-int-neg", map[string]any{"auth": auth(map[string]any{"tenantId": 42}), "documents": docs, "writes": []any{map[string]any{"delete": "claim_default/d1"}}}, true},
		{"claim-default-guest-neg", map[string]any{"documents": docs, "writes": []any{map[string]any{"delete": "claim_default/d1"}}}, false},
		{"doc-default-fallback", map[string]any{"auth": auth(nil), "get": "doc_default/empty", "documents": docs}, true},
		{"doc-default-present-int", map[string]any{"auth": auth(nil), "get": "doc_default/invalid", "documents": docs}, false},
		{"doc-default-nonmap-parent", map[string]any{"auth": auth(nil), "get": "doc_default/badmap", "documents": docs}, false},
	}

	dir := t.TempDir()
	casesFile := filepath.Join(dir, "cases.jsonl")
	answersFile := filepath.Join(dir, "answers.jsonl")
	const at = "2026-12-29T00:00:00Z"

	cases := make([]any, 0, len(entries))
	answers := make([]any, 0, len(entries))
	for _, e := range entries {
		e.body["id"] = e.id
		cases = append(cases, e.body)
		answers = append(answers, map[string]any{"id": e.id, "allowed": e.allowed, "at": at})
	}
	claimLookupWriteJSONL(t, casesFile, cases)
	claimLookupWriteJSONL(t, answersFile, answers)

	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &out, &errOut); err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
	}
	var report replayReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid replay JSON: %v\n%s", err, out.String())
	}
	if report.Cases != len(entries) || report.Agree != len(entries) || len(report.Rest) != 0 {
		t.Fatalf("replay report = %+v, want all %d cases to agree", report, len(entries))
	}
}

// TestClaimLookupDemo prints a deterministic before/after demonstration of
// flyerbase rules import and flyerbase rules replay with claim-named lookups.
func TestClaimLookupDemo(t *testing.T) {
	const rulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /docs/{id} {
      allow read: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));
      allow delete: if !exists(/databases/$(database)/documents/tenants/$(request.auth.token.tenantId));
    }
    match /tasks/{id} {
      allow get: if get(/databases/$(database)/documents/jobs/$(request.auth.token.job.id)).data.open == true;
    }
    match /notes/{id} {
      allow get: if exists(/databases/$(database)/documents/tenants/$(request.auth.token.get('tenantId', 'none')));
    }
  }
}
`
	rulesDir, importOut, err := claimLookupImportCLI(t, rulesSrc)
	if err != nil {
		t.Fatalf("rules import failed: %v\n%s", err, importOut)
	}
	summary := importOut
	if i := strings.Index(summary, "\nWrote "); i >= 0 {
		summary = summary[:i+1]
	}
	fmt.Println("$ flyerbase rules import -out imported firestore.rules")
	fmt.Print(summary)

	docs := map[string]any{
		"tenants/acme":         map[string]any{"active": true},
		"tenants/none":         map[string]any{"active": true},
		"tenants/acme/sub/doc": map[string]any{"active": true},
		"jobs/j1":              map[string]any{"open": true},
		"docs/d1":              map[string]any{"title": "hi"},
		"tasks/t1":             map[string]any{"title": "work"},
		"notes/n1":             map[string]any{"title": "note"},
	}
	auth := func(claims map[string]any) map[string]any {
		return map[string]any{"uid": "alice", "claims": claims}
	}
	const at = "2026-12-29T00:00:00Z"
	cases := []any{
		map[string]any{"id": "tenant-claim-ok", "auth": auth(map[string]any{"tenantId": "acme"}), "get": "docs/d1", "documents": docs},
		map[string]any{"id": "missing-claim-not-exists", "auth": auth(map[string]any{}), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d1"}}},
		map[string]any{"id": "slash-in-claim-blocked", "auth": auth(map[string]any{"tenantId": "acme/sub/doc"}), "get": "docs/d1", "documents": docs},
		map[string]any{"id": "slash-in-claim-not-exists", "auth": auth(map[string]any{"tenantId": "acme/sub/doc"}), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d1"}}},
		map[string]any{"id": "nested-claim-ok", "auth": auth(map[string]any{"job": map[string]any{"id": "j1"}}), "get": "tasks/t1", "documents": docs},
		map[string]any{"id": "claim-default-fallback", "auth": auth(map[string]any{}), "get": "notes/n1", "documents": docs},
	}
	answers := []any{
		map[string]any{"id": "tenant-claim-ok", "allowed": true, "at": at},
		map[string]any{"id": "missing-claim-not-exists", "allowed": false, "at": at},
		map[string]any{"id": "slash-in-claim-blocked", "allowed": false, "at": at},
		map[string]any{"id": "slash-in-claim-not-exists", "allowed": true, "at": at},
		map[string]any{"id": "nested-claim-ok", "allowed": true, "at": at},
		map[string]any{"id": "claim-default-fallback", "allowed": true, "at": at},
	}

	dir := t.TempDir()
	casesFile := filepath.Join(dir, "cases.jsonl")
	answersFile := filepath.Join(dir, "answers.jsonl")
	claimLookupWriteJSONL(t, casesFile, cases)
	claimLookupWriteJSONL(t, answersFile, answers)

	var replayOut, replayErr bytes.Buffer
	replayErrVal := rulesCmd([]string{"replay", "-strict", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &replayOut, &replayErr)
	fmt.Println("$ flyerbase rules replay -strict -cases cases.jsonl -firestore answers.jsonl imported/")
	fmt.Print(replayOut.String())

	if !strings.Contains(summary, "4 allow statements: 4 translated, 0 partial, 0 dropped (coverage 100%).") {
		t.Fatalf("expected 100%% translation coverage, got:\n%s", summary)
	}
	if replayErrVal != nil {
		t.Fatalf("rules replay -strict failed: %v", replayErrVal)
	}
	if !strings.Contains(replayOut.String(), "6 cases: 6 agree, 0 now yes, 0 now no") {
		t.Fatalf("unexpected replay summary:\n%s", replayOut.String())
	}
}
