package projection

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var seedDocs = map[string]string{
	"cities/sf":              `{"name":"San Francisco","state":"CA","pop":870000,"tags":["west","coast"],"meta":{"rank":3}}`,
	"cities/la":              `{"name":"Los Angeles","state":"CA","pop":3900000,"tags":["west"],"meta":{"rank":1}}`,
	"cities/dc":              `{"name":"Washington","state":null,"pop":690000,"tags":["east","capital"],"meta":{"rank":5}}`,
	"cities/tok":             `{"name":"Tokyo","state":"JP-13","pop":"lots","tags":["asia"],"meta":{"rank":2}}`,
	"cities/bj":              `{"name":"Beijing","pop":21500000,"capital":true,"meta":{"rank":4}}`,
	"cities/ab":              `{"name":"abilene","state":"TX","pop":125000.5}`,
	"other/x":                `{"name":"Elsewhere","state":"CA","pop":1}`,
	"cities/sf/landmarks/gg": `{"name":"Golden Gate","state":"CA"}`,
}

func seedQuery(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	docs := seedDocs
	seq := int64(0)
	for _, p := range slices.Sorted(func(yield func(string) bool) {
		for k := range docs {
			if !yield(k) {
				return
			}
		}
	}) {
		seq++
		if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq) VALUES ($1, $2, $3::jsonb, $4)`,
			p, Collection(p), docs[p], seq); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq, deleted) VALUES ('cities/gone', 'cities', NULL, 99, true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE projection_generations SET applied = 99 WHERE gen = 1`); err != nil {
		t.Fatal(err)
	}
	return st
}

func paths(r QueryResult) []string {
	out := make([]string, len(r.Docs))
	for i, d := range r.Docs {
		out[i] = d.Path
	}
	return out
}

func TestQuery(t *testing.T) {
	st := seedQuery(t)
	ctx := context.Background()
	f := func(field, op string, v any) query.Filter { return query.Filter{Field: field, Op: op, Value: v} }
	asc := func(field string) query.Order { return query.Order{Field: field} }
	desc := func(field string) query.Order { return query.Order{Field: field, Direction: "desc"} }
	cases := []struct {
		name string
		q    query.Query
		want []string
	}{
		{"all, by path", query.Query{Collection: "cities"},
			[]string{"cities/ab", "cities/bj", "cities/dc", "cities/la", "cities/sf", "cities/tok"}},
		{"equality", query.Query{Collection: "cities", Where: []query.Filter{f("state", "==", "CA")}},
			[]string{"cities/la", "cities/sf"}},
		{"equality null", query.Query{Collection: "cities", Where: []query.Filter{f("state", "==", nil)}},
			[]string{"cities/dc"}},
		{"nested field", query.Query{Collection: "cities", Where: []query.Filter{f("meta.rank", "<=", 2)}},
			[]string{"cities/la", "cities/tok"}},
		{"range is type-bound", query.Query{Collection: "cities", Where: []query.Filter{f("pop", ">", 0)}},
			[]string{"cities/ab", "cities/dc", "cities/sf", "cities/la", "cities/bj"}},
		{"string range is code point order", query.Query{Collection: "cities", Where: []query.Filter{f("name", ">=", "T")}},
			[]string{"cities/tok", "cities/dc", "cities/ab"}},
		{"not equal skips missing and null", query.Query{Collection: "cities", Where: []query.Filter{f("state", "!=", "CA")}},
			[]string{"cities/tok", "cities/ab"}},
		{"in", query.Query{Collection: "cities", Where: []query.Filter{f("state", "in", []any{"TX", "JP-13"})}},
			[]string{"cities/ab", "cities/tok"}},
		{"not-in", query.Query{Collection: "cities", Where: []query.Filter{f("state", "not-in", []any{"CA"})}},
			[]string{"cities/tok", "cities/ab"}},
		{"not-in with null matches nothing", query.Query{Collection: "cities", Where: []query.Filter{f("state", "not-in", []any{"CA", nil})}},
			[]string{}},
		{"array-contains", query.Query{Collection: "cities", Where: []query.Filter{f("tags", "array-contains", "west")}},
			[]string{"cities/la", "cities/sf"}},
		{"array-contains-any", query.Query{Collection: "cities", Where: []query.Filter{f("tags", "array-contains-any", []any{"east", "asia"})}},
			[]string{"cities/dc", "cities/tok"}},
		{"order desc across types", query.Query{Collection: "cities", OrderBy: []query.Order{desc("pop")}},
			[]string{"cities/tok", "cities/bj", "cities/la", "cities/sf", "cities/dc", "cities/ab"}},
		{"order leaves out missing", query.Query{Collection: "cities", OrderBy: []query.Order{asc("state")}},
			[]string{"cities/dc", "cities/la", "cities/sf", "cities/tok", "cities/ab"}},
		{"two orders", query.Query{Collection: "cities", OrderBy: []query.Order{asc("state"), desc("pop")}},
			[]string{"cities/dc", "cities/la", "cities/sf", "cities/tok", "cities/ab"}},
		{"subcollection", query.Query{Collection: "cities/sf/landmarks"}, []string{"cities/sf/landmarks/gg"}},
		{"limit", query.Query{Collection: "cities", Limit: 2}, []string{"cities/ab", "cities/bj"}},
		{"or", query.Query{Collection: "cities", Where: []query.Filter{{Or: []query.Filter{f("state", "==", "TX"), f("capital", "==", true)}}}},
			[]string{"cities/ab", "cities/bj"}},
		{"or with a range orders by it", query.Query{Collection: "cities", Where: []query.Filter{{Or: []query.Filter{f("state", "==", "CA"), f("pop", "<", 700000)}}}},
			[]string{"cities/ab", "cities/dc", "cities/sf", "cities/la"}},
		{"document id in", query.Query{Collection: "cities", Where: []query.Filter{f("__name__", "in", []any{"tok", "cities/dc", "other/x"})}},
			[]string{"cities/dc", "cities/tok"}},
		{"document id range", query.Query{Collection: "cities", Where: []query.Filter{f("__name__", ">=", "la")}},
			[]string{"cities/la", "cities/sf", "cities/tok"}},
		{"order by document id desc", query.Query{Collection: "cities", Limit: 3, OrderBy: []query.Order{desc("__name__")}},
			[]string{"cities/tok", "cities/sf", "cities/la"}},
		{"group by document path", query.Query{CollectionGroup: "landmarks", Where: []query.Filter{f("__name__", "==", "cities/sf/landmarks/gg")}},
			[]string{"cities/sf/landmarks/gg"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := st.Query(ctx, c.q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := paths(r); !slices.Equal(got, c.want) {
				t.Errorf("got %v\nwant %v", got, c.want)
			}
			if r.ReadAt != 99 {
				t.Errorf("readAt %d", r.ReadAt)
			}
		})
	}
}

func TestQueryPaging(t *testing.T) {
	st := seedQuery(t)
	ctx := context.Background()
	for _, ord := range [][]query.Order{
		nil,
		{{Field: "pop", Direction: "desc"}},
		{{Field: "state"}, {Field: "pop", Direction: "desc"}},
		{{Field: "__name__", Direction: "desc"}},
		{{Field: "state"}, {Field: "__name__", Direction: "desc"}},
	} {
		q := query.Query{Collection: "cities", OrderBy: ord}
		full, err := st.Query(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		q.Limit = 2
		for range 10 {
			r, err := st.Query(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, paths(r)...)
			if r.Next == "" {
				break
			}
			q.StartAfter = r.Next
		}
		if !slices.Equal(got, paths(full)) {
			t.Errorf("order %v: paged %v, full %v", ord, got, paths(full))
		}
	}

	// startAt includes the cursor's document.
	q := query.Query{Collection: "cities", Limit: 2}
	r, _ := st.Query(ctx, q, nil)
	c, _ := query.DecodeCursor(r.Next)
	q.StartAt = query.Cursor{Path: c.Path, Values: c.Values}.Encode()
	r2, err := st.Query(ctx, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Docs[0].Path != "cities/bj" {
		t.Errorf("startAt began at %s", r2.Docs[0].Path)
	}
}

func TestQueryExtraPredicate(t *testing.T) {
	st := seedQuery(t)
	extra := query.Or(query.Cmp("state", "==", "CA"), query.Not(query.Has("state")))
	r, err := st.Query(context.Background(), query.Query{Collection: "cities"}, extra)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(r), []string{"cities/bj", "cities/la", "cities/sf"}; !slices.Equal(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

// TestMatchAgreesWithSQL runs each query in Postgres and through
// query.Match and expects the same documents.
func TestMatchAgreesWithSQL(t *testing.T) {
	st := seedQuery(t)
	f := func(field, op string, v any) query.Filter { return query.Filter{Field: field, Op: op, Value: v} }
	filters := []query.Filter{
		f("state", "==", "CA"), f("state", "==", nil), f("meta.rank", "<=", 2), f("pop", ">", 0),
		f("pop", "<", "m"), f("name", ">=", "T"), f("state", "!=", "CA"), f("state", "in", []any{"TX", "JP-13", nil}),
		f("state", "not-in", []any{"CA"}), f("tags", "array-contains", "west"), f("tags", "array-contains-any", []any{"east", "asia"}),
		f("capital", "==", true), f("pop", "==", 690000), f("pop", ">=", 125000.5), f("meta", "==", map[string]any{"rank": 3.0}),
		f("tags", "==", []any{"west"}), f("missing", "!=", 1),
		f("__name__", "==", "sf"), f("__name__", ">", "cities/dc"), f("__name__", "<=", "cities/la"),
		f("__name__", "in", []any{"la", "cities/tok", "other/x"}), f("__name__", "not-in", []any{"sf"}), f("__name__", "!=", "cities/sf"),
		{Or: []query.Filter{f("state", "==", "CA"), f("pop", ">", 1000000)}},
		{Or: []query.Filter{f("state", "==", nil), {And: []query.Filter{f("tags", "array-contains", "west"), f("meta.rank", ">", 1)}}}},
		{Or: []query.Filter{f("__name__", "==", "bj"), f("name", ">=", "T"), f("tags", "array-contains-any", []any{"asia"})}},
		{And: []query.Filter{{Or: []query.Filter{f("state", "==", "CA"), f("state", "==", "TX")}}, {Or: []query.Filter{f("pop", "<", 1000000), f("capital", "==", true)}}}},
	}
	var all []map[string]any
	var allPaths []string
	for _, p := range slices.Sorted(maps.Keys(seedDocs)) {
		if Collection(p) != "cities" {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal([]byte(seedDocs[p]), &d)
		all = append(all, d)
		allPaths = append(allPaths, p)
	}
	for _, fl := range filters {
		q := query.Query{Collection: "cities", Where: []query.Filter{fl}}
		r, err := st.Query(context.Background(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		sqlPaths := paths(r)
		slices.Sort(sqlPaths)
		n, _ := q.Normalize()
		var goPaths []string
		for i, d := range all {
			if query.Match(n, query.Document{Path: allPaths[i], Data: d}) {
				goPaths = append(goPaths, allPaths[i])
			}
		}
		if !slices.Equal(sqlPaths, goPaths) {
			t.Errorf("%v: SQL %v, Match %v", fl, sqlPaths, goPaths)
		}
	}
}

// TestCompareAgreesWithSQL sorts the matching documents with query.Compare
// and expects Postgres's order.
func TestCompareAgreesWithSQL(t *testing.T) {
	st := seedQuery(t)
	docs := map[string]map[string]any{}
	for p, raw := range seedDocs {
		if Collection(p) != "cities" {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal([]byte(raw), &d)
		docs[p] = d
	}
	orders := [][]query.Order{
		nil,
		{{Field: "pop"}},
		{{Field: "pop", Direction: "desc"}},
		{{Field: "state"}, {Field: "name", Direction: "desc"}},
		{{Field: "capital", Direction: "desc"}, {Field: "pop"}},
		{{Field: "meta.rank"}},
		{{Field: "__name__", Direction: "desc"}},
		{{Field: "pop"}, {Field: "__name__", Direction: "desc"}},
	}
	for _, ob := range orders {
		q, err := query.Query{Collection: "cities", OrderBy: ob}.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		r, err := st.Query(context.Background(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := paths(r)
		var got []string
		for p, d := range docs {
			if query.Match(q, query.Document{Path: p, Data: d}) {
				got = append(got, p)
			}
		}
		inMemory := true
		slices.SortFunc(got, func(a, b string) int {
			c, ok := query.Compare(q, query.Document{Path: a, Data: docs[a]}, query.Document{Path: b, Data: docs[b]})
			inMemory = inMemory && ok
			return c
		})
		if !inMemory {
			continue
		}
		if !slices.Equal(got, want) {
			t.Errorf("%v: Compare %v, SQL %v", ob, got, want)
		}
	}
}
