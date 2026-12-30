package firestore_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const roleLookupPerson = "get(/databases/$(database)/documents/people/pat).data"

// roleLookupAsk is one request to read c<N>/<id>.
type roleLookupAsk struct {
	uid, id string
	claims  map[string]any
	doc     map[string]any
	types   map[string]string
	person  map[string]any
}

func roleLookupDecide(t *testing.T, res *firestore.Result, eng *rules.Engine, coll string, a roleLookupAsk) bool {
	t.Helper()
	stored := map[string]map[string]any{"people/pat": a.person}
	eng.Loader = newRoleLookupLoader(res.Manifest, stored)
	ref, rctx, err := res.Manifest.Request(firestore.Op{
		Path: coll + "/" + a.id, Old: a.doc, OldTypes: a.types, UID: a.uid, Token: a.claims,
		Read: func(p string) (map[string]any, error) { return stored[p], nil },
	})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{Subject: roleLookupUser(res.Manifest, a.uid, a.claims), Action: "get", Resource: ref, Context: rctx})
	if err != nil {
		t.Fatalf("Evaluate %s for %+v: %v", coll, a, err)
	}
	return d.Allow
}

func roleLookupUser(m *firestore.Manifest, uid string, claims map[string]any) rules.Ref {
	props := map[string]any{"uid": uid, "roles": []any{}, "emailVerified": true}
	if shaped := m.ShapeToken(claims); shaped != nil {
		props["token"] = shaped
	}
	return rules.Ref{Type: "User", ID: "fb-1", Properties: props}
}

// roleLookupMust imports a match c<N> for each condition, all of which have to
// be translated.
func roleLookupMust(t *testing.T, action string, conds []string) (*firestore.Result, *rules.Engine) {
	t.Helper()
	var lines []string
	for i, c := range conds {
		lines = append(lines, fmt.Sprintf("    match /c%d/{id} { allow %s: if %s; }", i, action, c))
	}
	res, eng := roleLookupImport(t, strings.Join(lines, "\n"))
	if r := res.Report; r.Translated != r.Allows || r.Partial != 0 || len(r.Issues) != 0 {
		t.Fatalf("not all of the rules were translated:\n%s", r.Markdown())
	}
	return res, eng
}

// roleLookupGone is the value of a map that lacks the key.
type roleLookupGone struct{}

// TestRoleLookupKeysLetterForLetter looks keys up that differ from others in
// the map only by a capital, a space, a slash or the like: a key is what it is,
// wherever it and the map come from. An empty key is one too, and one that isn't
// there. So is a value: Editor isn't editor.
func TestRoleLookupKeysLetterForLetter(t *testing.T) {
	const role = "editor"
	places := []struct {
		expr string
		put  func(a *roleLookupAsk, m map[string]any)
	}{
		{"resource.data.roles", func(a *roleLookupAsk, m map[string]any) { a.doc["roles"] = m }},
		{"resource.data.team.roles", func(a *roleLookupAsk, m map[string]any) { a.doc["team"] = map[string]any{"roles": m} }},
		{"request.auth.token.roles", func(a *roleLookupAsk, m map[string]any) { a.claims["roles"] = m }},
		{"request.auth.token.team.roles", func(a *roleLookupAsk, m map[string]any) { a.claims["team"] = map[string]any{"roles": m} }},
		{roleLookupPerson + ".roles", func(a *roleLookupAsk, m map[string]any) { a.person["roles"] = m }},
	}
	keys := []struct {
		expr string
		put  func(a *roleLookupAsk, k string)
	}{
		{"request.auth.uid", func(a *roleLookupAsk, k string) { a.uid = k }},
		{"request.auth.token.key", func(a *roleLookupAsk, k string) { a.claims["key"] = k }},
		{"request.auth.token.at.key", func(a *roleLookupAsk, k string) { a.claims["at"] = map[string]any{"key": k} }},
		{"resource.data.key", func(a *roleLookupAsk, k string) { a.doc["key"] = k }},
		{"resource.data.at.key", func(a *roleLookupAsk, k string) { a.doc["at"] = map[string]any{"key": k} }},
		{roleLookupPerson + ".key", func(a *roleLookupAsk, k string) { a.person["key"] = k }},
		{"id", func(a *roleLookupAsk, k string) { a.id = k }},
		{"resource.id", func(a *roleLookupAsk, k string) { a.id = k }},
	}
	word := fmt.Sprintf("ab%dcd", 10+rand.IntN(90))
	texts := []string{
		word, strings.ToUpper(word), strings.ToUpper(word[:1]) + word[1:], word + "." + word,
		// The name of a document has none of what follows here.
		word + "/x", "/" + word, " " + word, word + " ", word + "\t", word + "\n", "a  b", "a b", "", " ", "ä" + word, "a\u0308" + word, "it's", `"` + word + `"`, `a\b`,
		"0", "*", "$(" + word + ")", "roles", "key", "漢字", "null",
	}
	values := []any{role, "Editor", "EDITOR", " editor", "editor ", "editor.", "", "null", nil, int64(3), true, []any{role}, map[string]any{role: role}, "s:editor", `"editor"`, roleLookupGone{}, roleLookupGone{}, roleLookupGone{}}
	for _, m := range places {
		for _, k := range keys {
			at, or := m.expr+"["+k.expr+"]", m.expr+".get("+k.expr+", 'editor')"
			res, eng := roleLookupMust(t, "get", []string{
				at + " == 'editor'", at + " != 'editor'", "!(" + at + " == 'editor')", at + " in ['editor', 'owner']", "!(" + at + " in ['editor', 'owner'])",
				at + " is string", at + " == null", or + " == 'editor'", or + " != 'editor'", m.expr + ".get(" + k.expr + ", null) == null",
				m.expr + ".get(" + k.expr + ", 'Editor') == 'editor'", at + " == 'editor' || true",
			})
			for i, key := range texts {
				if i > 3 && strings.HasSuffix(k.expr, "id") && k.expr != "request.auth.uid" || key == "" && k.expr == "request.auth.uid" {
					continue
				}
				for range 3 {
					v := values[rand.IntN(len(values))]
					// The others in the map are like this key, and say the opposite.
					decoy := any(role)
					if v == any(role) {
						decoy = "viewer"
					}
					roles := map[string]any{}
					for _, other := range slices.Concat(texts, []string{strings.ToLower(key), strings.ToUpper(key), strings.TrimSpace(key), strings.ReplaceAll(key, "/", "."), "x" + key, key + "x"}) {
						if other != key && other != "" {
							roles[other] = decoy
						}
					}
					_, gone := v.(roleLookupGone)
					// A document has no field with an empty name, but a claim can.
					if key == "" && !strings.Contains(m.expr, "token") {
						gone = true
					}
					if !gone {
						roles[key] = v
					}
					a := roleLookupAsk{uid: "somebody", id: "some", claims: map[string]any{}, doc: map[string]any{"title": "x"}, person: map[string]any{"title": "x"}}
					m.put(&a, roles)
					k.put(&a, key)
					is := !gone && v == any(role)
					isText := false
					if !gone {
						_, isText = v.(string)
					}
					want := []bool{is, !gone && !is, !gone && !is, is, !gone && !is, isText, !gone && v == nil, gone || is, !gone && !is, gone || v == nil, is, true}
					for i, w := range want {
						if got := roleLookupDecide(t, res, eng, fmt.Sprintf("c%d", i), a); got != w {
							t.Errorf("rule %d of %s with the key %q, there: %v, value %#v: got %v, want %v", i, at, key, !gone, v, got, w)
						}
					}
				}
			}
			if t.Failed() {
				return
			}
		}
	}
}

// TestRoleLookupDefaultsKeepNull has null, and other values that are easily
// taken for nothing, stay what they are beside a default, in each place.
func TestRoleLookupDefaultsKeepNull(t *testing.T) {
	uid := fmt.Sprintf("u%d", 1000+rand.IntN(9000))
	exprs := []string{"resource.data.m", "resource.data.in.m", "request.auth.token.m", "request.auth.token.in.m", roleLookupPerson + ".m", roleLookupPerson + ".in.m", "resource.data", "request.auth.token", roleLookupPerson}
	defaults := []struct {
		text string
		v    any
	}{{"'editor'", "editor"}, {"''", ""}, {"7", int64(7)}, {"0", int64(0)}, {"true", true}, {"false", false}, {"null", nil}}
	type cond struct {
		expr string
		def  any
		is   any
	}
	var conds []cond
	var text []string
	for _, e := range exprs {
		for _, d := range defaults {
			for _, is := range defaults {
				conds = append(conds, cond{e, d.v, is.v})
				text = append(text, fmt.Sprintf("%s.get(request.auth.uid, %s) == %s", e, d.text, is.text))
			}
		}
	}
	res, eng := roleLookupMust(t, "get", text)
	for _, v := range []any{nil, "", int64(0), false, "editor", int64(7), true, []any{}, map[string]any{}, roleLookupGone{}} {
		_, gone := v.(roleLookupGone)
		m := map[string]any{"other": "x"}
		if !gone {
			m[uid] = v
		}
		whole := maps.Clone(m)
		whole["m"], whole["in"] = m, map[string]any{"m": m}
		a := roleLookupAsk{uid: uid, id: "x", claims: whole, doc: whole, person: whole}
		for i, c := range conds {
			has := v
			if gone {
				has = c.def
			}
			want := false
			switch has.(type) {
			case []any, map[string]any:
			default:
				want = has == c.is
			}
			if got := roleLookupDecide(t, res, eng, fmt.Sprintf("c%d", i), a); got != want {
				t.Errorf("%s with %#v (there: %v): got %v, want %v", text[i], v, !gone, got, want)
			}
		}
	}
}

// roleLookupLets tells whether f, by itself, lets doc through. known is false
// for a filter that this test can't work out.
func roleLookupLets(f *rules.Filter, doc map[string]any) (lets, known bool) {
	find := func(fs []rules.Filter, want bool) (bool, bool) {
		all := true
		for _, f := range fs {
			l, k := roleLookupLets(&f, doc)
			if k && l == want {
				return true, true
			}
			all = all && k
		}
		return false, all
	}
	var v any = doc
	for name := range strings.SplitSeq(f.Field, ".") {
		m, _ := v.(map[string]any)
		v = m[name]
	}
	switch {
	case f.Const != nil:
		return *f.Const, true
	case len(f.And) > 0:
		no, k := find(f.And, false)
		return !no, k
	case len(f.Or) > 0:
		return find(f.Or, true)
	case f.Not != nil:
		l, k := roleLookupLets(f.Not, doc)
		return !l, k
	case f.Op == "has":
		return v != nil, true
	case f.Op == "==", f.Op == "!=":
		switch v.(type) {
		case []any, map[string]any:
			return false, false
		}
		return v != nil && (v == f.Value) == (f.Op == "=="), true
	}
	return false, false
}

// TestRoleLookupListPlans has what a list is planned with let no document
// through that the rule keeps out. Nobody asks the rule again for a count.
func TestRoleLookupListPlans(t *testing.T) {
	uid := fmt.Sprintf("u%d", 1000+rand.IntN(9000))
	at, open := "resource.data.roles[request.auth.uid]", "resource.data.open == true"
	conds := []string{
		at + " == 'editor'", at + " != 'banned'", "!(" + at + " == 'banned')", at + " in ['editor', 'owner']", "!(" + at + " in ['banned'])",
		"resource.data.roles.get(request.auth.uid, 'viewer') == 'editor'", "resource.data.roles.get(request.auth.uid, 'banned') != 'banned'",
		"resource.data.roles[request.auth.uid].level >= 2", at + " is string && " + at + " != 'banned'",
		open + " && " + at + " == 'editor'", at + " != 'banned' && " + open, open + " && " + at + " in ['editor']",
		"!(resource.data.open != true || " + at + " != 'editor')", open + " && resource.data.roles.get(request.auth.uid, 'banned') != 'banned'",
		at + " == 'editor' && request.auth.uid != null", "resource.data[request.auth.uid] == 'editor'", at + " == 'editor' || resource.data.owner == request.auth.uid",
		"resource.data.roles[resource.data.key] == 'editor' && " + open, "request.auth.token.roles[resource.data.key] == 'editor' && " + open,
	}
	res, eng := roleLookupMust(t, "read", conds)
	claims := map[string]any{"roles": map[string]any{"good": "editor", "bad": "banned"}}
	var docs []map[string]any
	for _, open := range []any{true, false, roleLookupGone{}} {
		for _, roles := range []any{
			map[string]any{uid: "editor"}, map[string]any{uid: "banned"}, map[string]any{uid: "viewer"}, map[string]any{uid: nil}, map[string]any{uid: int64(3)},
			map[string]any{uid: map[string]any{"level": int64(1)}}, map[string]any{uid: map[string]any{"level": int64(2)}}, map[string]any{"x": "editor"}, map[string]any{}, "editor", []any{uid, "editor"}, nil, roleLookupGone{},
		} {
			doc := map[string]any{"key": "bad", "owner": "x"}
			if _, gone := open.(roleLookupGone); !gone {
				doc["open"] = open
			}
			if _, gone := roles.(roleLookupGone); !gone {
				doc["roles"] = roles
			}
			docs = append(docs, doc)
		}
	}
	for i, c := range conds {
		coll := fmt.Sprintf("c%d", i)
		typ, rctx, err := res.Manifest.ListAs(coll, firestore.Op{UID: uid, Token: claims})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := eng.Plan(t.Context(), rules.PlanRequest{Subject: roleLookupUser(res.Manifest, uid, claims), Action: "list", ResourceType: typ, Context: rctx})
		if err != nil {
			t.Fatalf("a list under %s: %v", c, err)
		}
		if plan.Outcome == rules.PlanAllowAll {
			t.Errorf("a list under %s shows every document", c)
		}
		if plan.Outcome != rules.PlanConditional {
			continue
		}
		for _, doc := range docs {
			for _, p := range plan.Permits {
				if p.Filter == nil {
					continue
				}
				if lets, known := roleLookupLets(p.Filter, doc); lets && known && !roleLookupDecide(t, res, eng, coll, roleLookupAsk{uid: uid, id: "x", claims: claims, doc: doc}) {
					t.Errorf("a list under %s shows %v: filter %+v", c, doc, p.Filter)
				}
			}
		}
	}
}

// TestRoleLookupDoubles has a double be a float, also where it is a whole
// number, and equal to the whole number all the same.
func TestRoleLookupDoubles(t *testing.T) {
	uid := fmt.Sprintf("u%d", 1000+rand.IntN(9000))
	at := "resource.data.levels[request.auth.uid]"
	conds := []string{at + " is int", at + " is float", at + " is number", "!(" + at + " is int)", at + " == 3", at + " != 3", at + " >= 3", at + " > 3", at + " == 3.0"}
	res, eng := roleLookupMust(t, "get", conds)
	for _, c := range []struct {
		v     any
		types map[string]string
		want  []bool
	}{
		{int64(3), nil, []bool{true, false, true, false, true, false, true, false, true}},
		{float64(3), map[string]string{"levels." + uid: "double"}, []bool{false, true, true, true, true, false, true, false, true}},
		{3.5, nil, []bool{false, true, true, true, false, true, true, true, false}},
		{"3", nil, []bool{false, false, false, true, false, true, false, false, false}},
	} {
		a := roleLookupAsk{uid: uid, id: "x", types: c.types, doc: map[string]any{"levels": map[string]any{uid: c.v, "other": "x"}}}
		for i, w := range c.want {
			if got := roleLookupDecide(t, res, eng, fmt.Sprintf("c%d", i), a); got != w {
				t.Errorf("%s with %#v %v: got %v, want %v", conds[i], c.v, c.types, got, w)
			}
		}
	}
}
