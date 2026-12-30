package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChangedRulesReplay(t *testing.T) {
	t.Parallel()

	rulesSrc := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }
    match /musttitle/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasAny(['title']);
    }
    match /noop/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0;
    }
    match /changedonly/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['title'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['title']);
    }
    match /allfive/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['a'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['a'])
        && request.resource.data.diff(resource.data).removedKeys().hasOnly(['r'])
        && request.resource.data.diff(resource.data).removedKeys().hasAll(['r'])
        && request.resource.data.diff(resource.data).changedKeys().hasOnly(['c'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['c'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasOnly(['u'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['u'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['a', 'r', 'c'])
        && request.resource.data.diff(resource.data).affectedKeys().hasAll(['a', 'r', 'c']);
    }
  }
}
`
	tmp := t.TempDir()
	rulesPath := filepath.Join(tmp, "firestore.rules")
	if err := os.WriteFile(rulesPath, []byte(rulesSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "imported")
	var importOut, importErr bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", outDir, rulesPath}, &importOut, &importErr); err != nil {
		t.Fatalf("rules import -min-coverage 100 failed: %v\nstdout: %s\nstderr: %s", err, importOut.String(), importErr.String())
	}
	if strings.Contains(importOut.String()+importErr.String(), "approx") {
		t.Fatalf("rules import should not note changedKeys() as approximate:\nstdout: %s\nstderr: %s", importOut.String(), importErr.String())
	}

	// Write raw JSON lines so 1 vs 1.0 and map key order are preserved verbatim.
	casesLines := []string{
		// Update re-sending unchanged owner with new title -> allowed.
		`{"id":"upd-same-owner","auth":{"uid":"alice"},"documents":{"posts/p1":{"owner":"alice","title":"old"}},"writes":[{"update":"posts/p1","data":{"owner":"alice","title":"new"}}]}`,
		// Update changing owner -> denied.
		`{"id":"upd-diff-owner","auth":{"uid":"alice"},"documents":{"posts/p1":{"owner":"alice","title":"old"}},"writes":[{"update":"posts/p1","data":{"owner":"bob","title":"new"}}]}`,
		// Update naming title with same value when title must change -> denied.
		`{"id":"upd-same-title-denied","auth":{"uid":"alice"},"documents":{"musttitle/m1":{"owner":"alice","title":"old"}},"writes":[{"update":"musttitle/m1","data":{"owner":"alice","title":"old"}}]}`,
		// Set re-sending unchanged owner and new title -> allowed.
		`{"id":"set-same-owner","auth":{"uid":"alice"},"documents":{"posts/p2":{"owner":"alice","title":"old"}},"writes":[{"set":"posts/p2","data":{"owner":"alice","title":"new"}}]}`,
		// Value becoming null counts as changed (not unchanged, not removed).
		`{"id":"to-null-changed","auth":{"uid":"alice"},"documents":{"changedonly/c1":{"owner":"alice","title":"old"}},"writes":[{"update":"changedonly/c1","data":{"owner":"alice","title":null}}]}`,
		// Null staying null is unchanged.
		`{"id":"null-same-noop","auth":{"uid":"alice"},"documents":{"noop/n1":{"owner":"alice","val":null}},"writes":[{"update":"noop/n1","data":{"owner":"alice","val":null}}]}`,
		// changedKeys() excludes added keys.
		`{"id":"changed-excludes-added","auth":{"uid":"alice"},"documents":{"changedonly/c2":{"owner":"alice","title":"old"}},"writes":[{"update":"changedonly/c2","data":{"owner":"alice","title":"new","note":"added"}}]}`,
		// changedKeys() excludes removed keys (via set).
		`{"id":"changed-excludes-removed","auth":{"uid":"alice"},"documents":{"changedonly/c3":{"owner":"alice","title":"old","drop":"bye"}},"writes":[{"set":"changedonly/c3","data":{"owner":"alice","title":"new"}}]}`,
		// All five diff key sets in one set write.
		`{"id":"all-five-sets","auth":{"uid":"alice"},"documents":{"allfive/a1":{"r":"old","c":1,"u":{"x":1,"y":2}}},"writes":[{"set":"allfive/a1","data":{"a":null,"c":2,"u":{"y":2.0,"x":1.0}}}]}`,
		// 1 vs 1.0 (top-level, map, list) is unchanged.
		`{"id":"one-equals-one-point-zero","auth":{"uid":"alice"},"documents":{"noop/n2":{"n":1,"m":{"k":1},"l":[0,1]}},"writes":[{"update":"noop/n2","data":{"n":1.0,"m":{"k":1.0},"l":[0.0,1.0]}}]}`,
		// 1 vs 1.5 counts as changed.
		`{"id":"one-vs-one-half-denied","auth":{"uid":"alice"},"documents":{"noop/n3":{"n":1}},"writes":[{"update":"noop/n3","data":{"n":1.5}}]}`,
		// Large integer past 2^53 stays exact.
		`{"id":"large-int-changed","auth":{"uid":"alice"},"documents":{"noop/n4":{"n":9007199254740992}},"writes":[{"update":"noop/n4","data":{"n":9007199254740993}}]}`,
		// Reordered map keys are unchanged.
		`{"id":"map-order-noop","auth":{"uid":"alice"},"documents":{"noop/n5":{"m":{"a":1,"b":2}}},"writes":[{"update":"noop/n5","data":{"m":{"b":2,"a":1}}}]}`,
		// Reordered list elements count as changed.
		`{"id":"list-order-changed","auth":{"uid":"alice"},"documents":{"noop/n6":{"l":[1,2]}},"writes":[{"update":"noop/n6","data":{"l":[2,1]}}]}`,
		// Multi-write batch in replay: second write violates rule -> denied.
		`{"id":"batch-second-denied","auth":{"uid":"alice"},"documents":{"posts/b1":{"owner":"alice","title":"old"},"musttitle/b2":{"owner":"alice","title":"old"}},"writes":[{"update":"posts/b1","data":{"owner":"alice","title":"new"}},{"update":"musttitle/b2","data":{"title":"old"}}]}`,
	}
	answersLines := []string{
		`{"id":"upd-same-owner","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"upd-diff-owner","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"upd-same-title-denied","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"set-same-owner","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"to-null-changed","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"null-same-noop","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"changed-excludes-added","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"changed-excludes-removed","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"all-five-sets","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"one-equals-one-point-zero","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"one-vs-one-half-denied","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"large-int-changed","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"map-order-noop","allowed":true,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"list-order-changed","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
		`{"id":"batch-second-denied","allowed":false,"at":"2026-07-01T12:00:00Z"}`,
	}

	casesPath := filepath.Join(tmp, "cases.jsonl")
	answersPath := filepath.Join(tmp, "answers.jsonl")
	if err := os.WriteFile(casesPath, []byte(strings.Join(casesLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(answersPath, []byte(strings.Join(answersLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var replayOut, replayErr bytes.Buffer
	err := rulesCmd([]string{"replay", "-strict", "-json", "-cases", casesPath, "-firestore", answersPath, outDir}, &replayOut, &replayErr)
	if err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout:\n%s\nstderr:\n%s", err, replayOut.String(), replayErr.String())
	}
	var rep replayReport
	if err := json.Unmarshal(replayOut.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal replay JSON: %v\n%s", err, replayOut.String())
	}
	if rep.Cases != len(casesLines) || rep.Agree != len(casesLines) || len(rep.Rest) != 0 {
		t.Fatalf("replay did not agree on all cases: %+v", rep)
	}
}
