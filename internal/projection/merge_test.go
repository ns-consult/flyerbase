package projection

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// Several filters and an order read one of the declared indexes in order, stop at the
// limit, and return what every filter lets through.
func TestIndexesServeAQueryTogether(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const docs = 100_000
	if _, err := st.Pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'tasks/x' || i, 'tasks', jsonb_build_object('a', i %% 5, 'b', i %% 7, 'c', i %% 11, 't', i * 7919 %% %d), i
		FROM generate_series(1, %d) i;`, docs, docs)); err != nil {
		t.Fatal(err)
	}
	var ixs []query.Index
	for _, f := range []string{"a", "b", "c"} {
		ixs = append(ixs, query.Index{Group: "tasks", Fields: []query.Order{{Field: f, Direction: "asc"}, {Field: "t", Direction: "desc"}}})
	}
	if err := st.EnsureIndexes(ctx, 1, ixs, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `ANALYZE docs_g1`); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]string{{"a", "b"}, {"a", "c"}, {"a", "b", "c"}} {
		q := query.Query{Collection: "tasks", Limit: 25, OrderBy: []query.Order{{Field: "t", Direction: "desc"}}}
		for _, f := range fields {
			q.Where = append(q.Where, query.Filter{Field: f, Op: "==", Value: 3})
		}
		if err := query.CheckIndexes(q, ixs); err != nil {
			t.Fatal(err)
		}
		c, err := query.Compile(q, Table(1), nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := st.Pool.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+c.SQL, c.Args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		for rows.Next() {
			var line string
			_ = rows.Scan(&line)
			plan += line + "\n"
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		read := 0
		for _, m := range regexp.MustCompile(`Removed by Filter: (\d+)`).FindAllStringSubmatch(plan, -1) {
			n, _ := strconv.Atoi(m[1])
			read += n
		}
		// Of the 100,000, one of the filters has at least 9,000.
		if !strings.Contains(plan, "Index Scan using docs_g1_ixt_") || strings.Contains(plan, "Sort") || strings.Contains(plan, "Bitmap") || read > 3000 {
			t.Errorf("%v: %d documents read beside the result:\n%s", fields, read, plan)
		}

		type doc struct{ id, t int }
		var want []doc
		for i := 1; i <= docs; i++ {
			if i%5 == 3 && (!slices.Contains(fields, "b") || i%7 == 3) && (!slices.Contains(fields, "c") || i%11 == 3) {
				want = append(want, doc{i, i * 7919 % docs})
			}
		}
		slices.SortFunc(want, func(a, b doc) int { return cmp.Compare(b.t, a.t) })
		got, at := []string{}, ""
		for range 3 { // pages
			q.StartAfter = at
			r, err := st.Query(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range r.Docs {
				got = append(got, d.Path)
			}
			at = r.Next
		}
		if len(got) != 75 {
			t.Fatalf("%v: %d documents", fields, len(got))
		}
		for i, p := range got {
			if p != fmt.Sprintf("tasks/x%d", want[i].id) {
				t.Fatalf("%v: document %d is %s, want x%d", fields, i, p, want[i].id)
			}
		}
	}
}
