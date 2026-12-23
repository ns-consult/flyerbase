package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// nullListCases are filters with null in their list and what documents they
// match, as Firestore does: null in the list never matches anything, and
// the list's other values match as they would without it.
var nullListCases = []struct {
	op    string
	list  []any
	value any // the document's field
	want  bool
}{
	{OpIn, []any{nil, "a"}, nil, false},
	{OpIn, []any{nil, "a"}, "a", true},
	{OpIn, []any{"a", nil}, "a", true},
	{OpIn, []any{"a", nil}, "b", false},
	{OpIn, []any{7.0, nil, false}, nil, false},
	{OpIn, []any{7.0, nil, false}, false, true},
	{OpIn, []any{7.0, nil, false}, 0.0, false},
	{OpIn, []any{nil}, nil, false},
	{OpIn, []any{nil}, "a", false},
	{OpIn, []any{nil, nil}, nil, false},
	{OpArrayContainsAny, []any{nil, "a"}, []any{nil}, false},
	{OpArrayContainsAny, []any{nil, "a"}, []any{nil, "b"}, false},
	{OpArrayContainsAny, []any{nil, "a"}, []any{"b", "a", nil}, true},
	{OpArrayContainsAny, []any{3.0, nil}, []any{3.0}, true},
	{OpArrayContainsAny, []any{nil}, []any{nil}, false},
	{OpArrayContainsAny, []any{nil}, []any{}, false},
}

func normalized(t *testing.T, fs ...Filter) Query {
	t.Helper()
	q, err := Query{Collection: "c", Where: fs}.Normalize()
	if err != nil {
		t.Fatalf("normalize %v: %v", fs, err)
	}
	return q
}

// The in-memory match, which realtime listeners use.
func TestNullInListsMatch(t *testing.T) {
	for _, c := range nullListCases {
		f := Filter{Field: "v", Op: c.op, Value: c.list}
		data := map[string]any{"v": c.value, "w": 1.0}
		name := fmt.Sprintf("v=%v %s %v", c.value, c.op, c.list)
		if got := Match(normalized(t, f), Document{Path: "c/x", Data: data}); got != c.want {
			t.Errorf("%s: match %v, want %v", name, got, c.want)
		}
		// The same inside a composite filter, beside another condition.
		and := Filter{And: []Filter{f, {Field: "w", Op: OpEq, Value: 1.0}}}
		or := Filter{Or: []Filter{and, {Field: "w", Op: OpEq, Value: 2.0}}}
		if got := Match(normalized(t, or), Document{Path: "c/x", Data: data}); got != c.want {
			t.Errorf("%s in a composite filter: match %v, want %v", name, got, c.want)
		}
	}
}

// listArgs is every value the SQL's list arguments hold, as JSON.
func listArgs(t *testing.T, args []any) []string {
	t.Helper()
	var out []string
	for _, a := range args {
		if l, ok := a.([]string); ok {
			out = append(out, l...)
		}
	}
	return out
}

// The SQL compares only with the list's other values, so the database and
// the in-memory match agree. A list of nulls alone still compiles.
func TestNullInListsSQL(t *testing.T) {
	for _, c := range nullListCases {
		q := normalized(t, Filter{Field: "v", Op: c.op, Value: c.list})
		sql, err := Compile(q, "documents", nil)
		if err != nil {
			t.Errorf("%s %v: %v", c.op, c.list, err)
			continue
		}
		got := listArgs(t, sql.Args)
		for _, v := range got {
			if strings.TrimSpace(v) == "null" {
				t.Errorf("%s %v: the SQL compares with null: %v", c.op, c.list, got)
			}
		}
		for _, v := range c.list {
			if v == nil {
				continue
			}
			want, _ := json.Marshal(v)
			if !strings.Contains(fmt.Sprint(sql.Args...), strings.Trim(string(want), `"`)) {
				t.Errorf("%s %v: the SQL lost %s: %v", c.op, c.list, want, sql.Args)
			}
		}
	}
}

// What null means elsewhere stays: == null matches a null field, a null in
// a nested list or object is a value like any other, and not-in excludes
// the values it lists.
func TestNullOutsideListsStays(t *testing.T) {
	for _, c := range []struct {
		f     Filter
		value any
		want  bool
	}{
		{Filter{Field: "v", Op: OpEq, Value: nil}, nil, true},
		{Filter{Field: "v", Op: OpEq, Value: nil}, "a", false},
		{Filter{Field: "v", Op: OpIn, Value: []any{[]any{nil}}}, []any{nil}, true},
		{Filter{Field: "v", Op: OpIn, Value: []any{map[string]any{"k": nil}}}, map[string]any{"k": nil}, true},
		{Filter{Field: "v", Op: OpNotIn, Value: []any{"a"}}, "a", false},
		{Filter{Field: "v", Op: OpNotIn, Value: []any{"a"}}, "b", true},
	} {
		if got := Match(normalized(t, c.f), Document{Path: "c/x", Data: map[string]any{"v": c.value}}); got != c.want {
			t.Errorf("v=%v %s %v: match %v, want %v", c.value, c.f.Op, c.f.Value, got, c.want)
		}
	}
}
