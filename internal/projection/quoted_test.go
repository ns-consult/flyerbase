package projection

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestQuotedFieldPaths queries fields whose names need backticks: spaces,
// dots, quotes, backslashes, unicode and "null", through filters, orders,
// cursors and a composite index (#320).
func TestQuotedFieldPaths(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	docs := map[string]string{
		"p/1": `{"first name":"Ann","x.y":1,"it's":true,"back\\slash":"a","ünï":{"q\"t":3},"null":5,"tick` + "`" + `":"z"}`,
		"p/2": `{"first name":"Bob","x.y":2,"it's":false,"back\\slash":"b","ünï":{"q\"t":1},"null":4}`,
		"p/3": `{"first name":"Cy","x":{"y":9},"it's":true,"back\\slash":"c","ünï":{"q\"t":2},"null":3}`,
	}
	seq := int64(0)
	for _, p := range []string{"p/1", "p/2", "p/3"} {
		seq++
		if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq) VALUES ($1, 'p', $2::jsonb, $3)`, p, docs[p], seq); err != nil {
			t.Fatal(err)
		}
	}
	f := func(field, op string, v any) query.Filter { return query.Filter{Field: field, Op: op, Value: v} }
	cases := []struct {
		name string
		q    query.Query
		want []string
	}{
		{"space", query.Query{Where: []query.Filter{f("`first name`", "==", "Bob")}}, []string{"p/2"}},
		{"dot in a name is not nesting", query.Query{Where: []query.Filter{f("`x.y`", ">=", 1)}}, []string{"p/1", "p/2"}},
		{"nesting", query.Query{Where: []query.Filter{f("x.y", "==", 9)}}, []string{"p/3"}},
		{"quote", query.Query{Where: []query.Filter{f("`it's`", "==", true)}}, []string{"p/1", "p/3"}},
		{"backslash", query.Query{Where: []query.Filter{f("`back\\\\slash`", "in", []any{"a", "c"})}}, []string{"p/1", "p/3"}},
		{"backtick", query.Query{Where: []query.Filter{f("`tick\\``", "==", "z")}}, []string{"p/1"}},
		{"unicode and double quote, ordered", query.Query{OrderBy: []query.Order{{Field: "`ünï`.`q\"t`", Direction: "desc"}}}, []string{"p/1", "p/3", "p/2"}},
		{"null is a name", query.Query{OrderBy: []query.Order{{Field: "null"}}}, []string{"p/3", "p/2", "p/1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.q.Collection = "p"
			r, err := st.Query(ctx, c.q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := paths(r); !slices.Equal(got, c.want) {
				t.Errorf("got %v want %v", got, c.want)
			}
			for _, d := range r.Docs {
				nq, _ := c.q.Normalize()
				if !query.Match(nq, query.Document{Path: d.Path, Data: d.Data, Types: d.Types}) {
					t.Errorf("Match disagrees with SQL on %s", d.Path)
				}
			}
		})
	}

	// Paging with a cursor on a quoted field.
	q := query.Query{Collection: "p", Limit: 1, OrderBy: []query.Order{{Field: "`ünï`.`q\"t`"}}}
	var got []string
	for range 5 {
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
	if want := []string{"p/2", "p/3", "p/1"}; !slices.Equal(got, want) {
		t.Errorf("paged %v want %v", got, want)
	}

	// A composite index on quoted fields is built and used.
	ix := query.Index{Group: "p", Fields: []query.Order{{Field: "`it's`"}, {Field: "`first name`", Direction: "desc"}}}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, false); err != nil {
		t.Fatal(err)
	}
	iq := query.Query{Collection: "p", Where: []query.Filter{f("`it's`", "==", true)}, OrderBy: []query.Order{{Field: "`first name`", Direction: "desc"}}}
	if err := query.CheckIndexes(iq, []query.Index{ix}); err != nil {
		t.Fatal(err)
	}
	if text := explain(t, st, iq, Table(1)); !strings.Contains(text, Table(1)+"_"+ix.Name()) {
		t.Errorf("quoted composite index not used:\n%s", text)
	}
	r, err := st.Query(ctx, iq, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(r), []string{"p/3", "p/1"}; !slices.Equal(got, want) {
		t.Errorf("indexed query got %v want %v", got, want)
	}
}
