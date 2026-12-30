package firestore

import (
	"slices"
	"testing"
)

// An untranslated join of two fields compared with a text in quotes or
// request.auth.uid counts as false and is reported, while valid rules in the
// same match and the other side of an || are still imported.
func TestMadeIDsUntranslatedJoinKeepsOtherRules(t *testing.T) {
	res, eng := madeIDsImport(t,
		"match /a/{id} {", // line 4
		"  allow update: if request.resource.data.a + request.resource.data.b == 'foobar';", // line 5
		"  allow create: if id == request.resource.data.a + '-' + request.resource.data.b;", // line 6
		"}",               // line 7
		"match /b/{id} {", // line 8
		"  allow create: if request.resource.data.a + request.resource.data.b == 'foobar' || id == request.resource.data.a + '-' + request.resource.data.b;", // line 9
		"}",               // line 10
		"match /c/{id} {", // line 11
		"  allow update: if request.auth.uid == request.resource.data.a + request.resource.data.b;", // line 12
		"  allow create: if id == request.resource.data.a + '-' + request.resource.data.b;",         // line 13
		"}", // line 14
	)

	var lines []int
	for _, is := range res.Report.Issues {
		if is.Severity != SevUntranslated || is.Msg == "" {
			t.Errorf("unexpected issue: %+v", is)
			continue
		}
		lines = append(lines, is.Line)
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	if !slices.Equal(lines, []int{5, 9, 12}) {
		t.Errorf("reported lines = %v, want [5 9 12]; issues: %+v", lines, res.Report.Issues)
	}
	r := res.Report
	if r.Allows != 5 || r.Translated != 2 || r.Partial != 1 || r.Dropped != 2 {
		t.Errorf("report counts allows=%d translated=%d partial=%d dropped=%d, want 5, 2, 1, 2",
			r.Allows, r.Translated, r.Partial, r.Dropped)
	}

	doc := map[string]any{"a": "foo", "b": "bar"}
	aliceDoc := map[string]any{"a": "ali", "b": "ce"}
	for _, tc := range []struct {
		action, path string
		old, next    map[string]any
		want         bool
	}{
		{"update", "a/foobar", doc, doc, false},
		{"create", "a/foo-bar", nil, doc, true},
		{"create", "a/bar-foo", nil, doc, false},
		{"create", "b/foo-bar", nil, doc, true},
		{"create", "b/foobar", nil, doc, false},
		{"create", "b/bar-foo", nil, doc, false},
		{"update", "c/alice", aliceDoc, aliceDoc, false},
		{"create", "c/foo-bar", nil, doc, true},
		{"create", "c/bar-foo", nil, doc, false},
	} {
		if got := madeIDsMay(t, res, eng, tc.action, tc.path, tc.old, tc.next); got != tc.want {
			t.Errorf("%s %s: allowed=%v, want %v", tc.action, tc.path, got, tc.want)
		}
	}
}
