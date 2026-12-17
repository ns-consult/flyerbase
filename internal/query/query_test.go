package query

import (
	"errors"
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
