package projection

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// BenchmarkWriteManyIndexes measures materializer upserts into one
// collection while a project declares many composite indexes across other
// collection groups. "partial" is IndexDDL as it is; "every-collection" is
// the same indexes without the group predicate, as before #276. Each op is
// a batch of 100 documents, half new and half updates.
//
//	FLYERBASE_TEST_PG=... go test -run x -bench WriteManyIndexes ./internal/projection
func BenchmarkWriteManyIndexes(b *testing.B) {
	const groups, perGroup = 100, 3
	var ixs []query.Index
	for g := range groups {
		for i := range perGroup {
			ixs = append(ixs, query.Index{Group: fmt.Sprintf("g%d", g), Fields: []query.Order{
				{Field: fmt.Sprintf("f%d", i), Direction: "asc"}, {Field: "t", Direction: "desc"}}})
		}
	}
	partial := regexp.MustCompile(` AND collection_group = '[^']*'$`)
	for _, mode := range []string{"partial", "every-collection"} {
		b.Run(mode, func(b *testing.B) {
			ctx := context.Background()
			st := &Store{Pool: testenv.Postgres(b)}
			if err := st.Migrate(ctx); err != nil {
				b.Fatal(err)
			}
			for _, ix := range ixs {
				ddl, err := query.IndexDDL(Table(1), ix, false)
				if err != nil {
					b.Fatal(err)
				}
				if mode != "partial" {
					ddl = partial.ReplaceAllString(ddl, "")
				}
				if _, err := st.Pool.Exec(ctx, ddl); err != nil {
					b.Fatal(err)
				}
			}
			seq := int64(0)
			b.ResetTimer()
			for n := range b.N {
				var ps, cs, ds []string
				var seqs []int64
				var dels []bool
				times := make([]time.Time, 100)
				types := make([]*string, 100)
				for i := range 100 {
					seq++
					id := n*50 + i // half of each batch overwrites the previous one
					ps = append(ps, fmt.Sprintf("g0/d%d", id))
					cs = append(cs, "g0")
					ds = append(ds, fmt.Sprintf(`{"f0":%d,"f1":"x%d","f2":%d,"t":%d,"body":"some text"}`, i%7, i, n, seq))
					seqs = append(seqs, seq)
					dels = append(dels, false)
				}
				if _, err := st.Pool.Exec(ctx, upsertSQL(1), ps, cs, ds, seqs, dels, times, times, types); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
