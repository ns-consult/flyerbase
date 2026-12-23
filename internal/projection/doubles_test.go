package projection

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// NaN and the infinities, stored as strings typed double, order and filter
// as numbers, in SQL as in query.Match and query.Compare, with and without
// a composite index.
func TestSpecialDoubles(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// In the order they sort.
	values := []any{nil, false, math.NaN(), math.Inf(-1), -math.MaxFloat64, -1.0, 0.0, 1.5, math.MaxFloat64, math.Inf(1),
		"", "-Infinity", "Infinity", "NaN", "z"}
	var docs []query.Document
	for i, v := range values {
		// The path order is the reverse, so that it can't stand in for the value's.
		d := query.Document{Path: "p/" + string(rune('z'-i)), Data: map[string]any{"g": 1.0, "m": map[string]any{"1": v}}}
		if f, ok := v.(float64); ok {
			d.Data["m"] = map[string]any{"1": query.SpellDouble(f)}
			d.Types = map[string]string{"m.1": "double"}
		}
		docs = append(docs, d)
		data, _ := json.Marshal(d.Data)
		if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq, types) VALUES ($1, 'p', $2::jsonb, $3, $4)`,
			d.Path, string(data), i+1, d.Types); err != nil {
			t.Fatal(err)
		}
	}
	const field = "m.`1`"
	name := func(ds []query.Document) string {
		var out []string
		for _, d := range ds {
			i := slices.IndexFunc(docs, func(x query.Document) bool { return x.Path == d.Path })
			v, _ := json.Marshal(docs[i].Data["m"].(map[string]any)["1"])
			if docs[i].Types != nil {
				v = append(v, '#')
			}
			out = append(out, string(v))
		}
		return strings.Join(out, " ")
	}
	// run answers q from Postgres, a page at a time.
	run := func(q query.Query) (out []query.Document) {
		t.Helper()
		for {
			r, err := st.Query(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range r.Docs {
				out = append(out, query.Document{Path: d.Path, Data: d.Data, Types: d.Types})
			}
			if r.Next == "" {
				return out
			}
			q.StartAfter = r.Next
		}
	}
	eval := func(q query.Query) (out []query.Document) {
		n, err := q.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			if query.Match(n, d) {
				out = append(out, d)
			}
		}
		slices.SortFunc(out, func(a, b query.Document) int {
			c, ok := query.Compare(n, a, b)
			if !ok {
				t.Fatal("undecided")
			}
			return c
		})
		return out
	}
	check := func(t *testing.T) {
		for _, dir := range []string{"asc", "desc"} {
			want := slices.Clone(docs)
			if dir == "desc" {
				slices.Reverse(want)
			}
			for _, limit := range []int{100, 1, 4} {
				q := query.Query{Collection: "p", Where: []query.Filter{{Field: "g", Op: "==", Value: 1}},
					OrderBy: []query.Order{{Field: field, Direction: dir}}, Limit: limit}
				if got := run(q); name(got) != name(want) {
					t.Errorf("%s by %d: %s\nwant %s", dir, limit, name(got), name(want))
				}
				if got := eval(q); name(got) != name(want) {
					t.Errorf("Compare %s: %s\nwant %s", dir, name(got), name(want))
				}
			}
		}
		var filters []query.Filter
		for _, v := range values {
			for _, op := range []string{"==", "!=", "<", "<=", ">", ">="} {
				filters = append(filters, query.Filter{Field: field, Op: op, Value: v})
			}
			filters = append(filters,
				query.Filter{Field: field, Op: "in", Value: []any{v, 1.5}},
				query.Filter{Field: field, Op: "not-in", Value: []any{v, 1.5}})
		}
		for _, f := range filters {
			q := query.Query{Collection: "p", Where: []query.Filter{f}, OrderBy: []query.Order{{Field: field}}}
			if got, want := name(run(q)), name(eval(q)); got != want {
				t.Errorf("%s %v: SQL %s, Match %s", f.Op, f.Value, got, want)
			}
		}
		for _, c := range []struct {
			op    string
			value any
			want  string
		}{
			{"==", math.NaN(), `"NaN"#`},
			{"==", "NaN", `"NaN"`},
			{"<", 0, `"-Infinity"# -1.7976931348623157e+308# -1#`},
			{">", 1, `1.5# 1.7976931348623157e+308# "Infinity"#`},
			{"<", "a", `"" "-Infinity" "Infinity" "NaN"`},
			{"<", math.Inf(1), `"-Infinity"# -1.7976931348623157e+308# -1# 0# 1.5# 1.7976931348623157e+308#`},
			{">=", math.NaN(), ""},
			{"in", []any{math.NaN(), 0}, `0#`},
			{"in", []any{math.NaN()}, ""},
			{"not-in", []any{math.NaN(), "", "z"}, `false "NaN"# "-Infinity"# -1.7976931348623157e+308# -1# 0# 1.5# 1.7976931348623157e+308# "Infinity"# "-Infinity" "Infinity" "NaN"`},
			{"not-in", []any{nil, 1}, ""},
			{"in", []any{math.Inf(1), "NaN"}, `"Infinity"# "NaN"`},
		} {
			q := query.Query{Collection: "p", Where: []query.Filter{{Field: field, Op: c.op, Value: c.value}}, OrderBy: []query.Order{{Field: field}}}
			if got := name(run(q)); got != c.want {
				t.Errorf("%s %v: %s, want %s", c.op, c.value, got, c.want)
			}
		}
	}
	t.Run("without an index", check)

	// In an array NaN matches nothing, and an infinity itself.
	list := query.Document{Path: "q/a", Data: map[string]any{"l": []any{"NaN", "Infinity", 2.0}}, Types: map[string]string{"l.0": "double", "l.1": "double"}}
	data, _ := json.Marshal(list.Data)
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq, types) VALUES ($1, 'q', $2::jsonb, 100, $3)`,
		list.Path, string(data), list.Types); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		op    string
		value any
		want  int
	}{
		{"array-contains", math.NaN(), 0},
		{"array-contains", math.Inf(1), 1},
		{"array-contains-any", []any{math.NaN(), math.Inf(-1)}, 0},
		{"array-contains-any", []any{math.NaN(), 2}, 1},
	} {
		q := query.Query{Collection: "q", Where: []query.Filter{{Field: "l", Op: c.op, Value: c.value}}}
		if got := run(q); len(got) != c.want {
			t.Errorf("%s %v: %d documents from SQL, want %d", c.op, c.value, len(got), c.want)
		}
		if n, err := q.Normalize(); err != nil || query.Match(n, list) != (c.want == 1) {
			t.Errorf("%s %v: Match is not %v (%v)", c.op, c.value, c.want == 1, err)
		}
	}
	ix := query.Index{Group: "p", Fields: []query.Order{{Field: "g", Direction: "asc"}, {Field: field, Direction: "asc"}}}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatal(err)
	}
	t.Run("with an index", check)
	// The planner can use the index for the order.
	c, err := query.Compile(query.Query{Collection: "p", Where: []query.Filter{{Field: "g", Op: "==", Value: 1}},
		OrderBy: []query.Order{{Field: field}}}, "docs_g1", nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off; SET LOCAL enable_sort = off; SET LOCAL enable_bitmapscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+c.SQL, c.Args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), query.IndexPrefix) || strings.Contains(plan.String(), "Sort") {
		t.Errorf("the order does not come from the index:\n%s", plan.String())
	}
}
