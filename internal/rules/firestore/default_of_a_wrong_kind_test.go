package firestore

import (
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestDefaultOnlyForAMissingField: map.get() gives its default only if the field
// isn't there. A field of another kind than the default is there, and Firestore
// refuses the rule that uses it. The answers are those of Google's emulator.
func TestDefaultOnlyForAMissingField(t *testing.T) {
	docs := map[string]map[string]any{
		"list": {"a": []any{"x"}}, "empty": {"a": []any{}}, "missing": {}, "text": {"a": "q"}, "number": {"a": int64(3)},
		"map": {"a": map[string]any{"q": "x"}}, "null": {"a": nil}, "bool": {"a": false},
	}
	for _, tc := range []struct{ cond, yes string }{
		{"D.get('a', ['x']).hasAny(['x'])", "list missing"},
		{"'x' in D.get('a', ['x'])", "list missing"},
		{"D.get('a', ['x']).hasOnly(['x'])", "list missing empty"},
		{"D.get('a', ['x']).hasAll(['x'])", "list missing"},
		{"D.get('a', 'x') == 'x'", "missing"},
		{"D.get('a', 5) == 5", "missing"},
		{"D.get('a', 5) < 6", "missing number"},
		{"D.get('a', true)", "missing"},
		{"!D.get('a', false)", "missing bool"},
	} {
		for _, data := range []string{"resource.data", "resource.data.m", "request.resource.data", "request.resource.data.m", "request.auth.token"} {
			action := "get"
			if strings.HasPrefix(data, "request.resource") {
				action = "create"
			}
			res, err := Translate("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n    match /c/{id} { allow "+
				action+": if "+strings.ReplaceAll(tc.cond, "D.", data+".")+"; }\n  }\n}\n", DefaultOptions())
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Report.Issues) != 0 {
				t.Fatalf("%s of %s: %+v", tc.cond, data, res.Report.Issues)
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
			for name, doc := range docs {
				if strings.HasSuffix(data, ".m") {
					doc = map[string]any{"m": doc}
				}
				op := Op{Path: "c/1", UID: "ann", Old: map[string]any{}, Token: map[string]any{}}
				switch {
				case action == "create":
					op.Old, op.Next = nil, doc
				case data == "request.auth.token":
					op.Token = doc
				default:
					op.Old = doc
				}
				ref, rctx, err := m.Request(op)
				if err != nil {
					t.Fatal(err)
				}
				d, err := rules.New(rs).Evaluate(t.Context(), rules.Request{Subject: user("ann", m.ShapeToken(op.Token)), Action: action, Resource: ref, Context: rctx})
				if err != nil && !rules.IsBadInput(err) {
					t.Fatal(err)
				}
				if want := slices.Contains(strings.Fields(tc.yes), name); d.Allow != want {
					t.Errorf("%s of %s with %s: got %v, want %v", tc.cond, data, name, d.Allow, want)
				}
			}
		}
	}
}
