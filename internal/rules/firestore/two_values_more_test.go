package firestore

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// twoValuesMoreCase is one rule and what Firestore answers for some documents.
type twoValuesMoreCase struct {
	name string
	cond string // the condition of allow get
	// docs has the stored documents and Firestore's answer for each.
	docs []twoValuesMoreDoc
	// mayBeReported says that a rule with a use like this one may also be
	// reported with its line instead of translated. It then lets nobody in.
	mayBeReported bool
}

type twoValuesMoreDoc struct {
	data map[string]any
	want bool
}

// twoValuesMoreHelpers are the functions that the cases call. They take the
// first two lines after the head.
const twoValuesMoreHelpers = `function roles() { return request.auth != null && request.auth.token.roles != null ? request.auth.token.roles : []; }
function pick(flag, a, b) { return flag ? a : b; }`

// twoValuesMoreCheck imports each case by itself and asks for its documents.
func twoValuesMoreCheck(t *testing.T, who rules.Ref, lookups map[string]map[string]any, cases []twoValuesMoreCase) {
	t.Helper()
	for _, c := range cases {
		res, eng := twoValuesImport(t, twoValuesMoreHelpers, "match /things/{id} { allow get: if "+c.cond+"; }")
		eng.Loader = twoValuesLoader(res, lookups)
		r := res.Report
		reported := r.Translated == 0
		switch {
		case reported && !c.mayBeReported:
			t.Errorf("%s: %s isn't translated:\n%s", c.name, c.cond, r.Markdown())
			continue
		case reported:
			if !slices.ContainsFunc(r.Issues, func(i Issue) bool { return i.Line == 6 }) {
				t.Errorf("%s: %s isn't translated, and no issue names its line 6: %+v", c.name, c.cond, r.Issues)
			}
		case r.Translated != r.Allows || len(r.Issues) != 0:
			t.Errorf("%s: %s counts as translated and is reported too:\n%s", c.name, c.cond, r.Markdown())
		}
		for _, d := range c.docs {
			got := twoValuesAsk(t, res, eng, who, "get", Op{Path: "things/1", Old: d.data, Read: twoValuesReadFn(lookups)})
			if want := d.want && !reported; got != want {
				t.Errorf("%s: %s with %v: got %v, want %v (reported: %v)", c.name, c.cond, d.data, got, want, reported)
			}
		}
	}
}

// TestTwoValuesListIsEmpty checks a chosen list against [] and by its size, on
// either side of the comparison: a list with something in it, one without
// anything, and one that isn't there.
func TestTwoValuesListIsEmpty(t *testing.T) {
	aliceID, roleEd, roleVw := twoValuesRand("alice_"), twoValuesRand("ed_"), twoValuesRand("vw_")
	full := map[string]any{"on": true, "tags": []any{roleEd}}
	two := map[string]any{"on": true, "tags": []any{roleEd, roleVw}}
	empty := map[string]any{"on": true, "tags": []any{}}
	other := map[string]any{"on": false, "tags": []any{roleEd}} // [] is picked
	missing := map[string]any{"on": true}
	noFlag := map[string]any{"tags": []any{roleEd}}
	const chosen = "(resource.data.on ? resource.data.tags : [])"
	isEmpty := []twoValuesMoreDoc{{full, false}, {two, false}, {empty, true}, {other, true}, {missing, false}, {noFlag, false}}
	isNot := []twoValuesMoreDoc{{full, true}, {two, true}, {empty, false}, {other, false}, {missing, false}, {noFlag, false}}
	alice := user(aliceID, map[string]any{"roles": []any{roleEd}})
	twoValuesMoreCheck(t, alice, nil, []twoValuesMoreCase{
		// A use that has to be translated, so that a program that reports
		// all of the others doesn't pass.
		{name: "in", cond: fmt.Sprintf("'%s' in %s", roleEd, chosen), docs: []twoValuesMoreDoc{{full, true}, {empty, false}, {other, false}, {missing, false}}},
		{name: "== []", cond: chosen + " == []", docs: isEmpty, mayBeReported: true},
		{name: "[] ==", cond: "[] == " + chosen, docs: isEmpty, mayBeReported: true},
		{name: "!= []", cond: chosen + " != []", docs: isNot, mayBeReported: true},
		{name: "not == []", cond: "!(" + chosen + " == [])", docs: isNot, mayBeReported: true},
		{name: "not != []", cond: "!(" + chosen + " != [])", docs: isEmpty, mayBeReported: true},
		{name: "size() > 0", cond: chosen + ".size() > 0", docs: isNot, mayBeReported: true},
		{name: "size() == 0", cond: chosen + ".size() == 0", docs: isEmpty, mayBeReported: true},
		{name: "not size() > 0", cond: "!(" + chosen + ".size() > 0)", docs: isEmpty, mayBeReported: true},
	})
	for _, c := range []struct {
		name      string
		who       rules.Ref
		is, isNot bool // empty
	}{
		{"somebody with a role", alice, false, true},
		{"somebody with an empty list of roles", user(aliceID, map[string]any{"roles": []any{}}), true, false},
		// Reading a claim that isn't there is an error of the condition.
		{"somebody without the claim", user(aliceID, map[string]any{}), false, false},
		{"a guest", guest, true, false},
	} {
		doc := map[string]any{"title": "x"}
		is, not := []twoValuesMoreDoc{{doc, c.is}}, []twoValuesMoreDoc{{doc, c.isNot}}
		twoValuesMoreCheck(t, c.who, nil, []twoValuesMoreCase{
			{name: c.name, cond: "roles() != []", docs: not, mayBeReported: true},
			{name: c.name, cond: "roles() == []", docs: is, mayBeReported: true},
			{name: c.name, cond: "!(roles() == [])", docs: not, mayBeReported: true},
			{name: c.name, cond: "roles().size() > 0", docs: not, mayBeReported: true},
			{name: c.name, cond: fmt.Sprintf("'%s' in roles()", roleEd), docs: not},
		})
	}
}

// TestTwoValuesNotAList checks in, hasAny, hasAll and hasOnly where the picked
// value is null, a text or a number. Firestore can't decide such a rule, so it
// refuses with and without "!" before it, while the list side goes on working.
func TestTwoValuesNotAList(t *testing.T) {
	aliceID, word, other := twoValuesRand("alice_"), twoValuesRand("w_"), twoValuesRand("o_")
	alice := user(aliceID, nil)
	docs := func(has, lacks bool) []twoValuesMoreDoc {
		return []twoValuesMoreDoc{
			{map[string]any{"on": true, "tags": []any{word}}, has},
			{map[string]any{"on": true, "tags": []any{other}}, lacks},
			{map[string]any{"on": false, "tags": []any{word}}, false},
			{map[string]any{"on": false, "tags": []any{other}}, false},
			{map[string]any{"on": false}, false},
			{map[string]any{"on": true}, false},
		}
	}
	for _, wrong := range []string{"null", "'" + word + "'", "7"} {
		chosen := "(resource.data.on ? resource.data.tags : " + wrong + ")"
		for _, use := range []string{
			fmt.Sprintf("'%s' in %s", word, chosen),
			fmt.Sprintf("%s.hasAny(['%s'])", chosen, word),
			fmt.Sprintf("%s.hasAll(['%s'])", chosen, word),
			fmt.Sprintf("%s.hasOnly(['%s'])", chosen, word),
			fmt.Sprintf("['%s'].hasAny(%s)", word, chosen),
			fmt.Sprintf("['%s'].hasAll(%s)", word, chosen),
			fmt.Sprintf("['%s'].hasOnly(%s)", word, chosen),
		} {
			twoValuesMoreCheck(t, alice, nil, []twoValuesMoreCase{
				{name: "a use of a list", cond: use, docs: docs(true, false)},
				{name: "a use of a list under !", cond: "!(" + use + ")", docs: docs(false, true)},
			})
		}
	}
}

// TestTwoValuesPickedTest checks a side that is itself a test, such as a == b:
// where it reads something that isn't there, the rule says no, also for
// "!= true", "== false" and "!".
func TestTwoValuesPickedTest(t *testing.T) {
	alice := user(twoValuesRand("alice_"), map[string]any{"level": int64(3)})
	for _, side := range []struct {
		test    string
		yes, no map[string]any
	}{
		{"resource.data.a == 1", map[string]any{"on": true, "a": int64(1)}, map[string]any{"on": true, "a": int64(2)}},
		{"resource.data.a != 1", map[string]any{"on": true, "a": int64(2)}, map[string]any{"on": true, "a": int64(1)}},
		{"resource.data.a > 1", map[string]any{"on": true, "a": int64(2)}, map[string]any{"on": true, "a": int64(1)}},
		{"!resource.data.a", map[string]any{"on": true, "a": false}, map[string]any{"on": true, "a": true}},
		{"resource.data.a in [1, 2]", map[string]any{"on": true, "a": int64(2)}, map[string]any{"on": true, "a": int64(3)}},
		{"(resource.data.a == 1 && request.auth.token.level == 3)", map[string]any{"on": true, "a": int64(1)}, map[string]any{"on": true, "a": int64(2)}},
	} {
		gone := map[string]any{"on": true}
		off := map[string]any{"on": false} // false is picked
		chosen := "(resource.data.on ? " + side.test + " : false)"
		yes := []twoValuesMoreDoc{{side.yes, true}, {side.no, false}, {gone, false}, {off, false}}
		no := []twoValuesMoreDoc{{side.yes, false}, {side.no, true}, {gone, false}, {off, true}}
		twoValuesMoreCheck(t, alice, nil, []twoValuesMoreCase{
			{name: "== true", cond: chosen + " == true", docs: yes},
			{name: "!= false", cond: chosen + " != false", docs: yes},
			{name: "!= true", cond: chosen + " != true", docs: no},
			{name: "== false", cond: chosen + " == false", docs: no},
			{name: "not == true", cond: "!(" + chosen + " == true)", docs: no},
			{name: "through a function", cond: "pick(resource.data.on, " + side.test + ", false) != true", docs: no},
		})
	}
}

// TestTwoValuesInAPath checks a choice within the path of exists() and get():
// the document that is looked up is the one that the condition picks.
func TestTwoValuesInAPath(t *testing.T) {
	aliceID, bobID := twoValuesRand("alice_"), twoValuesRand("bob_")
	lookups := map[string]map[string]any{
		"people/" + bobID: {"level": int64(3), "banned": true},
	}
	alice := user(aliceID, nil)
	bob := func(on bool) map[string]any { return map[string]any{"on": on, "owner": bobID, "other": aliceID} }
	const chosen = "$(resource.data.on ? resource.data.owner : resource.data.other)"
	const path = "/databases/$(database)/documents/people/" + chosen
	const let = "pick(resource.data.on, resource.data.owner, resource.data.other)"
	const viaCall = "/databases/$(database)/documents/people/$(" + let + ")"
	there := []twoValuesMoreDoc{{bob(true), true}, {bob(false), false}, {map[string]any{"owner": bobID, "other": bobID}, false}}
	gone := []twoValuesMoreDoc{{bob(true), false}, {bob(false), true}, {map[string]any{"owner": aliceID, "other": aliceID}, false}}
	for _, p := range []string{path, viaCall} {
		twoValuesMoreCheck(t, alice, lookups, []twoValuesMoreCase{
			{name: "a choice outside of a path", cond: let + " == '" + bobID + "'", docs: there},
			{name: "exists", cond: "exists(" + p + ")", docs: there, mayBeReported: true},
			{name: "not exists", cond: "!exists(" + p + ")", docs: gone, mayBeReported: true},
			{name: "get", cond: "get(" + p + ").data.level == 3", docs: there, mayBeReported: true},
		})
	}
}

// twoValuesHolds is whether doc is let through by f. ok is false where f has an
// operator that this test doesn't know.
func twoValuesHolds(doc map[string]any, f *rules.Filter) (holds, ok bool) {
	if f == nil {
		return true, true
	}
	if f.Const != nil {
		return *f.Const, true
	}
	if f.Not != nil {
		h, ok := twoValuesHolds(doc, f.Not)
		return !h, ok
	}
	if len(f.And) > 0 || len(f.Or) > 0 {
		parts, stop := f.And, false
		if len(f.Or) > 0 {
			parts, stop = f.Or, true
		}
		known := true
		for i := range parts {
			h, ok := twoValuesHolds(doc, &parts[i])
			if ok && h == stop {
				return stop, true
			}
			known = known && ok
		}
		return !stop, known
	}
	v, has := doc[f.Field]
	switch f.Op {
	case "has", "==", "!=", "in", "contains", "<", "<=", ">", ">=":
		return twoValuesMatchesFilter(doc, f), true
	case "array-contains":
		list, _ := v.([]any)
		return slices.ContainsFunc(list, func(e any) bool { return twoValuesEqual(e, f.Value) }), true
	case "array-contains-any":
		list, _ := v.([]any)
		any1, _ := f.Value.([]any)
		return slices.ContainsFunc(list, func(e any) bool {
			return slices.ContainsFunc(any1, func(w any) bool { return twoValuesEqual(e, w) })
		}), true
	case "number", "int", "type":
		// The documents here have the types that the rules read them with.
		return has, true
	}
	return false, false
}

// TestTwoValuesCount checks what a count or a sum goes by, which is the plan
// of the list rule alone: nothing looks at the documents again. So the plan
// may let through none that the rule refuses, or it can't become a filter.
func TestTwoValuesCount(t *testing.T) {
	aliceID, bobID := twoValuesRand("alice_"), twoValuesRand("bob_")
	roleEd, roleVw := twoValuesRand("ed_"), twoValuesRand("vw_")
	res, eng := twoValuesImport(t,
		twoValuesMoreHelpers,
		`match /bydoc/{id} { allow get, list: if (resource.data.shared == true ? resource.data.team : resource.data.owner) == request.auth.uid; }`,
		`match /byflag/{id} { allow get, list: if (resource.data.shared ? resource.data.team : resource.data.owner) == request.auth.uid; }`,
		`match /bynot/{id} { allow get, list: if !((resource.data.shared ? resource.data.team : resource.data.owner) != request.auth.uid); }`,
		`match /bycall/{id} { allow get, list: if pick(resource.data.shared, resource.data.team, resource.data.owner) == request.auth.uid; }`,
		fmt.Sprintf(`match /bylist/{id} { allow get, list: if '%s' in (resource.data.shared ? resource.data.editors : resource.data.viewers); }`, roleEd),
		`match /bynum/{id} { allow get, list: if (resource.data.shared ? resource.data.high : resource.data.low) >= 20; }`,
		`match /byrole/{id} { allow get, list: if resource.data.role in roles(); }`,
		`match /byside/{id} { allow get, list: if resource.data.owner == (request.auth.token.boss == true ? resource.data.team : request.auth.uid); }`,
		`match /plain/{id} { allow get, list: if resource.data.owner == request.auth.uid; }`,
	)
	twoValuesWhole(t, res)

	docs := map[string]map[string]any{}
	ids := []string{aliceID, bobID}
	for i := range 32 {
		bit := func(n int) int { return i >> n & 1 }
		docs[fmt.Sprintf("d%02d", i)] = map[string]any{
			"shared": bit(0) == 1, "owner": ids[bit(1)], "team": ids[bit(2)],
			"editors": [][]any{{roleVw}, {roleVw, roleEd}}[bit(1)], "viewers": [][]any{{}, {roleEd}}[bit(2)],
			"high": []int64{19, 20}[bit(1)], "low": []int64{19, 21}[bit(2)], "role": []string{roleEd, roleVw}[bit(3)],
		}
		if bit(4) == 1 { // something isn't there
			for _, f := range [][]string{{"shared"}, {"owner", "viewers", "low"}, {"team", "editors", "high"}, {"role"}}[i&3] {
				delete(docs[fmt.Sprintf("d%02d", i)], f)
			}
		}
	}
	filtered := false
	for _, who := range []rules.Ref{
		user(aliceID, map[string]any{"roles": []any{roleEd}, "boss": false}),
		user(bobID, map[string]any{"boss": true}),
		guest,
	} {
		op := Op{}
		if who.Type == "User" {
			op.UID, _ = who.Properties["uid"].(string)
			op.Token, _ = who.Properties["token"].(map[string]any)
		}
		shaped := twoValuesShapeUser(res.Manifest, who, op.Token)
		for coll := range strings.FieldsSeq("bydoc byflag bynot bycall bylist bynum byrole byside plain") {
			typ, rctx, err := res.Manifest.ListAs(coll, op)
			if err != nil {
				t.Fatalf("ListAs(%s): %v", coll, err)
			}
			plan, err := eng.Plan(t.Context(), rules.PlanRequest{Subject: shaped, Action: "list", ResourceType: typ, Context: rctx})
			if err != nil {
				t.Fatalf("Plan(%s): %v", coll, err)
			}
			if !twoValuesCounts(plan) {
				continue // the count is refused
			}
			filtered = filtered || coll == "plain"
			for id, doc := range docs {
				through, known := twoValuesPasses(doc, plan)
				if known && through && !twoValuesAsk(t, res, eng, who, "list", Op{Path: coll + "/" + id, Old: doc}) {
					t.Errorf("a count of %s for %s takes in %v, which the rule refuses; plan %+v", coll, who.ID, doc, plan)
				}
			}
		}
	}
	if !filtered {
		t.Error("a rule without a choice can't be counted any more")
	}
}

// twoValuesCounts is whether a count can go by plan: all of it is a filter.
func twoValuesCounts(plan rules.Plan) bool {
	if plan.Outcome != rules.PlanConditional {
		return plan.Outcome == rules.PlanAllowAll
	}
	for _, r := range slices.Concat(plan.Permits, plan.Forbids) {
		if r.Filter == nil {
			return false
		}
	}
	return true
}

// twoValuesPasses is whether plan lets doc through.
func twoValuesPasses(doc map[string]any, plan rules.Plan) (through, known bool) {
	if plan.Outcome != rules.PlanConditional {
		return plan.Outcome == rules.PlanAllowAll, true
	}
	known = true
	for _, r := range plan.Forbids {
		h, ok := twoValuesHolds(doc, r.Filter)
		if ok && h {
			return false, true
		}
		known = known && ok
	}
	for _, r := range plan.Permits {
		h, ok := twoValuesHolds(doc, r.Filter)
		if ok && h {
			return true, known
		}
		known = known && ok
	}
	return false, known
}
