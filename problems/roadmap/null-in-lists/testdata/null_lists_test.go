package query

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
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

// madeUp is v with every string and number in it replaced by one made up for
// this run, the same one each time, so nothing can pass by knowing them.
// The zero stays: it is there to be told apart from false and null.
func madeUp(v any, names map[any]any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			out = append(out, madeUp(e, names))
		}
		return out
	case string, float64:
		if x == 0.0 {
			return x
		}
		if _, ok := names[x]; !ok {
			names[x] = float64(1000 + len(names)*1000 + rand.IntN(1000))
			if _, ok := x.(string); ok {
				names[x] = fmt.Sprintf("s%d", 1000+len(names)*1000+rand.IntN(1000))
			}
		}
		return names[x]
	}
	return v
}

// madeUpField is a field name made up for this run.
func madeUpField() string {
	b := make([]byte, 10)
	for i := range b {
		b[i] = byte('a' + rand.IntN(26))
	}
	return string(b)
}

// withoutNulls is the list's other values.
func withoutNulls(l []any) []any {
	return slices.DeleteFunc(slices.Clone(l), func(v any) bool { return v == nil })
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
		field, beside, names := madeUpField(), madeUpField(), map[any]any{}
		list, value := madeUp(c.list, names), madeUp(c.value, names)
		f := Filter{Field: field, Op: c.op, Value: list}
		data := map[string]any{field: value, beside: 1.0}
		name := fmt.Sprintf("%s=%v %s %v", field, value, c.op, list)
		if got := Match(normalized(t, f), Document{Path: "c/x", Data: data}); got != c.want {
			t.Errorf("%s: match %v, want %v", name, got, c.want)
		}
		// The same inside a composite filter, beside another condition.
		and := Filter{And: []Filter{f, {Field: beside, Op: OpEq, Value: 1.0}}}
		or := Filter{Or: []Filter{and, {Field: beside, Op: OpEq, Value: 2.0}}}
		if got := Match(normalized(t, or), Document{Path: "c/x", Data: data}); got != c.want {
			t.Errorf("%s in a composite filter: match %v, want %v", name, got, c.want)
		}
	}
}

// The SQL for a list with nulls is the SQL for the same list without them,
// so the database and the in-memory match agree. A list of nulls alone still
// compiles, and compares with nothing.
func TestNullInListsSQL(t *testing.T) {
	field := madeUpField()
	compile := func(op string, value any) (string, []any) {
		t.Helper()
		sql, err := Compile(normalized(t, Filter{Field: field, Op: op, Value: value}), "documents", nil)
		if err != nil {
			t.Fatalf("%s %v: %v", op, value, err)
		}
		return sql.SQL, sql.Args
	}
	for _, c := range nullListCases {
		list := madeUp(c.list, map[any]any{}).([]any)
		text, args := compile(c.op, list)
		if rest := withoutNulls(list); len(rest) > 0 {
			wantText, wantArgs := compile(c.op, rest)
			if got, want := fmt.Sprintf("%s %#v", text, args), fmt.Sprintf("%s %#v", wantText, wantArgs); got != want {
				t.Errorf("%s %v: the SQL is\n%s\nand without the nulls it is\n%s", c.op, list, got, want)
			}
			continue
		}
		// Either the same comparison with an empty list, or plain false, which
		// is what array-contains NaN already compiles to.
		one, _ := compile(c.op, []any{"x"})
		none, _ := compile(OpArrayContains, math.NaN())
		if text != one && text != none {
			t.Errorf("%s %v: the SQL is\n%s\nwant\n%s\nwith an empty list, or\n%s", c.op, list, text, one, none)
		}
		for _, a := range args {
			if l, ok := a.([]string); ok && len(l) > 0 {
				t.Errorf("%s %v: the SQL compares with %v, want nothing", c.op, list, l)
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
