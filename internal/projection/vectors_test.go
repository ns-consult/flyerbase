package projection

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ns-consult/flyerbase/internal/query"
)

func vectorConfig(t testing.TB, indexes ...string) query.IndexConfig {
	t.Helper()
	conf, err := query.ParseIndexConfig(strings.NewReader(`{"indexes":[` + strings.Join(indexes, ",") + `]}`))
	if err != nil || len(conf.Arrays) != len(indexes) {
		t.Fatalf("%v %v", conf.Arrays, err)
	}
	return conf
}

const (
	plainVectors = `{"collectionGroup":"notes","fields":[{"fieldPath":"v","vectorConfig":{"dimension":3,"flat":{}}}]}`
	teamVectors  = `{"collectionGroup":"notes","fields":[{"fieldPath":"team","order":"ASCENDING"},{"fieldPath":"v","vectorConfig":{"dimension":3,"flat":{}}}]}`
)

type vectorPutter struct {
	st  *Store
	rng *rand.Rand
	seq int64
}

var oddVectors = []any{
	vec(1e300, 1, 1), vec(1e-300, 5e-324, 0), vec(1e30, -1e30, 2), vec(1e-20, 1e-21, 0), vec(0, 0, 0), vec("NaN", 1, 1), vec("Infinity", 0, 0),
	vec(nil, 1, 2), vec("a", "b", "c"), vec(1, 2), vec(1, 2, 3, 4), vec(), []any{1, 2, 3}, "text", nil, 7,
	map[string]any{"__type__": "__vector__"}, map[string]any{"__type__": "__vector__", "value": "abc"}, map[string]any{"__type__": 1, "value": []any{1, 1, 1}},
	vec([]any{1}, 2, 3), vec(json.Number("1e-4000"), 1, 1), vec(json.Number("-0"), 0.1, 0.30000000000000004),
}

func (p *vectorPutter) put(ctx context.Context) error {
	p.seq++
	coll := []string{"notes", "a/b/notes", "other"}[p.rng.IntN(3)]
	path := fmt.Sprintf("%s/d%d", coll, p.rng.IntN(120))
	if p.rng.IntN(12) == 0 {
		_, err := p.st.Pool.Exec(ctx, `DELETE FROM docs_g1 WHERE path = $1`, path)
		return err
	}
	data := map[string]any{"n": p.rng.IntN(4)}
	if p.rng.IntN(10) > 0 {
		data["team"] = []any{"x", "y", 1, 1.0, nil}[p.rng.IntN(5)]
	}
	switch p.rng.IntN(8) {
	case 0:
		data["v"] = oddVectors[p.rng.IntN(len(oddVectors))]
	case 1:
	case 2, 3: // often the same distance
		data["v"] = vec(p.rng.IntN(3)-1, p.rng.IntN(3)-1, p.rng.IntN(3)-1)
	default:
		data["v"] = vec(p.rng.NormFloat64(), p.rng.NormFloat64(), p.rng.NormFloat64())
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var body any = string(raw)
	deleted := p.rng.IntN(12) == 0
	if deleted {
		body = nil
	}
	_, err = p.st.Pool.Exec(ctx, upsertSQL(1), []string{path}, []string{coll}, []any{body}, []int64{p.seq}, []bool{deleted}, []any{nil}, []any{nil}, []any{"{}"})
	return err
}

func answer(ctx context.Context, s *Store, q query.Query, extra query.Pred) (string, error) {
	res, err := s.Query(ctx, q, extra)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, d := range res.Docs {
		fmt.Fprintf(&b, "%s=%v ", d.Path, *d.Distance)
	}
	a, err := s.Aggregate(ctx, q, []query.Aggregation{{Alias: "c", Op: "count"}, {Alias: "s", Op: "sum", Field: "n"}}, extra)
	return fmt.Sprintf("%s %v", b.String(), a.Values), err
}

// A nearest query has the same answer with an index and without one, whatever was written
// before, while and after the index was built.
func TestVectorIndexesAnswerAlike(t *testing.T) {
	st, ctx := openStore(t)
	conf := vectorConfig(t, plainVectors, teamVectors)
	p := &vectorPutter{st: st, rng: rand.New(rand.NewPCG(3, 4))}
	some := func(n int) {
		t.Helper()
		for range n {
			if err := p.put(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	some(300)
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
				if err := p.put(ctx); err != nil {
					done <- err
					return
				}
			}
		}
	}()
	build(t, st, conf.All())
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	plain := &Store{Pool: st.Pool}
	rng := rand.New(rand.NewPCG(5, 6))
	used := 0
	for round := range 400 {
		some(3)
		n := query.Nearest{Field: "v", Measure: []string{query.Euclidean, query.Cosine, query.DotProduct}[rng.IntN(3)]}
		switch rng.IntN(10) {
		case 0:
			n.Vector = []float64{0, 0, 0}
		case 1:
			n.Vector = []float64{1e30, 1, 1}
		case 2:
			n.Vector = []float64{1, 2}
		case 3, 4:
			n.Vector = []float64{1, 0, -1}
		default:
			n.Vector = []float64{rng.NormFloat64(), rng.NormFloat64(), rng.NormFloat64()}
		}
		if rng.IntN(4) == 0 {
			f := rng.Float64() * 2
			n.Threshold = &f
		}
		q := query.Query{Collection: []string{"notes", "a/b/notes"}[rng.IntN(2)], Limit: 1 + rng.IntN(30), Nearest: &n}
		if rng.IntN(4) == 0 {
			q.Collection, q.CollectionGroup = "", "notes"
		}
		if rng.IntN(2) == 0 {
			q.Where = append(q.Where, query.Filter{Field: "team", Op: "==", Value: []any{"x", 1, nil}[rng.IntN(3)]})
		}
		if rng.IntN(3) == 0 {
			q.Where = append(q.Where, query.Filter{Field: "n", Op: "in", Value: []any{1, 3}})
		}
		if rng.IntN(3) == 0 {
			q.OrderBy = []query.Order{{Field: "n", Direction: "desc"}}
		}
		var extra query.Pred
		if rng.IntN(3) == 0 {
			extra = query.Cmp("n", query.OpGt, 0)
		}
		want, err := answer(ctx, plain, q, extra)
		if err != nil {
			t.Fatal(err)
		}
		got, err := answer(ctx, st, q, extra)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			b, _ := json.Marshal(q)
			t.Fatalf("round %d %s\n got %s\nwant %s", round, b, got, want)
		}
		if candidates(t, st, q, extra) != nil {
			used++
		}
	}
	if used < 200 {
		t.Errorf("an index was used %d times", used)
	}
}

func candidates(t *testing.T, st *Store, q query.Query, extra query.Pred) (p query.Pred) {
	t.Helper()
	q, err := q.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(t.Context(), st.Pool, func(tx pgx.Tx) (err error) {
		p, err = st.nearCandidates(t.Context(), tx, q, q.Limit, extra)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Where few of the nearest documents match the filters, or thousands are equally near, the
// query goes without the index.
func TestVectorIndexGivesUp(t *testing.T) {
	st, ctx := openStore(t)
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'notes/' || lpad(i::text, 5, '0'), 'notes', jsonb_build_object('last', i > 4990, 'same', i % 2, 'v', jsonb_build_object('__type__', '__vector__',
			'value', jsonb_build_array(CASE WHEN i % 2 = 0 THEN i ELSE -1 END, 0, 0))), 1 FROM generate_series(1, 5000) i`); err != nil {
		t.Fatal(err)
	}
	build(t, st, vectorConfig(t, plainVectors).All())
	near := func(x float64, where ...query.Filter) query.Query {
		return query.Query{Collection: "notes", Limit: 3, Where: where, OrderBy: []query.Order{{Field: query.DocumentID, Direction: "desc"}},
			Nearest: &query.Nearest{Field: "v", Vector: []float64{x, 0, 0}, Measure: query.Euclidean}}
	}
	for _, c := range []struct {
		name string
		q    query.Query
		used bool
	}{
		{"nearest", near(700), true},
		{"a filter that many match", near(700, query.Filter{Field: "same", Op: "==", Value: 0}), true},
		{"a filter that few match", near(0, query.Filter{Field: "last", Op: "==", Value: true}), false},
		{"thousands as near", near(-1), false},
	} {
		if used := candidates(t, st, c.q, nil) != nil; used != c.used {
			t.Errorf("%s: used %v", c.name, used)
		}
		want, err := answer(ctx, &Store{Pool: st.Pool}, c.q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := answer(ctx, st, c.q, nil); err != nil || got != want {
			t.Errorf("%s:\n got %s %v\nwant %s", c.name, got, err, want)
		}
	}
}

// Without pgvector the index is skipped: nobody waits for it, and queries work.
func TestVectorIndexWithoutTheExtension(t *testing.T) {
	st, ctx := openStore(t)
	put(t, st, "notes/a", map[string]any{"v": vec(1, 0, 0)})
	conf := vectorConfig(t, plainVectors)
	if err := st.DeclareIndexes(ctx, conf.All()); err != nil {
		t.Fatal(err)
	}
	if err := st.failIndex(ctx, 1, conf.Arrays[0].Name(), errNoVectors); err != nil {
		t.Fatal(err)
	}
	all, err := st.IndexStates(ctx, 1)
	if err != nil || len(all) != 1 || all[0].State != IndexSkipped || !strings.Contains(all[0].Error, "pgvector") {
		t.Fatalf("%+v %v", all, err)
	}
	for _, want := range [][]query.Index{nil, conf.All()} {
		if left := PendingIndexes(all, want); len(left) > 0 {
			t.Errorf("waits for %+v", left)
		}
	}
	res, err := st.Query(ctx, query.Query{Collection: "notes", Limit: 1, Nearest: &query.Nearest{Field: "v", Vector: []float64{1, 0, 0}, Measure: query.Cosine}}, nil)
	if err != nil || len(res.Docs) != 1 {
		t.Errorf("%+v %v", res, err)
	}
	// Once it is due again and pgvector is there, it is built.
	if _, err := st.Pool.Exec(ctx, `UPDATE projection_index_errors SET at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if all, err = st.IndexStates(ctx, 1); err != nil || all[0].State != IndexReady {
		t.Errorf("%+v %v", all, err)
	}
}

// Its table goes with the index and with the generation.
func TestVectorIndexIsDropped(t *testing.T) {
	st, ctx := openStore(t)
	conf := vectorConfig(t, teamVectors)
	build(t, st, conf.All())
	left := func() (names []string) {
		names, err := texts(ctx, st.Pool, `SELECT relname::text FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname LIKE 'docs_g1_ixa%'
			UNION ALL SELECT proname::text FROM pg_proc WHERE pronamespace = current_schema()::regnamespace AND proname LIKE 'docs_g1_ixa%'`)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if !slices.Contains(left(), query.ArrayTable("docs_g1", conf.Arrays[0])) {
		t.Fatal(left())
	}
	if err := st.DeclareIndexes(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.BuildDeclaredIndexes(ctx, 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if n := left(); len(n) > 0 {
		t.Error(n)
	}
}

// The longest vectors that Firestore takes don't fit a page beside anything else.
func TestLongestVectorIndex(t *testing.T) {
	st, ctx := openStore(t)
	conf := vectorConfig(t, `{"collectionGroup":"notes","fields":[{"fieldPath":"v","vectorConfig":{"dimension":2048,"flat":{}}}]}`)
	build(t, st, conf.All())
	v, vs := make([]float64, 2048), make([]any, 2048)
	for i := range v {
		v[i] = math.Sin(float64(i))
		vs[i] = v[i]
	}
	put(t, st, "notes/a", map[string]any{"v": vec(vs...)})
	q := query.Query{Collection: "notes", Limit: 1, Nearest: &query.Nearest{Field: "v", Vector: v, Measure: query.Euclidean}}
	if candidates(t, st, q, nil) == nil {
		t.Error("no candidates")
	}
	if res, err := st.Query(ctx, q, nil); err != nil || len(res.Docs) != 1 || *res.Docs[0].Distance != 0 {
		t.Errorf("%+v %v", res.Docs, err)
	}
}
