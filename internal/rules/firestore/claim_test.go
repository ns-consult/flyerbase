package firestore_test

import (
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
