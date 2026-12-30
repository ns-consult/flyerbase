package firestore

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// TestTwoValuesNotAListWithEmpty checks hasAny, hasAll and hasOnly when one
// side is [] (directly or from roles()) and the other side picks a value that
// is not a list. Firestore refuses such a rule, with and without "!".
func TestTwoValuesNotAListWithEmpty(t *testing.T) {
	aliceID, word, other := twoValuesRand("alice_"), twoValuesRand("w_"), twoValuesRand("o_")
	alice := user(aliceID, nil)
	nonEmpty := map[string]any{"on": true, "tags": []any{word}}
	emptyTags := map[string]any{"on": true, "tags": []any{}}
	otherTags := map[string]any{"on": true, "tags": []any{other}}
	wrongSide := map[string]any{"on": false, "tags": []any{word}}
	wrongNoTags := map[string]any{"on": false}
	missingTags := map[string]any{"on": true}

	for _, wrong := range []string{"'" + word + "'", "7"} {
		chosen := "(resource.data.on ? resource.data.tags : " + wrong + ")"
		twoValuesMoreCheck(t, alice, nil, []twoValuesMoreCase{
			// Must translate so a base ruleset that drops every choice fails.
			{
				name: "required non-empty list case",
				cond: fmt.Sprintf("%s.hasAll(['%s'])", chosen, word),
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {otherTags, false}, {wrongSide, false}, {missingTags, false},
				},
			},
			{
				name:          "chosen.hasAll([])",
				cond:          chosen + ".hasAll([])",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "!(chosen.hasAny([]))",
				cond:          "!(" + chosen + ".hasAny([]))",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "chosen.hasOnly([])",
				cond:          chosen + ".hasOnly([])",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{emptyTags, true}, {nonEmpty, false}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "[].hasOnly(chosen)",
				cond:          "[].hasOnly(" + chosen + ")",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "!([].hasAny(chosen))",
				cond:          "!([].hasAny(" + chosen + "))",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "!([].hasAll(chosen))",
				cond:          "!([].hasAll(" + chosen + "))",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, false}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
		})
		// Same with roles() returning [] for a guest.
		twoValuesMoreCheck(t, guest, nil, []twoValuesMoreCase{
			{
				name:          "roles().hasOnly(chosen) as guest",
				cond:          "roles().hasOnly(" + chosen + ")",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
			{
				name:          "chosen.hasAll(roles()) as guest",
				cond:          chosen + ".hasAll(roles())",
				mayBeReported: true,
				docs: []twoValuesMoreDoc{
					{nonEmpty, true}, {emptyTags, true}, {wrongSide, false}, {wrongNoTags, false}, {missingTags, false},
				},
			},
		})
	}
}

// TestTwoValuesMissingResourceInChoice checks that picking a branch that reads
// resource.id or resource.data fails closed when no stored document exists
// (on create or on get of a missing document).
func TestTwoValuesMissingResourceInChoice(t *testing.T) {
	aliceID, tag := twoValuesRand("alice_"), twoValuesRand("tag_")
	aliceBypass := user(aliceID, map[string]any{"bypass": true})
	aliceNoBypass := user(aliceID, map[string]any{"bypass": false})

	type opCheck struct {
		name string
		who  rules.Ref
		act  string
		op   Op
		want bool
	}
	type ruleCase struct {
		name          string
		allow         string
		mayBeReported bool
		checks        []opCheck
	}

	cases := []ruleCase{
		{
			name:  "required create choice",
			allow: `allow create: if (resource == null ? request.resource.data : resource.data).owner == request.auth.uid;`,
			checks: []opCheck{
				{"owner matches", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"owner": aliceID}}, true},
				{"owner differs", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"owner": "other"}}, false},
			},
		},
		{
			name:          "picked resource.id on create",
			allow:         `allow create: if (request.resource.data.useNew ? request.resource : resource).id == id;`,
			mayBeReported: true,
			checks: []opCheck{
				{"useNew=true picks request.resource.id", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"useNew": true}}, true},
				{"useNew=false picks resource.id when resource is null", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"useNew": false}}, false},
			},
		},
		{
			name:          "picked resource.data.get with hasAny on create",
			allow:         fmt.Sprintf(`allow create: if (request.resource.data.useNew ? ['%s'] : resource.data.get('tags', ['%s'])).hasAny(['%s']);`, tag, tag, tag),
			mayBeReported: true,
			checks: []opCheck{
				{"useNew=true picks literal list", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"useNew": true}}, true},
				{"useNew=false picks resource.data.get when resource is null", aliceNoBypass, "create", Op{Path: "things/d1", Next: map[string]any{"useNew": false}}, false},
			},
		},
		{
			name:          "picked resource.data.get with hasAny on get of missing doc",
			allow:         fmt.Sprintf(`allow get: if (request.auth.token.bypass == true ? ['%s'] : resource.data.get('tags', ['%s'])).hasAny(['%s']);`, tag, tag, tag),
			mayBeReported: true,
			checks: []opCheck{
				{"bypass=true on missing doc", aliceBypass, "get", Op{Path: "things/d1"}, true},
				{"bypass=false on missing doc (resource is null)", aliceNoBypass, "get", Op{Path: "things/d1"}, false},
				{"bypass=false on existing empty doc uses default", aliceNoBypass, "get", Op{Path: "things/d1", Old: map[string]any{}}, true},
			},
		},
	}

	for _, tc := range cases {
		res, eng := twoValuesImport(t, "match /things/{id} { "+tc.allow+" }")
		r := res.Report
		reported := r.Translated == 0
		switch {
		case reported && !tc.mayBeReported:
			t.Errorf("%s: rule was not translated:\n%s", tc.name, r.Markdown())
			continue
		case reported:
			if !slices.ContainsFunc(r.Issues, func(i Issue) bool { return i.Line == 4 }) {
				t.Errorf("%s: rule was not translated, and no issue names line 4: %+v", tc.name, r.Issues)
			}
		case r.Translated != r.Allows || len(r.Issues) != 0:
			t.Errorf("%s: rule counts as translated and is reported too:\n%s", tc.name, r.Markdown())
		}
		for _, ck := range tc.checks {
			got := twoValuesAsk(t, res, eng, ck.who, ck.act, ck.op)
			if want := ck.want && !reported; got != want {
				t.Errorf("%s (%s): got %v, want %v (reported=%v)", tc.name, ck.name, got, want, reported)
			}
		}
	}
}

// TestTwoValuesUntranslatableReported checks that uses of a choice whose
// Firestore meaning cannot be kept (ordering texts, joining two choices with
// +, size() of a text branch, comparing a mixed-kind choice with [] or with a
// document field) either give Firestore's answer or are reported with their
// line and not counted as translated.
func TestTwoValuesUntranslatableReported(t *testing.T) {
	alice := user(twoValuesRand("alice_"), nil)
	word := twoValuesRand("w_")
	twoValuesMoreCheck(t, alice, nil, []twoValuesMoreCase{
		// Must translate so a base ruleset that drops every choice fails.
		{
			name: "required text choice",
			cond: fmt.Sprintf("(resource.data.on ? '%s' : 'other') == '%s'", word, word),
			docs: []twoValuesMoreDoc{
				{map[string]any{"on": true}, true},
				{map[string]any{"on": false}, false},
			},
		},
		{
			name:          "ordering two chosen strings",
			cond:          "(resource.data.on ? 'b' : 'c') > 'a'",
			mayBeReported: true,
			docs: []twoValuesMoreDoc{
				{map[string]any{"on": true}, true},
				{map[string]any{"on": false}, true},
			},
		},
		{
			name:          "joining two string choices with +",
			cond:          "(resource.data.a ? 'hi' : 'yo') + (resource.data.b ? '1' : '2') == 'hi1'",
			mayBeReported: true,
			docs: []twoValuesMoreDoc{
				{map[string]any{"a": true, "b": true}, true},
				{map[string]any{"a": true, "b": false}, false},
			},
		},
		{
			name:          "size() with a string branch",
			cond:          "(resource.data.on ? resource.data.tags : 'hello').size() > 0",
			mayBeReported: true,
			docs: []twoValuesMoreDoc{
				{map[string]any{"on": true, "tags": []any{word}}, true},
				{map[string]any{"on": true, "tags": []any{}}, false},
				{map[string]any{"on": false, "tags": []any{}}, true},
			},
		},
		{
			name:          "mixed-kind choice != []",
			cond:          fmt.Sprintf("(resource.data.on ? [] : '%s') != []", word),
			mayBeReported: true,
			docs: []twoValuesMoreDoc{
				{map[string]any{"on": true}, false},
				{map[string]any{"on": false}, true},
			},
		},
		{
			name:          "mixed-kind choice compared with document field",
			cond:          fmt.Sprintf("(resource.data.useText ? '%s' : 42) == resource.data.val", word),
			mayBeReported: true,
			docs: []twoValuesMoreDoc{
				{map[string]any{"useText": true, "val": word}, true},
				{map[string]any{"useText": false, "val": int64(42)}, true},
				{map[string]any{"useText": false, "val": word}, false},
			},
		},
	})
}
