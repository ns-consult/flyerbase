package firestore_test

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

func TestChangedImportAllFive(t *testing.T) {
	t.Parallel()

	// All five diff key-set methods translate with zero issues across every
	// operation supported for affectedKeys() today, including size() == 0,
	// negation, let bindings, and helper functions.
	src := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    function untouched(k) {
      return k in request.resource.data.diff(resource.data).unchangedKeys();
    }
    match /a/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasOnly(['title', 'body'])
        && !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }
    match /b/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['note'])
        && request.resource.data.diff(resource.data).removedKeys().size() == 0
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['title'])
        && untouched('owner');
    }
    match /c/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        || (
          request.resource.data.diff(resource.data).addedKeys().size() != 0
          && request.resource.data.diff(resource.data).removedKeys().size() > 0
          && request.resource.data.diff(resource.data).changedKeys().size() >= 1
          && request.resource.data.diff(resource.data).unchangedKeys().size() <= 0
        );
    }
    match /d/{id} {
      allow update: if (
        request.resource.data.diff(resource.data).affectedKeys().size() < 1
        && 0 == request.resource.data.diff(resource.data).addedKeys().size()
        && 0 < request.resource.data.diff(resource.data).unchangedKeys().size()
        && 'title' in request.resource.data.diff(resource.data).changedKeys()
        && !('secret' in request.resource.data.diff(resource.data).removedKeys())
      );
    }
    match /e/{id} {
      allow update: if letDiff();
    }
    function letDiff() {
      let d = request.resource.data.diff(resource.data);
      return d.affectedKeys().hasAny(['title'])
        && d.addedKeys().hasAll(['extra'])
        && d.removedKeys().hasAny(['old'])
        && d.changedKeys().hasOnly(['title'])
        && d.unchangedKeys().hasAll(['owner']);
    }
  }
}
`
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v", err)
	}
	if len(res.Report.Issues) != 0 {
		t.Fatalf("expected 0 issues for all five diff methods, got %d: %+v", len(res.Report.Issues), res.Report.Issues)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	if _, err := rules.LoadDir(dir); err != nil {
		t.Fatalf("LoadDir failed on translated diff rules: %v", err)
	}
	if _, err := firestore.LoadManifest(dir); err != nil {
		t.Fatalf("LoadManifest failed on translated diff rules: %v", err)
	}

	// Specifically verify changedKeys() alone emits no approximation note.
	changedOnly := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /items/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['title']);
    }
  }
}
`
	res2, err := firestore.Translate(changedOnly, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate(changedKeys) failed: %v", err)
	}
	if len(res2.Report.Issues) != 0 {
		t.Fatalf("changedKeys() should no longer emit an approximation issue, got: %+v", res2.Report.Issues)
	}
}
