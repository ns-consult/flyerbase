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

func thereReplayRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func thereWriteLines(t *testing.T, path string, items []any) {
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

func thereImportRules(t *testing.T, src string) string {
	t.Helper()
	dir := t.TempDir()
	rulesFile := filepath.Join(dir, "firestore.rules")
	outDir := filepath.Join(dir, "imported")
	if err := os.WriteFile(rulesFile, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", outDir, rulesFile}, &out, &errOut); err != nil {
		t.Fatalf("rules import failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	return outDir
}

// TestThereReplay checks that flyerbase rules replay agrees with Firestore's
// recorded answers for missing-document gets, existing-document gets, and
// creates that inspect resource.
func TestThereReplay(t *testing.T) {
	alice := thereReplayRand("alice")
	bob := thereReplayRand("bob")
	missName := "handles/" + thereReplayRand("free")
	takenName := "handles/" + thereReplayRand("taken")
	missMust := "must/" + thereReplayRand("none")
	hereMust := "must/" + thereReplayRand("here")
	missData := "datanull/" + thereReplayRand("d")
	missGet := "getdef/" + thereReplayRand("g")
	missID := "ideq/" + thereReplayRand("i")
	missNot := "notdatanull/" + thereReplayRand("n")
	createOK := "handles/" + thereReplayRand("new")
	createData := "datanull/" + thereReplayRand("cd")
	createGet := "getdef/" + thereReplayRand("cg")
	createID := "ideq/" + thereReplayRand("ci")

	const rulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /handles/{id} {
      allow get: if resource == null || resource.data.owner == request.auth.uid;
      allow create: if resource == null && request.resource.data.owner == request.auth.uid;
    }
    match /must/{id} {
      allow get: if resource != null;
    }
    match /datanull/{id} {
      allow get, create: if resource.data == null;
    }
    match /getdef/{id} {
      allow get, create: if resource.data.get('x', 'a') == 'a';
    }
    match /ideq/{id} {
      allow get, create: if resource.id == id;
    }
    match /notdatanull/{id} {
      allow get, create: if !(resource.data == null);
    }
  }
}
`
	rulesDir := thereImportRules(t, rulesSrc)
	dir := t.TempDir()
	casesFile := filepath.Join(dir, "cases.jsonl")
	answersFile := filepath.Join(dir, "answers.jsonl")
	at := "2026-12-29T00:00:00Z"

	type entry struct {
		id      string
		body    map[string]any
		allowed bool
	}
	auth := func(uid string) map[string]any { return map[string]any{"uid": uid} }
	entries := []entry{
		{"missing-free-guest", map[string]any{"get": missName, "documents": map[string]any{}}, true},
		{"missing-free-user", map[string]any{"auth": auth(bob), "get": missName, "documents": map[string]any{}}, true},
		{"taken-owner", map[string]any{"auth": auth(alice), "get": takenName, "documents": map[string]any{takenName: map[string]any{"owner": alice}}}, true},
		{"taken-other", map[string]any{"auth": auth(bob), "get": takenName, "documents": map[string]any{takenName: map[string]any{"owner": alice}}}, false},
		{"missing-must-exist", map[string]any{"auth": auth(alice), "get": missMust, "documents": map[string]any{}}, false},
		{"present-must-exist", map[string]any{"auth": auth(alice), "get": hereMust, "documents": map[string]any{hereMust: map[string]any{"n": 1}}}, true},
		{"missing-data-null", map[string]any{"auth": auth(alice), "get": missData, "documents": map[string]any{}}, false},
		{"missing-data-get", map[string]any{"auth": auth(alice), "get": missGet, "documents": map[string]any{}}, false},
		{"missing-resource-id", map[string]any{"auth": auth(alice), "get": missID, "documents": map[string]any{}}, false},
		{"missing-not-data-null", map[string]any{"auth": auth(alice), "get": missNot, "documents": map[string]any{}}, false},
		{"create-free", map[string]any{"auth": auth(alice), "documents": map[string]any{}, "writes": []any{map[string]any{"create": createOK, "data": map[string]any{"owner": alice}}}}, true},
		{"create-data-null", map[string]any{"auth": auth(alice), "documents": map[string]any{}, "writes": []any{map[string]any{"create": createData, "data": map[string]any{"a": 1}}}}, false},
		{"create-data-get", map[string]any{"auth": auth(alice), "documents": map[string]any{}, "writes": []any{map[string]any{"create": createGet, "data": map[string]any{"a": 1}}}}, false},
		{"create-resource-id", map[string]any{"auth": auth(alice), "documents": map[string]any{}, "writes": []any{map[string]any{"create": createID, "data": map[string]any{"a": 1}}}}, false},
	}

	cases := make([]any, 0, len(entries))
	answers := make([]any, 0, len(entries))
	for _, e := range entries {
		e.body["id"] = e.id
		cases = append(cases, e.body)
		answers = append(answers, map[string]any{"id": e.id, "allowed": e.allowed, "at": at})
	}
	thereWriteLines(t, casesFile, cases)
	thereWriteLines(t, answersFile, answers)

	var out, errOut bytes.Buffer
	err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &out, &errOut)
	if err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
	}
	var report replayReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid replay json: %v\n%s", err, out.String())
	}
	if report.Cases != len(entries) || report.Agree != len(entries) || len(report.Rest) != 0 {
		t.Fatalf("replay report = %+v, want all %d cases to agree", report, len(entries))
	}
}

// TestThereDemo shows flyerbase rules replay comparing imported rules against
// Firestore's answers on missing documents and creates.
func TestThereDemo(t *testing.T) {
	const rulesSrc = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /handles/{id} {
      allow get: if resource == null || resource.data.owner == request.auth.uid;
    }
    match /must/{id} {
      allow get: if resource != null;
    }
    match /badcreate/{id} {
      allow create: if resource.data == null;
    }
    match /badid/{id} {
      allow create: if resource.id == id;
    }
  }
}
`
	rulesDir := thereImportRules(t, rulesSrc)
	dir := t.TempDir()
	casesFile := filepath.Join(dir, "cases.jsonl")
	answersFile := filepath.Join(dir, "answers.jsonl")
	at := "2026-12-29T00:00:00Z"

	auth := func(uid string) map[string]any { return map[string]any{"uid": uid} }
	cases := []any{
		map[string]any{"id": "get-free-handle", "get": "handles/ada", "documents": map[string]any{}},
		map[string]any{"id": "get-taken-owner", "auth": auth("alice"), "get": "handles/taken", "documents": map[string]any{"handles/taken": map[string]any{"owner": "alice"}}},
		map[string]any{"id": "get-taken-other", "auth": auth("bob"), "get": "handles/taken", "documents": map[string]any{"handles/taken": map[string]any{"owner": "alice"}}},
		map[string]any{"id": "get-missing-requires-doc", "auth": auth("alice"), "get": "must/ghost", "documents": map[string]any{}},
		map[string]any{"id": "create-resource-data-null", "auth": auth("alice"), "documents": map[string]any{}, "writes": []any{map[string]any{"create": "badcreate/p1", "data": map[string]any{"n": 1}}}},
		map[string]any{"id": "create-resource-id", "auth": auth("alice"), "documents": map[string]any{}, "writes": []any{map[string]any{"create": "badid/p1", "data": map[string]any{"n": 1}}}},
	}
	answers := []any{
		map[string]any{"id": "get-free-handle", "allowed": true, "at": at},
		map[string]any{"id": "get-taken-owner", "allowed": true, "at": at},
		map[string]any{"id": "get-taken-other", "allowed": false, "at": at},
		map[string]any{"id": "get-missing-requires-doc", "allowed": false, "at": at},
		map[string]any{"id": "create-resource-data-null", "allowed": false, "at": at},
		map[string]any{"id": "create-resource-id", "allowed": false, "at": at},
	}
	thereWriteLines(t, casesFile, cases)
	thereWriteLines(t, answersFile, answers)

	var out, errOut bytes.Buffer
	err := rulesCmd([]string{"replay", "-strict", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &out, &errOut)
	fmt.Println("$ flyerbase rules replay -strict -cases cases.jsonl -firestore answers.jsonl imported/")
	fmt.Print(out.String())
	if err != nil {
		t.Fatalf("rules replay disagreed with Firestore: %v", err)
	}
	if !strings.Contains(out.String(), "6 cases: 6 agree, 0 now yes, 0 now no") {
		t.Fatalf("unexpected replay summary: %s", out.String())
	}
}
