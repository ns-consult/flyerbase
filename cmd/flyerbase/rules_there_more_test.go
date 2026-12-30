package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestThereReplayAnywhere replays recorded cases under collections with
// made-up names, at the top and inside other documents.
func TestThereReplayAnywhere(t *testing.T) {
	alice, bob := thereReplayRand("alice"), thereReplayRand("bob")
	type place struct{ match, parent string }
	conds := []struct {
		text                          string
		missing, create, owner, other bool
	}{
		{"resource == null || resource.data.owner == request.auth.uid", true, true, true, false},
		{"resource != null", false, false, true, true},
		{"!(resource == null)", false, false, true, true},
		{"resource == null ? request.auth != null : false", true, true, false, false},
		{"resource.data == null", false, false, false, false},
		{"!(resource.data == null)", false, false, true, true},
		{"resource.data.get('x', 'a') == 'a'", false, false, true, true},
		{"resource.id == doc", false, false, true, true},
		{"resource.data.owner != 'nobody'", false, false, true, true},
	}
	var src strings.Builder
	src.WriteString("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n")
	var cases, answers []any
	add := func(allowed bool, body map[string]any) {
		id := fmt.Sprintf("case-%d", len(cases))
		body["id"] = id
		cases = append(cases, body)
		answers = append(answers, map[string]any{"id": id, "allowed": allowed, "at": "2026-12-29T00:00:00Z"})
	}
	for i, c := range conds {
		name := thereReplayRand(fmt.Sprintf("Things%d_", i))
		for _, p := range []place{
			{"/" + name + "/{doc}", name},
			{"/homes/{home}/" + name + "/{doc}", "homes/" + thereReplayRand("h") + "/" + name},
		} {
			fmt.Fprintf(&src, "    match %s { allow get, create: if %s; }\n", p.match, c.text)
			gone, here, fresh := p.parent+"/"+thereReplayRand("gone"), p.parent+"/"+thereReplayRand("here"), p.parent+"/"+thereReplayRand("new")
			docs := map[string]any{here: map[string]any{"owner": alice}}
			add(c.missing, map[string]any{"auth": map[string]any{"uid": bob}, "get": gone, "documents": docs})
			add(c.owner, map[string]any{"auth": map[string]any{"uid": alice}, "get": here, "documents": docs})
			add(c.other, map[string]any{"auth": map[string]any{"uid": bob}, "get": here, "documents": docs})
			add(c.create, map[string]any{"auth": map[string]any{"uid": bob}, "documents": docs,
				"writes": []any{map[string]any{"create": fresh, "data": map[string]any{"owner": bob}}}})
		}
	}
	src.WriteString("  }\n}\n")
	rulesDir := thereImportRules(t, src.String())
	dir := t.TempDir()
	casesFile, answersFile := filepath.Join(dir, "cases.jsonl"), filepath.Join(dir, "answers.jsonl")
	thereWriteLines(t, casesFile, cases)
	thereWriteLines(t, answersFile, answers)
	var out, errOut bytes.Buffer
	err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesFile, "-firestore", answersFile, rulesDir}, &out, &errOut)
	var report replayReport
	if jsonErr := json.Unmarshal(out.Bytes(), &report); jsonErr != nil {
		t.Fatalf("rules replay: %v, %v\n%s\n%s", err, jsonErr, out.String(), errOut.String())
	}
	if err != nil || report.Cases != len(cases) || report.Agree != len(cases) {
		t.Errorf("rules replay: %v, %d of %d cases agree with Firestore:\n%s\n%s", err, report.Agree, len(cases), out.String(), src.String())
	}
}
