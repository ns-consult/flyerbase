package query

import (
	"errors"
	"strings"
	"testing"
)

func TestServingArray(t *testing.T) {
	conf, err := ParseIndexConfig(strings.NewReader(`{"indexes":[
	  {"collectionGroup":"posts","fields":[{"fieldPath":"scopes","arrayConfig":"CONTAINS"},{"fieldPath":"tenant"},{"fieldPath":"t","order":"DESCENDING"}]},
	  {"collectionGroup":"posts","fields":[{"fieldPath":"a","arrayConfig":"CONTAINS"},{"fieldPath":"b","arrayConfig":"CONTAINS"},{"fieldPath":"t"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	const name = "posts (scopes CONTAINS, tenant ASCENDING, t DESCENDING)"
	if len(conf.Indexes) != 2 || len(conf.Arrays) != 1 || conf.Arrays[0].String() != name || len(conf.All()) != 3 {
		t.Fatalf("%v and %v", conf.Indexes, conf.Arrays)
	}
	has, tenant := Filter{Field: "scopes", Op: "array-contains", Value: "s"}, Filter{Field: "tenant", Op: "==", Value: "x"}
	by := []Order{{Field: "t"}}
	for what, c := range map[string]struct {
		q  Query
		ok bool
	}{
		"all of it":             {Query{Collection: "posts", Where: []Filter{has, tenant}, OrderBy: by}, true},
		"reversed":              {Query{Collection: "a/b/posts", Where: []Filter{tenant, has}, OrderBy: []Order{{Field: "t", Direction: "desc"}}}, true},
		"no tenant":             {Query{Collection: "posts", Where: []Filter{has}, OrderBy: by}, false},
		"another equality":      {Query{Collection: "posts", Where: []Filter{has, tenant, {Field: "u", Op: "==", Value: 1}}, OrderBy: by}, false},
		"no array":              {Query{Collection: "posts", Where: []Filter{tenant}, OrderBy: by}, false},
		"another array":         {Query{Collection: "posts", Where: []Filter{tenant, {Field: "a", Op: "array-contains", Value: 1}}, OrderBy: by}, false},
		"another order":         {Query{Collection: "posts", Where: []Filter{has, tenant}, OrderBy: []Order{{Field: "u"}}}, false},
		"no order":              {Query{Collection: "posts", Where: []Filter{has, tenant}}, false},
		"or":                    {Query{Collection: "posts", Where: []Filter{{Or: []Filter{has, tenant}}}, OrderBy: by}, false},
		"the group":             {Query{CollectionGroup: "posts", Where: []Filter{has, tenant}, OrderBy: by}, false},
		"another collection":    {Query{Collection: "notes", Where: []Filter{has, tenant}, OrderBy: by}, false},
		"NaN is in no array":    {Query{Collection: "posts", Where: []Filter{tenant, {Field: "scopes", Op: "array-contains", Value: "NaN", Types: map[string]string{"value": "double"}}}, OrderBy: by}, false},
		"array-contains-any of": {Query{Collection: "posts", Where: []Filter{tenant, {Field: "scopes", Op: "array-contains-any", Value: []any{"s"}}}, OrderBy: by}, false},
	} {
		q, err := c.q.Normalize()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if ix, ok := ServingArray(q, conf.Arrays); ok != c.ok || ok && ix.String() != name {
			t.Errorf("%s: %v %v", what, ix, ok)
		}
	}
	// It counts for no query that needs an ordered index.
	if err := CheckIndexes(Query{Collection: "posts", Where: []Filter{has, tenant}, OrderBy: by}, conf.Arrays); !errors.Is(err, ErrNeedsIndex) {
		t.Errorf("%v", err)
	}
}

// The path is in an entry twice, so a document can be too long for this index and not for
// one with the same ordered fields.
func TestCheckEntriesWithAnArray(t *testing.T) {
	ix := Index{Group: "posts", Contains: "scopes", GroupScope: true, Fields: []Order{{Field: "a"}, {Field: "b"}}}
	long, path := strings.Repeat("é", 256), "posts/"+strings.Repeat("p", 750)
	doc := map[string]any{"a": long, "b": long, "scopes": []any{"s"}}
	if err := CheckEntries([]Index{ix}, path, doc); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "scopes CONTAINS") {
		t.Errorf("%v", err)
	}
	doc["scopes"] = []any{}
	if err := CheckEntries([]Index{ix}, path, doc); err != nil {
		t.Errorf("without an element there is no entry: %v", err)
	}
}
