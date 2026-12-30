package projection

import (
	"context"
	"fmt"
	"regexp"
	"strings"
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

// BenchmarkWriteSingleFieldIndexes measures what the single-field indexes that queries
// had built cost a write: a batch of 100 documents of one collection, half new and half
// updates. "flat" documents have 100 fields, "nested" ones 5 maps of 20 KiB each.
//
//	FLYERBASE_TEST_PG=... go test -run x -bench WriteSingleFieldIndexes ./internal/projection
func BenchmarkWriteSingleFieldIndexes(b *testing.B) {
	doc := map[string]func(n int) string{
		"flat": func(n int) string {
			var s strings.Builder
			for f := range 100 {
				fmt.Fprintf(&s, `,"f%d":"value %d of %d"`, f, n, f)
			}
			return "{" + s.String()[1:] + "}"
		},
		"nested": func(n int) string {
			var s strings.Builder
			for f := range 5 {
				fmt.Fprintf(&s, `,"f%d":{"n":%d,"text":"%s"}`, f, n, noise(20<<10))
			}
			return "{" + strings.ReplaceAll(s.String()[1:], `\`, "/") + "}"
		},
	}
	for _, c := range []struct {
		docs    string
		indexes int
	}{{"flat", 0}, {"flat", 1}, {"flat", 5}, {"flat", 50}, {"nested", 0}, {"nested", 5}} {
		b.Run(fmt.Sprintf("%s/%d", c.docs, c.indexes), func(b *testing.B) {
			ctx := context.Background()
			st := &Store{Pool: testenv.Postgres(b)}
			if err := st.Migrate(ctx); err != nil {
				b.Fatal(err)
			}
			for i := range c.indexes {
				ddl, err := query.IndexDDL(Table(1), query.Index{Group: "g", Fields: []query.Order{{Field: fmt.Sprintf("f%d", i)}}}, false)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := st.Pool.Exec(ctx, ddl); err != nil {
					b.Fatal(err)
				}
			}
			times, types := make([]time.Time, 100), make([]*string, 100)
			b.ResetTimer()
			for n := range b.N {
				b.StopTimer()
				var ps, cs, ds []string
				var seqs []int64
				for i := range 100 {
					id := n*50 + i // half of each batch overwrites the previous one
					ps, cs = append(ps, fmt.Sprintf("g/d%d", id)), append(cs, "g")
					ds, seqs = append(ds, doc[c.docs](n*100+i)), append(seqs, int64(n*100+i+1))
				}
				b.StartTimer()
				if _, err := st.Pool.Exec(ctx, upsertSQL(1), ps, cs, ds, seqs, make([]bool, 100), times, times, types); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkWriteCompositesOnOneGroup measures what composite indexes on the collection
// group itself cost a write: a batch of 100 documents, half new and half updates. Every
// document has all 40 fields, so every write is in every index.
//
//	FLYERBASE_TEST_PG=... go test -run x -bench CompositesOnOneGroup ./internal/projection
func BenchmarkWriteCompositesOnOneGroup(b *testing.B) {
	const fields = 40
	for _, count := range []int{0, 100, 200, 400} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			ctx := context.Background()
			st := &Store{Pool: testenv.Postgres(b)}
			if err := st.Migrate(ctx); err != nil {
				b.Fatal(err)
			}
			if err := st.EnsureIndexes(ctx, 1, benchComposites(count, fields), false); err != nil {
				b.Fatal(err)
			}
			times, types := make([]time.Time, 100), make([]*string, 100)
			b.ResetTimer()
			for n := range b.N {
				b.StopTimer()
				var ps, cs, ds []string
				var seqs []int64
				for i := range 100 {
					id := n*50 + i // half of each batch overwrites the previous one
					ps, cs = append(ps, fmt.Sprintf("g/d%d", id)), append(cs, "g")
					ds, seqs = append(ds, benchDoc(id, n, fields)), append(seqs, int64(n*100+i+1))
				}
				b.StartTimer()
				if _, err := st.Pool.Exec(ctx, upsertSQL(1), ps, cs, ds, seqs, make([]bool, 100), times, times, types); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// benchComposites are count different indexes of one filter and one order.
func benchComposites(count, fields int) (out []query.Index) {
	for i := range fields {
		for j := range fields {
			if i != j && len(out) < count {
				out = append(out, composite("g", fmt.Sprintf("f%d", i), fmt.Sprintf("f%d", j)))
			}
		}
	}
	return out
}

func benchDoc(id, version, fields int) string {
	var s strings.Builder
	for f := range fields {
		fmt.Fprintf(&s, `,"f%d":%d`, f, (id*7919+version*31+f*104729)%100_003)
	}
	return "{" + s.String()[1:] + "}"
}

// BenchmarkBuildComposites measures the build of declared indexes on a collection group
// of a million documents.
//
//	FLYERBASE_TEST_PG=... go test -run x -bench BuildComposites -benchtime 1x ./internal/projection
func BenchmarkBuildComposites(b *testing.B) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(b)}
	if err := st.Migrate(ctx); err != nil {
		b.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `INSERT INTO `+Table(1)+` (path, collection, data, seq)
		SELECT 'g/d' || i, 'g', jsonb_build_object('f0', i::bigint * 7919 % 100003, 'f1', i % 1000, 'f2', 'text ' || i, 'f3', i), i FROM generate_series(1, 1000000) i`); err != nil {
		b.Fatal(err)
	}
	ixs := benchComposites(4, 4)
	b.ResetTimer()
	for range b.N {
		if err := st.EnsureIndexes(ctx, 1, ixs, true); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(b.Elapsed().Seconds()/float64(b.N*len(ixs)), "s/index")
}
