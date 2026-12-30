package query

import (
	"math"
	"testing"
)

func TestInWindow(t *testing.T) {
	cur := func(path string, vals ...any) string {
		var c Cursor
		for _, v := range vals {
			raw, types := `null`, map[string]string(nil)
			switch v := v.(type) {
			case string:
				raw = `"` + v + `"`
			case int:
				raw = map[int]string{1: "1", 5: "5", 9: "9"}[v]
			case float64: // NaN
				raw, types = `"NaN"`, map[string]string{"n": "double"}
			}
			c.Add("n", []byte(raw), types)
		}
		c.Path = path
		return c.Encode()
	}
	doc := func(path string, n any) Document { return Document{Path: path, Data: map[string]any{"n": n}} }
	asc := Query{Collection: "a", OrderBy: []Order{{Field: "n"}}}
	desc := Query{Collection: "a", OrderBy: []Order{{Field: "n", Direction: "desc"}}}
	after := func(q Query, c string) Query { q.StartAfter = c; return q }
	at := func(q Query, c string) Query { q.StartAt = c; return q }
	group := Query{CollectionGroup: "a", OrderBy: []Order{{Field: "n"}}}
	for _, c := range []struct {
		name  string
		q     Query
		until string
		d     Document
		want  bool
	}{
		{"no cursors", asc, "", doc("a/x", 5.0), true},
		{"before the end", asc, cur("a/m", 5), doc("a/x", 1.0), true},
		{"after the end", asc, cur("a/m", 5), doc("a/x", 9.0), false},
		{"the end itself", asc, cur("a/m", 5), doc("a/m", 5.0), true},
		{"beside the end, before", asc, cur("a/m", 5), doc("a/l", 5.0), true},
		{"beside the end, after", asc, cur("a/m", 5), doc("a/n", 5.0), false},
		{"descending, before the end", desc, cur("a/m", 5), doc("a/x", 9.0), true},
		{"descending, after the end", desc, cur("a/m", 5), doc("a/x", 1.0), false},
		{"descending, beside the end", desc, cur("a/m", 5), doc("a/n", 5.0), true},
		{"before the start", after(asc, cur("a/m", 5)), "", doc("a/x", 1.0), false},
		{"after the start", after(asc, cur("a/m", 5)), "", doc("a/x", 9.0), true},
		{"startAfter's own", after(asc, cur("a/m", 5)), "", doc("a/m", 5.0), false},
		{"startAt's own", at(asc, cur("a/m", 5)), "", doc("a/m", 5.0), true},
		// A cursor of values alone: only the database knows what it does with
		// documents that have them.
		{"values alone, the same", after(asc, cur("a/\U0010FFFF", 5)), "", doc("a/x", 5.0), true},
		{"values alone, the same, before all", at(asc, cur("a/", 5)), "", doc("a/x", 5.0), true},
		{"values alone, before", after(asc, cur("a/\U0010FFFF", 5)), "", doc("a/x", 1.0), false},
		{"an object's order", asc, cur("a/m", 5), doc("a/x", map[string]any{}), true},
		{"text after numbers", asc, cur("a/m", 5), doc("a/x", "1"), false},
		{"NaN before numbers", asc, cur("a/m", 5), Document{Path: "a/x", Data: map[string]any{"n": "NaN"}, Types: map[string]string{"n": "double"}}, true},
		{"a number after NaN", asc, cur("a/m", math.NaN()), doc("a/x", 1.0), false},
		{"a group, after the end", group, cur("b/1/a/m", 5), doc("b/2/a/a", 5.0), false},
		{"a group, before the end", group, cur("b/1/a/m", 5), doc("a/z", 5.0), true},
	} {
		q, err := c.q.Normalize()
		if err != nil {
			t.Fatal(c.name, err)
		}
		if got, err := InWindow(q, c.d, c.until); err != nil || got != c.want {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.want)
		}
	}
	q, _ := asc.Normalize()
	for _, bad := range []string{"?", cur("a/m"), cur("a/m", 1, 5)} {
		if _, err := InWindow(q, doc("a/x", 1.0), bad); err == nil {
			t.Errorf("cursor %q was taken", bad)
		}
	}
}
