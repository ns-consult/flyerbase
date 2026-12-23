package query

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	q, err := Query{Collection: "/cities/", Where: []Filter{{Field: "pop", Op: ">", Value: 1.0}}}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if q.Collection != "cities" || q.Limit != DefaultLimit || len(q.OrderBy) != 1 || q.OrderBy[0] != (Order{Field: "pop", Direction: "asc"}) {
		t.Fatalf("%+v", q)
	}
	bad := []Query{
		{Collection: "cities/sf"},
		{Collection: ""},
		{Collection: "c", Limit: MaxLimit + 1},
		{Collection: "c", StartAt: "x", StartAfter: "y"},
		{Collection: "c", OrderBy: []Order{{Field: "a"}, {Field: "a"}}},
		{Collection: "c", OrderBy: []Order{{Field: "a", Direction: "up"}}},
		{Collection: "c", Where: []Filter{{Field: "a'; drop", Op: "==", Value: 1}}},
		{Collection: "c", Where: []Filter{{Field: "a", Op: "in", Value: []any{}}}},
		{Collection: "c", Where: []Filter{{Field: "a", Op: "in", Value: "x"}}},
		{Collection: "c", Where: []Filter{{Field: "a", Op: "array-contains", Value: 1}, {Field: "b", Op: "array-contains", Value: 1}}},
	}
	for _, b := range bad {
		if _, err := b.Normalize(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", b, err)
		}
	}
}

func TestCompileKeepsValuesOutOfSQL(t *testing.T) {
	c, err := Compile(Query{Collection: "c", Where: []Filter{{Field: "a.b", Op: "==", Value: "x'); drop table t; --"}}}, "documents", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.SQL, "drop") || !strings.Contains(c.SQL, "data #> '{a,b}'") {
		t.Fatal(c.SQL)
	}
	if _, err := Compile(Query{Collection: "c", Where: []Filter{{Field: "a", Op: "<", Value: []any{1}}}}, "documents", nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	c := Cursor{Path: "c/1", Values: nil}
	got, err := DecodeCursor(c.Encode())
	if err != nil || got.Path != "c/1" {
		t.Fatal(got, err)
	}
	if _, err := DecodeCursor("!!"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Compile(Query{Collection: "c", StartAfter: c.Encode(), OrderBy: []Order{{Field: "a"}}}, "documents", nil); !errors.Is(err, ErrInvalid) {
		t.Fatal("cursor with the wrong number of values accepted")
	}
}

func TestFieldPath(t *testing.T) {
	good := []struct {
		in        string
		segs      []string
		canonical string
	}{
		{"a", []string{"a"}, "a"},
		{"a.b_c.d-e", []string{"a", "b_c", "d-e"}, "a.b_c.d-e"},
		{"`a`.b", []string{"a", "b"}, "a.b"},
		{"`a b`.`x.y`", []string{"a b", "x.y"}, "`a b`.`x.y`"},
		{"`it's`", []string{"it's"}, "`it's`"},
		{"`tick\\``.`back\\\\slash`", []string{"tick`", `back\slash`}, "`tick\\``.`back\\\\slash`"},
		{"`ünï`.`1st`", []string{"ünï", "1st"}, "`ünï`.`1st`"},
		{"`null`", []string{"null"}, "null"},
	}
	for _, g := range good {
		segs, err := FieldPath(g.in)
		if err != nil || !slices.Equal(segs, g.segs) {
			t.Errorf("%s: %q %v", g.in, segs, err)
			continue
		}
		if got := FormatFieldPath(segs); got != g.canonical {
			t.Errorf("%s: canonical %s, want %s", g.in, got, g.canonical)
		}
		if back, err := FieldPath(FormatFieldPath(segs)); err != nil || !slices.Equal(back, segs) {
			t.Errorf("%s: round trip %q %v", g.in, back, err)
		}
	}
	for _, bad := range []string{"", ".", "a.", ".a", "a..b", "a b", "1a", "``", "`a", "`a`b", "a.`b", "`a\\", "`a\x00b`"} {
		if _, err := FieldPath(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestQuotedFieldsCompileToLiterals(t *testing.T) {
	q := Query{Collection: "c",
		Where:   []Filter{{Field: "`a'; drop table t; --`", Op: "==", Value: 1}},
		OrderBy: []Order{{Field: "`b\\\\\"c`"}}}
	c, err := Compile(q, "documents", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`(data #> E'{"a''; drop table t; --"}')`, `(data #> E'{"b\\\\\\"c"}')`} {
		if !strings.Contains(c.SQL, want) {
			t.Errorf("missing %s in\n%s", want, c.SQL)
		}
	}
	// Plain paths keep the form that existing expression indexes hold.
	c, _ = Compile(Query{Collection: "c", OrderBy: []Order{{Field: "`a`.b"}, {Field: "NULL"}}}, "documents", nil)
	if !strings.Contains(c.SQL, "(data #> '{a,b}')") || !strings.Contains(c.SQL, `(data #> E'{"NULL"}')`) {
		t.Fatal(c.SQL)
	}
	if c.OrderBy[0].Field != "a.b" {
		t.Fatalf("not canonical: %+v", c.OrderBy)
	}
}

func TestNormalizeCompositeAndDocumentID(t *testing.T) {
	f := func(field, op string, v any) Filter { return Filter{Field: field, Op: op, Value: v} }
	q, err := Query{Collection: "c", OrderBy: []Order{{Field: "a"}, {Field: "b"}, {Field: DocumentID, Direction: "desc"}},
		Where: []Filter{{Or: []Filter{f("`a`", ">", 1), {And: []Filter{f(DocumentID, "in", []any{"x", "c/y"}), f("b", "<", 2)}}}}}}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	// The order by document id is last and sets the path's direction.
	if got := q.OrderBy; len(got) != 3 || got[0].Field != "a" || got[1].Field != "b" || got[2].Field != DocumentID || !q.PathDesc() || len(q.FieldOrders()) != 2 {
		t.Fatalf("%+v", got)
	}
	if v := q.Where[0].Or[1].And[0].Value.([]any); v[0] != "c/x" || v[1] != "c/y" {
		t.Fatalf("ids not made paths: %v", v)
	}
	if d := q.Disjuncts(); len(d) != 2 || len(d[1]) != 2 {
		t.Fatalf("%+v", d)
	}

	many := make([]Filter, 6)
	for i := range many {
		many[i] = f("a", "==", i)
	}
	bad := []Query{
		{Collection: "c", Where: []Filter{{}}},
		{Collection: "c", Where: []Filter{{Or: []Filter{}}}},
		{Collection: "c", Where: []Filter{{Or: []Filter{f("a", "==", 1)}, And: []Filter{f("a", "==", 1)}}}},
		{Collection: "c", Where: []Filter{{Field: "a", Op: "==", Or: []Filter{f("a", "==", 1)}}}},
		// 6 x 6 disjunctions.
		{Collection: "c", Where: []Filter{{Or: many}, {Or: many}}},
		// 2 x 16 in values.
		{Collection: "c", Where: []Filter{{Or: []Filter{f("a", "==", 1), f("b", "==", 1)}}, f("c", "in", make([]any, 16))}},
		{Collection: "c", Where: []Filter{{Or: []Filter{f("a", "==", 1), f("b", "==", 1)}}, f("c", "not-in", []any{1})}},
		{Collection: "c", Where: []Filter{{Or: []Filter{f("t", "array-contains", 1), f("b", "==", 1)}}, f("u", "array-contains", 2)}},
		{Collection: "c", Where: []Filter{f(DocumentID, "array-contains", "x")}},
		{Collection: "c", Where: []Filter{f(DocumentID, "==", 3)}},
		{Collection: "c", Where: []Filter{f(DocumentID, "==", "c/x/y")}},
		{CollectionGroup: "c", Where: []Filter{f(DocumentID, "==", "x")}},
		{Collection: "c", OrderBy: []Order{{Field: DocumentID}, {Field: "a"}}},
		{Collection: "c", OrderBy: []Order{{Field: DocumentID}}, Where: []Filter{f("a", ">", 1)}},
	}
	for _, b := range bad {
		if _, err := b.Normalize(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", b, err)
		}
	}
	// One array-contains in each disjunction is fine.
	if _, err := (Query{Collection: "c", Where: []Filter{{Or: []Filter{f("t", "array-contains", 1), f("u", "array-contains", 1)}}}}).Normalize(); err != nil {
		t.Fatal(err)
	}
}

func TestFilterJSON(t *testing.T) {
	in := `[{"or":[{"field":"a","op":"==","value":null},{"and":[{"field":"__name__","op":"!=","value":"c/x"}]}]}]`
	var fs []Filter
	if err := json.Unmarshal([]byte(in), &fs); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(fs)
	if out := strings.TrimSpace(buf.String()); out != in {
		t.Fatalf("%s", buf.String())
	}
}
