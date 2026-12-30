package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestChangedReplayRest: a replayed batch passes only when each of its writes does, whichever comes first, and
// the sets of fields are those of the Data API for an empty document, several fields, lists and large numbers.
func TestChangedReplayRest(t *testing.T) {
	t.Parallel()
	const src = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }
    match /same/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0;
    }
    match /first/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['a'])
        && request.resource.data.diff(resource.data).affectedKeys().hasAll(['a']);
    }
    match /both/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['a', 'z'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['a', 'z']);
    }
  }
}
`
	const docs = `"documents":{"posts/p":{"owner":"alice","title":"old"},"posts/q":{"owner":"alice","title":"old"},` +
		`"same/s":{"n":{"k":9007199254740992},"l":["a"]},"first/e":{},"first/f":{"x":1},"both/f":{"x":1}}`
	const good, bad = `{"update":"posts/p","data":{"owner":"alice","title":"new"}}`, `{"update":"posts/q","data":{"owner":"bob"}}`
	cases := []struct {
		id, writes string
		allowed    bool
	}{
		{"both-writes-pass", good + `,{"update":"posts/q","data":{"owner":"alice","title":"new"}}`, true},
		{"first-write-fails", bad + `,` + good, false},
		{"last-write-fails", good + `,` + bad, false},
		{"middle-write-fails", good + `,` + bad + `,{"update":"first/e","data":{"a":1}}`, false},
		{"first-field-of-an-empty-document", `{"update":"first/e","data":{"a":1}}`, true},
		{"two-fields-where-one-may-come", `{"update":"first/f","data":{"a":1,"z":1}}`, false},
		{"two-fields-where-both-may-come", `{"update":"both/f","data":{"a":1,"z":1}}`, true},
		{"nothing-changes", `{"set":"same/s","data":{"l":["a"],"n":{"k":9007199254740992}}}`, true},
		{"an-element-once-more", `{"update":"same/s","data":{"l":["a","a"]}}`, false},
		{"a-large-number-in-a-map", `{"update":"same/s","data":{"n":{"k":9007199254740993}}}`, false},
	}
	var lines, answers strings.Builder
	for _, c := range cases {
		lines.WriteString(`{"id":"` + c.id + `","auth":{"uid":"alice"},` + docs + `,"writes":[` + c.writes + "]}\n")
		allowed := "false"
		if c.allowed {
			allowed = "true"
		}
		answers.WriteString(`{"id":"` + c.id + `","allowed":` + allowed + `,"at":"2026-07-01T12:00:00Z"}` + "\n")
	}
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	for name, content := range map[string]string{
		"firestore.rules": src, "cases.jsonl": lines.String(), "answers.jsonl": answers.String(),
	} {
		if err := os.WriteFile(path(name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", path("imported"), path("firestore.rules")}, &out, &errOut); err != nil {
		t.Fatalf("import: %v\n%s\n%s", err, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", path("cases.jsonl"), "-firestore", path("answers.jsonl"), path("imported")}, &out, &errOut)
	if err != nil {
		t.Fatalf("replay: %v\n%s\n%s", err, out.String(), errOut.String())
	}
	var report replayReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("the replay's report: %v\n%s", err, out.String())
	}
	if report.Cases != len(cases) || report.Agree != len(cases) {
		t.Fatalf("the replay agrees on %d of %d cases, want all %d: %s", report.Agree, report.Cases, len(cases), out.String())
	}
}
