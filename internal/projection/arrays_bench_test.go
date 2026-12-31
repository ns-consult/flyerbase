package projection

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestArrayIndexAtSize prints what docs/data-api.md says of array-contains with an order,
// for as many documents as FLYERBASE_BENCH_DOCS says. 1,000 scopes: scope 0 is in a fifth
// of the documents, and each of the others in about 0.4%. Scope old is in the 5% that come
// last in the order.
func TestArrayIndexAtSize(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("FLYERBASE_BENCH_DOCS"))
	if n == 0 {
		t.Skip("FLYERBASE_BENCH_DOCS isn't set")
	}
	st, conf := arrayStore(t)
	ctx := t.Context()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'posts/p' || i, 'posts', jsonb_build_object('t', (i * 7919::bigint) % 100000007, 'tenant', 'x' || i % 3, 'body', md5(i::text),
			'scopes', jsonb_build_array('s' || i % 1000, 's' || (i / 7) % 1000, 's' || (i / 11) % 1000, 's' || (i / 13) % 1000, 's' || CASE WHEN i % 5 = 0 THEN 0 ELSE i % 999 + 1 END,
				CASE WHEN (i * 7919::bigint) % 100000007 < 5000000 THEN 'old' ELSE 'new' END)), i
		FROM generate_series(1, $1::int) i`, n); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `VACUUM ANALYZE docs_g1`); err != nil {
		t.Fatal(err)
	}
	run := func(what string) {
		for _, scope := range []string{"s500", "s0", "old"} {
			has := query.Filter{Field: "scopes", Op: "array-contains", Value: scope}
			by := []query.Order{{Field: "t", Direction: "desc"}}
			for i, q := range []query.Query{
				{Collection: "posts", Limit: 25, OrderBy: by, Where: []query.Filter{has, {Field: "tenant", Op: "==", Value: "x1"}}},
				{Collection: "posts", Limit: 25, OrderBy: by, Where: []query.Filter{has}},
				{CollectionGroup: "posts", Limit: 25, OrderBy: by, Where: []query.Filter{has}},
			} {
				var took []time.Duration
				for range 4 {
					start := time.Now()
					r, err := st.Query(ctx, q, nil)
					if err != nil || len(r.Docs) != 25 {
						t.Fatalf("%d, %v", len(r.Docs), err)
					}
					took, q.StartAfter = append(took, time.Since(start).Round(10*time.Microsecond)), r.Next
				}
				fmt.Println(what, scope, []string{"tenant", "order", "group"}[i], took)
			}
		}
	}
	build(t, st, conf.Indexes)
	run("ordered indexes")
	conf.Arrays = slices.Delete(conf.Arrays, 2, 3) // no document has u
	for _, ix := range conf.Arrays {
		start := time.Now()
		build(t, st, append(conf.All()[:len(conf.Indexes):len(conf.Indexes)], ix))
		var size string
		if err := st.Pool.QueryRow(ctx, `SELECT pg_size_pretty(pg_total_relation_size($1::regclass))`, query.ArrayTable(Table(1), ix)).Scan(&size); err != nil {
			t.Fatal(err)
		}
		fmt.Println("built", ix, time.Since(start).Round(time.Second), size)
	}
	build(t, st, conf.All())
	run("with arrays")
}

// BenchmarkWriteArrayIndex is what a batch of 100 documents costs that all exist, by the
// elements of their array and what of it changes.
func BenchmarkWriteArrayIndex(b *testing.B) {
	for _, elems := range []int{10, 100} {
		for _, mode := range []string{"no index", "nothing", "one element", "order field"} {
			b.Run(fmt.Sprintf("elements=%d/%s", elems, mode), func(b *testing.B) { benchArrayWrite(b, elems, mode) })
		}
	}
}

func benchArrayWrite(b *testing.B, elems int, mode string) {
	st := &Store{Pool: testenv.Postgres(b)}
	if err := st.Migrate(b.Context()); err != nil {
		b.Fatal(err)
	}
	ix := query.Index{Group: "g", Contains: "scopes", Fields: []query.Order{{Field: "tenant", Direction: "asc"}, {Field: "t", Direction: "desc"}}}
	if mode != "no index" {
		if err := st.DeclareIndexes(b.Context(), []query.Index{ix}); err != nil {
			b.Fatal(err)
		}
		if err := st.BuildDeclaredIndexes(b.Context(), 0, slog.New(slog.DiscardHandler)); err != nil {
			b.Fatal(err)
		}
	}
	const docs = 2000
	times, types := make([]time.Time, 100), make([]*string, 100)
	seq := int64(0)
	write := func(n int) {
		var ps, cs, ds []string
		var seqs []int64
		for i := range 100 {
			seq++
			id := (n*100 + i) % docs
			scopes := make([]string, elems)
			for e := range scopes {
				scopes[e] = fmt.Sprintf(`"s%d"`, id*31+e*17)
			}
			at := int64(id)
			switch mode {
			case "one element":
				scopes[0] = fmt.Sprintf(`"n%d"`, seq)
			case "order field":
				at = seq
			}
			ps, cs, seqs = append(ps, fmt.Sprintf("g/d%d", id)), append(cs, "g"), append(seqs, seq)
			ds = append(ds, fmt.Sprintf(`{"tenant":"x%d","t":%d,"n":%d,"scopes":[%s]}`, id%7, at, seq, strings.Join(scopes, ",")))
		}
		if _, err := st.Pool.Exec(b.Context(), upsertSQL(1), ps, cs, ds, seqs, make([]bool, 100), times, times, types); err != nil {
			b.Fatal(err)
		}
	}
	for n := range docs / 100 {
		write(n)
	}
	n := 0
	for b.Loop() {
		write(n)
		n++
	}
}
