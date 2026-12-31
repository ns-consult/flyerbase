package firestore

import (
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// In Firestore a set may be asked about a list or a set, and a list about a
// list alone: ['a'].hasAll(diff.affectedKeys()) is an error, also under a not.
func TestListAskedAboutASet(t *testing.T) {
	changed := "request.resource.data.diff(resource.data).affectedKeys()"
	allows := func(cond string) (reported, allowed bool) {
		t.Helper()
		res, err := Translate("rules_version = '2';\nservice cloud.firestore { match /databases/{database}/documents { match /c/{id} { allow update: if "+cond+"; } } }", DefaultOptions())
		if err != nil {
			t.Fatal(cond, err)
		}
		if len(res.Report.Issues) > 0 {
			return true, false
		}
		dir := t.TempDir()
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatal(cond, err)
		}
		m, err := LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		token := map[string]any{"roles": []any{"x"}}
		old := map[string]any{"l": []any{"x"}, "x": int64(1)}
		next := map[string]any{"l": []any{"x"}, "x": int64(2)}
		ref, rctx, err := m.Request(Op{Path: "c/a", UID: "u", Token: token, Old: old, Next: next})
		if err != nil {
			return false, false
		}
		user := rules.Ref{Type: "User", ID: "u", Properties: map[string]any{"uid": "u", "token": m.ShapeToken(token)}}
		r, err := rules.New(rs).Evaluate(t.Context(), rules.Request{Subject: user, Action: "update", Resource: ref, Context: rctx})
		return false, err == nil && r.Allow
	}
	for _, list := range []string{"['x', 'y']", "resource.data.l", "resource.data.keys()", "request.auth.token.roles", "request.auth.token.get('roles', [])", "(resource.data.x == 1 ? ['x', 'y'] : ['x'])"} {
		for _, set := range []string{changed, "['x'].toSet()", "resource.data.l.toSet()", "(resource.data.x == 1 ? " + changed + " : ['x'].toSet())"} {
			for _, ask := range []string{"hasAll", "hasAny", "hasOnly"} {
				for _, not := range []string{"", "!"} {
					cond := not + "(" + list + "." + ask + "(" + set + "))"
					if _, yes := allows(cond); yes {
						t.Errorf("%s lets somebody in", cond)
					}
				}
			}
		}
	}
	for _, cond := range []string{changed + " in [['x']]", "[" + changed + "].hasAny([['x']])"} {
		if reported, _ := allows(cond); !reported {
			t.Errorf("%s is not reported", cond)
		}
	}
	for cond, want := range map[string]bool{
		changed + ".hasOnly(['x', 'y'])":                                 true,
		changed + ".hasOnly(['x'].toSet())":                              true,
		changed + ".hasAny(resource.data.l)":                             true,
		"['x', 'y'].toSet().hasAll(" + changed + ")":                     true,
		"!['x', 'y'].toSet().hasAll(" + changed + ")":                    false,
		"resource.data.l.toSet().hasOnly(['x'])":                         true,
		"(resource.data.x == 1 ? " + changed + " : []).hasOnly(['x'])":   true,
		"(resource.data.x == 1 ? ['x'] : ['y']).hasAll(resource.data.l)": true,
	} {
		if reported, yes := allows(cond); reported || yes != want {
			t.Errorf("%s: reported %t, allowed %t, want %t", cond, reported, yes, want)
		}
	}
}

func TestListAskedAboutASetSaysWhatToWrite(t *testing.T) {
	res, err := Translate("rules_version = '2';\nservice cloud.firestore { match /databases/{database}/documents { match /c/{id} { allow update: if ['a'].hasAll(request.resource.data.diff(resource.data).affectedKeys()); } } }", DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Issues) != 1 || !strings.Contains(res.Report.Issues[0].Msg, "toSet()") {
		t.Fatalf("got %v", res.Report.Issues)
	}
}
