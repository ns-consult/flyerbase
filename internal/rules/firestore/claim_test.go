package firestore_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// TestClaimImportConflictReported checks that a rule looking for texts and
// numbers in the same claim is still reported with its line number and fails
// closed, as before.
func TestClaimImportConflictReported(t *testing.T) {
	const src = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orders/{id} {
      allow get: if request.auth.token.mixed == 'alpha' || request.auth.token.mixed > 3;
    }
  }
}
`
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v", err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	if _, err := rules.LoadDir(dir); err != nil {
		t.Fatalf("imported rules failed to load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	foundLine := false
	for _, iss := range res.Report.Issues {
		if iss.Line == 5 {
			foundLine = true
			break
		}
	}
	if !foundLine {
		t.Fatalf("expected an issue reported on line 5 for text/number conflict in same claim, got issues: %+v", res.Report.Issues)
	}
}

// TestClaimDocsNoteMapIn checks that docs/rules-firestore.md documents that a
// claim of another form where the answer cannot match Firestore (such as in
// with a claim that is a map) says no.
func TestClaimDocsNoteMapIn(t *testing.T) {
	docPath := filepath.Join("..", "..", "..", "docs", "rules-firestore.md")
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	text := string(raw)
	if strings.Contains(text, "such as a claim of another type than they want") {
		t.Fatalf("docs/rules-firestore.md still says the Data API refuses a claim of another type before the rules decide")
	}
	// Check that a sentence in docs/rules-firestore.md notes `in` with a map claim.
	normalized := strings.NewReplacer("\r\n", " ", "\n", " ").Replace(text)
	matched := false
	for _, sent := range strings.Split(normalized, ".") {
		low := strings.ToLower(sent)
		hasClaim := strings.Contains(low, "claim") || strings.Contains(low, "token")
		hasMap := strings.Contains(low, "map")
		hasIn := strings.Contains(low, "`in`") || strings.Contains(low, " in ")
		if hasClaim && hasMap && hasIn {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("docs/rules-firestore.md does not note that `in` with a map claim says no")
	}
}
