package projection

import (
	"math/rand/v2"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// BenchmarkNearest asks for the 10 nearest of 10,000 vectors of 768 numbers, and of the
// thousand of them that a filter leaves.
func BenchmarkNearest(b *testing.B) {
	st := &Store{Pool: testenv.Postgres(b)}
	if err := st.Migrate(b.Context()); err != nil {
		b.Fatal(err)
	}
	if _, err := st.Pool.Exec(b.Context(), `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'notes/' || i, 'notes', jsonb_build_object('k', i % 10, 'v', jsonb_build_object('__type__', '__vector__',
			'value', to_jsonb(ARRAY(SELECT random() * 2 - 1 FROM generate_series(1, 768) g WHERE g <> -i)))), 1
		FROM generate_series(1, 10000) i; ANALYZE docs_g1`); err != nil {
		b.Fatal(err)
	}
	v := make([]float64, 768)
	for i := range v {
		v[i] = rand.Float64()*2 - 1 //nolint:gosec // no secret
	}
	n := &query.Nearest{Field: "v", Vector: v, Measure: query.Cosine}
	for name, q := range map[string]query.Query{
		"all":      {Collection: "notes", Limit: 10, Nearest: n},
		"filtered": {Collection: "notes", Limit: 10, Nearest: n, Where: []query.Filter{{Field: "k", Op: query.OpEq, Value: 3}}},
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if res, err := st.Query(b.Context(), q, nil); err != nil || len(res.Docs) != 10 {
					b.Fatal(len(res.Docs), err)
				}
			}
		})
	}
}
