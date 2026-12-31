package projection

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The collections below each document, and at the top, among ids that are easy
// to get wrong: prefixes of each other, control characters, numeric ids, and
// paths that are longer than what the index holds.
func TestCollectionIDsOfAnyPath(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	long := strings.Repeat("l", 300)
	ids := []string{"a", "a1", "a.", "a\x01", "a\x01b", "a\x02", "a-", "Z", "é", "\U0010ffff", "\U0010ffff\U0010ffff", "__id7__", "__id-7__", "__id70__", "%", "_", long, long + "a", long + "b"}
	r := rand.New(rand.NewPCG(1, 2))
	paths := map[string]bool{} // and whether it is deleted
	parents := map[string]bool{"": true, "a/none": true}
	for range 1500 {
		segs := make([]string, 2*(1+r.IntN(3)))
		for i := range segs {
			segs[i] = ids[r.IntN(len(ids))]
			if i%2 == 0 && strings.HasPrefix(segs[i], "__id") {
				segs[i] = "b" // only a document can have a number for its id
			}
			if i%2 == 1 {
				parents[strings.Join(segs[:i+1], "/")] = true
			}
		}
		paths[strings.Join(segs, "/")] = r.IntN(4) == 0
	}
	var rows [][]any
	for p, deleted := range paths {
		rows = append(rows, []any{p, p[:strings.LastIndex(p, "/")], 1, deleted, map[string]any{}})
	}
	if _, err := e.store.Pool.CopyFrom(ctx, pgx.Identifier{Table(1)}, []string{"path", "collection", "seq", "deleted", "data"}, pgx.CopyFromRows(rows)); err != nil {
		t.Fatal(err)
	}
	for parent := range parents {
		prefix := ""
		if parent != "" {
			prefix = parent + "/"
		}
		var want []string
		for p, deleted := range paths {
			if rest, ok := strings.CutPrefix(p, prefix); ok && !deleted {
				id, _, _ := strings.Cut(rest, "/")
				want = append(want, id)
			}
		}
		slices.Sort(want)
		want = slices.Compact(want)
		if got, err := e.store.CollectionIDs(ctx, parent); err != nil || !slices.Equal(got, want) {
			t.Fatalf("below %q: %q, %v; want %q", parent, got, err, want)
		}
	}
}

// Neither the documents beside a document, nor those in its collections, make
// it slower to list them.
func TestCollectionIDsReadFewRows(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for _, sql := range []string{
		fmt.Sprintf(`INSERT INTO %s (path, collection, seq, data) SELECT 'items/d' || n, 'items', 1, '{}' FROM generate_series(1, 20000) n`, Table(1)),
		fmt.Sprintf(`INSERT INTO %s (path, collection, seq, data) SELECT 'items/d5/notes/' || n, 'items/d5/notes', 1, '{}' FROM generate_series(1, 20000) n`, Table(1)),
		fmt.Sprintf(`INSERT INTO %s (path, collection, seq, data) VALUES ('items/d5/other/x', 'items/d5/other', 1, '{}')`, Table(1)),
		`VACUUM ANALYZE ` + Table(1),
	} {
		if _, err := e.store.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for prefix, most := range map[string]float64{"": 10, "items/d5/": 10, "items/d77/": 5} {
		// Whether the database plans for these values or for any.
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			tx, err := e.store.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `SET LOCAL plan_cache_mode = `+mode); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `PREPARE ids(text) AS `+collectionIDsSQL); err != nil {
				t.Fatal(err)
			}
			lines, err := tx.Query(ctx, `EXPLAIN (ANALYZE, TIMING off, COSTS off) EXECUTE ids('`+prefix+`')`, pgx.QueryExecModeSimpleProtocol)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := pgx.CollectRows(lines, pgx.RowTo[string])
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `DEALLOCATE ids`); err != nil {
				t.Fatal(err)
			}
			_ = tx.Rollback(ctx)
			text := strings.Join(plan, "\n")
			if read := rowsRead(text); read > most || strings.Contains(text, "Seq Scan") {
				t.Errorf("%q, %s: %v rows read:\n%s", prefix, mode, read, text)
			}
		}
	}
}

// rowsRead adds up what a plan's index scans gave and threw away.
func rowsRead(plan string) float64 {
	var sum float64
	var rows, loops float64
	for line := range strings.Lines(plan) {
		if i := strings.Index(line, "(actual rows="); i >= 0 {
			rows, loops = 0, 0
			_, _ = fmt.Sscanf(line[i:], "(actual rows=%f loops=%f)", &rows, &loops)
			if strings.Contains(line, "Index") {
				sum += rows * loops
			}
		}
		if i := strings.Index(line, "Rows Removed by Filter: "); i >= 0 {
			var n float64
			_, _ = fmt.Sscanf(line[i:], "Rows Removed by Filter: %f", &n)
			sum += n * loops
		}
	}
	return sum
}
