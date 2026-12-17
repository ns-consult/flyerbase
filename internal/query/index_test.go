package query

import (
	"errors"
	"strings"
	"testing"
)

const indexFile = `{
  "indexes": [
    {"collectionGroup": "cities", "queryScope": "COLLECTION", "fields": [
      {"fieldPath": "state", "order": "ASCENDING"},
      {"fieldPath": "pop", "order": "DESCENDING"}
    ]},
    {"collectionGroup": "landmarks", "fields": [
      {"fieldPath": "tags", "arrayConfig": "CONTAINS"},
      {"fieldPath": "kind", "order": "ASCENDING"},
      {"fieldPath": "meta.rank", "order": "ASCENDING"}
    ]}
  ],
  "fieldOverrides": []
}`

func TestIndexes(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(indexFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(ixs) != 2 || len(ixs[1].Fields) != 2 || ixs[0].String() != "cities (state ASCENDING, pop DESCENDING)" {
		t.Fatalf("%+v", ixs)
	}
	eq := func(f string, v any) Filter { return Filter{Field: f, Op: "==", Value: v} }
	cases := []struct {
		q    Query
		need string // "" when no composite index is needed
		ok   bool
	}{
		{Query{Collection: "cities"}, "", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA"), eq("name", "x")}}, "", true},
		{Query{Collection: "cities", OrderBy: []Order{{Field: "pop"}}}, "", true},
		{Query{Collection: "cities", Where: []Filter{{Field: "pop", Op: ">", Value: 1}}}, "", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop", Direction: "desc"}}},
			"cities (state ASCENDING, pop DESCENDING)", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop"}}},
			"cities (state ASCENDING, pop ASCENDING)", true}, // equality prefix, backward scan
		{Query{Collection: "cities", OrderBy: []Order{{Field: "state", Direction: "desc"}, {Field: "pop"}}},
			"cities (state DESCENDING, pop ASCENDING)", true}, // reversed scan
		{Query{Collection: "cities", OrderBy: []Order{{Field: "pop"}, {Field: "state"}}},
			"cities (pop ASCENDING, state ASCENDING)", false},
		{Query{Collection: "a/b/landmarks", Where: []Filter{eq("kind", "bridge"), {Field: "tags", Op: "array-contains", Value: "x"}, {Field: "meta.rank", Op: "<", Value: 3}}},
			"landmarks (kind ASCENDING, meta.rank ASCENDING)", true},
		{Query{Collection: "towns", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop", Direction: "desc"}}},
			"towns (state ASCENDING, pop DESCENDING)", false},
	}
	for _, c := range cases {
		n, _ := c.q.Normalize()
		need, has := RequiredIndex(n)
		if got := map[bool]string{true: need.String(), false: ""}[has]; got != c.need {
			t.Errorf("%+v: need %q, want %q", c.q, got, c.need)
		}
		err := CheckIndexes(c.q, ixs)
		if c.ok != (err == nil) {
			t.Errorf("%+v: %v", c.q, err)
		}
		if err != nil && (!errors.Is(err, ErrNeedsIndex) || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.need)) {
			t.Errorf("error %v", err)
		}
	}
	if _, err := ParseIndexes(strings.NewReader(`{"indexes":[{"collectionGroup":"x y","fields":[{"fieldPath":"a"}]}]}`)); err == nil {
		t.Error("bad group accepted")
	}
}
