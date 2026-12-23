package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRulesImport(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "firestore.rules")
	if err := os.WriteFile(in, []byte(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow read: if resource.data.published == true;
      allow write: if request.auth.uid == request.resource.data.owner && request.resource.data.title.lower() == "x";
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "rules")
	var stdout, stderr bytes.Buffer
	if err := rulesCmd([]string{"import", "-out", out, in}, &stdout, &stderr); err != nil {
		t.Fatal(err, stderr.String())
	}
	for _, want := range []string{"2 allow statements: 1 translated", "| 6 | untranslated |", "Wrote "} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
	stdout.Reset()
	if err := rulesCmd([]string{"check", out}, &stdout, &stderr); err != nil || !strings.Contains(stdout.String(), "valid") {
		t.Fatal(err, stdout.String())
	}
	err := rulesCmd([]string{"import", "-out", out, "-min-coverage", "90", in}, &stdout, &stderr)
	if !errors.Is(err, errCoverage) {
		t.Fatalf("err = %v, want errCoverage", err)
	}
}
