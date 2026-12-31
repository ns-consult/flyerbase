package dataapi

import "testing"

// A value whose key is only known when the request comes is matched as the text
// that it is, and a rule that puts it into a list is reported.
func TestLookedUpTextMatchesAndLists(t *testing.T) {
	uid, id := findKeyOfMapID("person"), findKeyOfMapID("row")
	get := "get(/databases/$(database)/documents/catalog/$(id)).data"
	load := func(cond string) findKeyOfMapEnv {
		return findKeyOfMapLoad(t, "    match /rows/{id} { allow get: if "+cond+"; }\n    match /catalog/{id} { allow delete; }")
	}
	for _, value := range []string{
		"resource.data.m[request.auth.uid]", "resource.data.m.get(request.auth.uid, 'none')", "request.auth.token.m[request.auth.uid]", get + ".m[request.auth.uid]",
	} {
		for _, form := range []struct {
			cond string
			want map[any]bool
		}{
			{value + ".matches('sto.*')", map[any]bool{"stop": true, "go": false}},
			{"!" + value + ".matches('sto.*')", map[any]bool{"stop": false, "go": true, "a stop": true, `"stop"`: true}},
			{"!" + value + ".matches('stop')", map[any]bool{"stop": false, "go": true}},
			{"!" + value + ".matches('[0-9]+')", map[any]bool{"42": false, "x": true}},
		} {
			e := load(form.cond)
			e.requireFull()
			form.want[int64(42)], form.want[nil], form.want[true] = false, false, false // no text is an error
			for in, want := range form.want {
				doc := map[string]any{"m": map[string]any{uid: in}}
				if got := e.decide("get", "rows/"+id, uid, doc, map[string]map[string]any{"catalog/" + id: doc}, doc, nil); got != want {
					t.Errorf("%s for %#v: got %t, want %t", form.cond, in, got, want)
				}
			}
		}
	}
	v := "resource.data.m[request.auth.uid]"
	for _, cond := range []string{
		"!(id in [" + v + "])", "!(resource.data.id in ['a', " + v + "])", "!(resource.data.l.hasAny([" + v + "]))", "!([" + v + "].hasAny(resource.data.l))",
	} {
		e := load(cond)
		if len(e.res.Report.Issues) != 1 {
			t.Errorf("%s: %s", cond, e.res.Report.Markdown())
		}
		doc := map[string]any{"id": id, "l": []any{id}, "m": map[string]any{uid: id}}
		if e.decide("get", "rows/"+id, uid, nil, nil, doc, nil) {
			t.Errorf("%s let somebody in", cond)
		}
	}
}
