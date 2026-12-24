package query

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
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

// nullListWord is a word made up for this run, of any length and mix of
// characters.
func nullListWord() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const all = letters + "0123456789_"
	b := []byte{letters[rand.IntN(len(letters))]}
	for range 5 + rand.IntN(25) {
		b = append(b, all[rand.IntN(len(all))])
	}
	return string(b)
}

// nullListField is a made-up field of one to three segments. Half of the
// segments need backticks in a field path.
func nullListField() []string {
	segs := make([]string, 1+rand.IntN(3))
	for i := range segs {
		segs[i] = nullListWord()
		if rand.IntN(2) == 0 {
			segs[i] += string(" .`/"[rand.IntN(4)]) + nullListWord()
		}
	}
	return segs
}

// nullListValue is a made-up string, number, map or list.
func nullListValue() any {
	switch rand.IntN(4) {
	case 0:
		return nullListWord()
	case 1:
		return map[string]any{nullListWord(): nullListWord()}
	case 2:
		return []any{nullListWord(), float64(rand.IntN(1 << 40))}
	}
	return float64(1 + rand.IntN(1<<40))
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
			names[x] = nullListValue()
		}
		return names[x]
	}
	return v
}

// longer is l with more elements at made-up places: nulls, and other
// made-up values unless l holds nothing but nulls. With full it is as long
// as the list in a filter beside one other condition may be.
func longer(l []any, full bool) []any {
	l = slices.Clone(l)
	onlyNulls := len(withoutNulls(l)) == 0
	more := MaxInValues - 1 - len(l)
	if !full {
		more = rand.IntN(more)
	}
	for range more {
		var v any
		if !onlyNulls && rand.IntN(3) > 0 {
			v = nullListValue()
		}
		l = slices.Insert(l, rand.IntN(len(l)+1), v)
	}
	return l
}

// withoutNulls is the list's other values.
func withoutNulls(l []any) []any {
	return slices.DeleteFunc(slices.Clone(l), func(v any) bool { return v == nil })
}

func normalized(t *testing.T, q Query) Query {
	t.Helper()
	n, err := q.Normalize()
	if err != nil {
		t.Fatalf("normalize %v: %v", q, err)
	}
	return n
}

// nullListShapes are the places a filter can have in a query. In each one
// the query matches a document whose field beside is 1 when f does.
var nullListShapes = map[string]func(f Filter, beside string) []Filter{
	"alone":  func(f Filter, _ string) []Filter { return []Filter{f} },
	"first":  func(f Filter, b string) []Filter { return []Filter{f, {Field: b, Op: OpEq, Value: 1.0}} },
	"second": func(f Filter, b string) []Filter { return []Filter{{Field: b, Op: OpEq, Value: 1.0}, f} },
	"in or": func(f Filter, b string) []Filter {
		return []Filter{{Or: []Filter{{Field: b, Op: OpEq, Value: 2.0}, f}}}
	},
	"in and, in or": func(f Filter, b string) []Filter {
		and := Filter{And: []Filter{f, {Field: b, Op: OpEq, Value: 1.0}}}
		return []Filter{{Or: []Filter{and, {Field: b, Op: OpEq, Value: 2.0}}}}
	},
}

// The in-memory match, which realtime listeners use.
func TestNullInListsMatch(t *testing.T) {
	for _, c := range nullListCases {
		for i, shape := range slices.Repeat(slices.Sorted(maps.Keys(nullListShapes)), 2) {
			where := nullListShapes[shape]
			field, beside, coll, names := nullListField(), nullListWord(), nullListWord(), map[any]any{}
			list, value := longer(madeUp(c.list, names).([]any), i%2 == 0), madeUp(c.value, names)
			if l, ok := value.([]any); ok && len(l) > 0 && c.op == OpArrayContainsAny {
				// More values that the list doesn't have, and nulls.
				for range rand.IntN(10) {
					l = slices.Insert(l, rand.IntN(len(l)+1), []any{nil, nullListValue()}[rand.IntN(2)])
				}
				value = l
			}
			data := value
			for _, seg := range slices.Backward(field) {
				data = map[string]any{seg: data}
			}
			doc := Document{Path: coll + "/" + nullListWord(), Data: data.(map[string]any)}
			doc.Data[beside] = 1.0
			for range rand.IntN(4) {
				doc.Data[nullListWord()] = nullListValue()
			}
			f := Filter{Field: FormatFieldPath(field), Op: c.op, Value: list}
			q := normalized(t, Query{Collection: coll, Where: where(f, beside)})
			if got := Match(q, doc); got != c.want {
				t.Errorf("%s=%v %s %v, %s: match %v, want %v", f.Field, value, c.op, list, shape, got, c.want)
			}
		}
	}
}

// The SQL for a list with nulls is the SQL for the same list without them,
// so the database and the in-memory match agree. A list of nulls alone still
// compiles, and compares with nothing.
func TestNullInListsSQL(t *testing.T) {
	for _, c := range nullListCases {
		for i, shape := range slices.Repeat(slices.Sorted(maps.Keys(nullListShapes)), 2) {
			where := nullListShapes[shape]
			field, beside, coll := FormatFieldPath(nullListField()), nullListWord(), nullListWord()
			group := rand.IntN(2) == 0
			compile := func(op string, value any) (string, []any) {
				t.Helper()
				q := Query{Collection: coll, Where: where(Filter{Field: field, Op: op, Value: value}, beside)}
				if group {
					q.Collection, q.CollectionGroup = "", coll
				}
				sql, err := Compile(normalized(t, q), "documents", nil)
				if err != nil {
					t.Fatalf("%s %v, %s: %v", op, value, shape, err)
				}
				return sql.SQL, sql.Args
			}
			list := longer(madeUp(c.list, map[any]any{}).([]any), i%2 == 0)
			text, args := compile(c.op, list)
			if rest := withoutNulls(list); len(rest) > 0 {
				wantText, wantArgs := compile(c.op, rest)
				if got, want := fmt.Sprintf("%s %#v", text, args), fmt.Sprintf("%s %#v", wantText, wantArgs); got != want {
					t.Errorf("%s %v, %s: the SQL is\n%s\nand without the nulls it is\n%s", c.op, list, shape, got, want)
				}
				// And it does compare with each of them.
				for _, v := range rest {
					js, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(fmt.Sprint(args), string(js)) {
						t.Errorf("%s %v, %s: the SQL doesn't compare with %s:\n%s %v", c.op, list, shape, js, text, args)
					}
				}
				continue
			}
			// Either the same comparison with an empty list, or plain false, which
			// is what array-contains NaN already compiles to.
			one, _ := compile(c.op, []any{"x"})
			none, _ := compile(OpArrayContains, math.NaN())
			if text != one && text != none {
				t.Errorf("%s %v, %s: the SQL is\n%s\nwant\n%s\nwith an empty list, or\n%s", c.op, list, shape, text, one, none)
			}
			for _, a := range args {
				if l, ok := a.([]string); ok && len(l) > 0 {
					t.Errorf("%s %v, %s: the SQL compares with %v, want nothing", c.op, list, shape, l)
				}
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
		if got := Match(normalized(t, Query{Collection: "c", Where: []Filter{c.f}}), Document{Path: "c/x", Data: map[string]any{"v": c.value}}); got != c.want {
			t.Errorf("v=%v %s %v: match %v, want %v", c.value, c.f.Op, c.f.Value, got, c.want)
		}
	}
}
