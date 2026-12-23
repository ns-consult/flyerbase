package query

import (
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
