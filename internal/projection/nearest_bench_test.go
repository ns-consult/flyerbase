package projection

import (
	"log/slog"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// BenchmarkNearest asks for the 10 nearest of 10,000 vectors of 768 numbers, and of the
// tenth of them that a filter leaves, without an index and with one. NEAREST_DOCUMENTS
// asks for another number of documents, and then only for the times with an index.
func BenchmarkNearest(b *testing.B) {
	st := &Store{Pool: testenv.Postgres(b)}
	if err := st.Migrate(b.Context()); err != nil {
		b.Fatal(err)
	}
	documents := 10000
	if n, err := strconv.Atoi(os.Getenv("NEAREST_DOCUMENTS")); err == nil {
		documents = n
	}
	if documents > 10000 { // each of the numbers would go into this one
		if _, err := st.Pool.Exec(b.Context(), `DROP INDEX docs_g1_data`); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := st.Pool.Exec(b.Context(), `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'notes/' || i, 'notes', jsonb_build_object('k', i % 10, 'v', jsonb_build_object('__type__', '__vector__',
			'value', to_jsonb(ARRAY(SELECT random() * 2 - 1 FROM generate_series(1, 768) g WHERE g <> -i)))), 1
		FROM generate_series(1, `+strconv.Itoa(documents)+`) i; ANALYZE docs_g1`); err != nil {
		b.Fatal(err)
	}
	v := make([]float64, 768)
	for i := range v {
		v[i] = rand.Float64()*2 - 1 //nolint:gosec // no secret
	}
	n := &query.Nearest{Field: "v", Vector: v, Measure: query.Cosine}
	run := func(name string, q query.Query) {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if res, err := st.Query(b.Context(), q, nil); err != nil || len(res.Docs) != 10 {
					b.Fatal(len(res.Docs), err)
				}
			}
		})
	}
	all := query.Query{Collection: "notes", Limit: 10, Nearest: n}
	some := all
	some.Where = []query.Filter{{Field: "k", Op: query.OpEq, Value: 3}}
	if documents <= 10000 { // it takes minutes with more
		run("all", all)
		run("filtered", some)
	}
	conf := vectorConfig(b, `{"collectionGroup":"notes","fields":[{"fieldPath":"v","vectorConfig":{"dimension":768,"flat":{}}}]}`,
		`{"collectionGroup":"notes","fields":[{"fieldPath":"k","order":"ASCENDING"},{"fieldPath":"v","vectorConfig":{"dimension":768,"flat":{}}}]}`)
	for i, name := range []string{"indexed", "indexed with the filter's field"} {
		if err := st.DeclareIndexes(b.Context(), conf.Arrays[:i+1]); err != nil {
			b.Fatal(err)
		}
		if err := st.BuildDeclaredIndexes(b.Context(), 0, slog.Default()); err != nil {
			b.Fatal(err)
		}
		run("all, "+name, all)
		run("filtered, "+name, some)
	}
}
