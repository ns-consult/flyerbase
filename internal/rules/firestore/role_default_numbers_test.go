package firestore

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func TestDefaultKeepsLargeWholeNumbers(t *testing.T) {
	for cond, want := range map[string]bool{
		"resource.data.levels.get(request.auth.uid, 9007199254740993) == 9007199254740993": true,
		"resource.data.levels.get(request.auth.uid, 9007199254740993) == 9007199254740992": false,
		"resource.data.levels.get(request.auth.uid, 9007199254740993) != 9007199254740993": false,
		"resource.data.levels.get(request.auth.uid, 5) == 5":                               true,
		"resource.data.levels.get(request.auth.uid, 0.5) == 0.5":                           true,
		"resource.data.levels.get(request.auth.uid, 0.5) != 0.5":                           false,
		"resource.data.levels.get(request.auth.uid, 5.0) == 5":                             true,
		"resource.data.levels.get(request.auth.uid, 0.5) > 0.4":                            true,
		"resource.data.levels.get(request.auth.uid, 0.5) in [0.5, 1.5]":                    true,
	} {
		res, err := Translate("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n    match /c/{id} { allow get: if "+cond+"; }\n  }\n}\n", DefaultOptions())
		if err != nil || len(res.Report.Issues) != 0 {
			t.Fatalf("%s: %v %+v", cond, err, res.Report.Issues)
		}
		dir := t.TempDir()
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		m, err := LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		ref, rctx, err := m.Request(Op{Path: "c/1", UID: "ann", Old: map[string]any{"levels": map[string]any{}}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := rules.New(rs).Evaluate(t.Context(), rules.Request{Subject: user("ann", nil), Action: "get", Resource: ref, Context: rctx})
		if err != nil {
			t.Fatal(err)
		}
		if d.Allow != want {
			t.Errorf("%s: got %v, want %v", cond, d.Allow, want)
		}
	}
}
