package projection

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// vec is a vector as the Firestore SDKs store it.
func vec(vs ...any) map[string]any {
	return map[string]any{"__type__": "__vector__", "value": vs}
}

func openStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return st, t.Context()
}

func put(t *testing.T, s *Store, path string, data map[string]any) {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(t.Context(), `INSERT INTO docs_g1 (path, collection, data, seq) VALUES ($1, $2, $3::jsonb, 1)`, path, Collection(path), b); err != nil {
		t.Fatal(err)
	}
}

// The order, the distances and what is left out are what Firestore's emulator answers.
func TestNearest(t *testing.T) {
	s, ctx := openStore(t)
	for id, data := range map[string]map[string]any{
		"a": {"v": vec(1, 0), "k": 1},
		"b": {"v": vec(0, 1), "k": 1},
		"c": {"v": vec(3, 3), "k": 2},
		"d": {"v": vec(1, 2, 3), "k": 1},
		"e": {"v": []any{1, 0}, "k": 1},
		"f": {"k": 1},
		"g": {"v": vec(0, 0), "k": 1},
		"h": {"v": vec(1, 0), "k": 2, "m": map[string]any{"v": vec(2, 0)}},
		"i": {"v": vec(-1, 0), "k": 3},
	} {
		put(t, s, "notes/"+id, data)
	}
	put(t, s, "notes/a/sub/s1", map[string]any{"v": vec(1, 1)})

	ask := func(q query.Query, n query.Nearest) string {
		t.Helper()
		if q.Collection == "" && q.CollectionGroup == "" {
			q.Collection = "notes"
		}
		if n.Field == "" {
			n.Field = "v"
		}
		if n.Vector == nil {
			n.Vector = []float64{1, 0}
		}
		q.Nearest = &n
		res, err := s.Query(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Next != "" {
			t.Errorf("a nearest query has a next page")
		}
		var out []string
		for _, d := range res.Docs {
			out = append(out, fmt.Sprintf("%s=%.4g", d.Path[strings.LastIndex(d.Path, "/")+1:], *d.Distance))
		}
		return strings.Join(out, " ")
	}
	le := func(f float64) *float64 { return &f }
	where := func(op string, v any) query.Query {
		return query.Query{Where: []query.Filter{{Field: "k", Op: op, Value: v}}}
	}
	for _, c := range []struct {
		name string
		q    query.Query
		n    query.Nearest
		want string
	}{
		{"euclidean", query.Query{}, query.Nearest{Measure: "euclidean"}, "a=0 h=0 g=1 b=1.414 i=2 c=3.606"},
		{"cosine", query.Query{}, query.Nearest{Measure: "cosine"}, "a=0 h=0 c=0.2929 b=1 i=2 g=NaN"},
		{"dot product", query.Query{}, query.Nearest{Measure: "dot_product"}, "c=3 a=1 h=1 b=0 g=0 i=-1"},
		{"zeros asked for", query.Query{}, query.Nearest{Measure: "cosine", Vector: []float64{0, 0}}, "a=NaN b=NaN c=NaN g=NaN h=NaN i=NaN"},
		{"no further than", query.Query{}, query.Nearest{Measure: "euclidean", Threshold: le(math.Sqrt2)}, "a=0 h=0 g=1 b=1.414"},
		{"cosine, no further than", query.Query{}, query.Nearest{Measure: "cosine", Threshold: le(3)}, "a=0 h=0 c=0.2929 b=1 i=2"},
		{"no less similar than", query.Query{}, query.Nearest{Measure: "dot_product", Threshold: le(1)}, "c=3 a=1 h=1"},
		{"limit", query.Query{Limit: 3}, query.Nearest{Measure: "euclidean"}, "a=0 h=0 g=1"},
		{"equal", where("==", 1), query.Nearest{Measure: "euclidean"}, "a=0 g=1 b=1.414"},
		{"in", where("in", []any{2, 3}), query.Nearest{Measure: "euclidean"}, "h=0 i=2 c=3.606"},
		{"above", where(">", 1), query.Nearest{Measure: "euclidean"}, "h=0 i=2 c=3.606"},
		{"ties by the order", query.Query{OrderBy: []query.Order{{Field: "k", Direction: "desc"}}}, query.Nearest{Measure: "euclidean"}, "h=0 a=0 g=1 b=1.414 i=2 c=3.606"},
		{"in a map", query.Query{}, query.Nearest{Measure: "euclidean", Field: "m.v"}, "h=1"},
		{"subcollection", query.Query{Collection: "notes/a/sub"}, query.Nearest{Measure: "euclidean"}, "s1=1"},
		{"group", query.Query{CollectionGroup: "sub"}, query.Nearest{Measure: "euclidean"}, "s1=1"},
		{"other length", query.Query{}, query.Nearest{Measure: "euclidean", Vector: []float64{1, 2, 3}}, "d=0"},
	} {
		if got := ask(c.q, c.n); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}

	// Rules are a filter: the nearest that may be read are found, however many are nearer.
	res, err := s.Query(ctx, query.Query{Collection: "notes", Limit: 1, Nearest: &query.Nearest{Field: "v", Vector: []float64{1, 0}, Measure: "euclidean"}},
		query.Cmp("k", query.OpEq, 3))
	if err != nil || len(res.Docs) != 1 || res.Docs[0].Path != "notes/i" {
		t.Errorf("behind a rule: %+v %v", res.Docs, err)
	}

	// A count is of what the query returns.
	agg, err := s.Aggregate(ctx, query.Query{Collection: "notes", Limit: 4, Nearest: &query.Nearest{Field: "v", Vector: []float64{1, 0}, Measure: "euclidean"}},
		[]query.Aggregation{{Alias: "n", Op: "count"}, {Alias: "s", Op: "sum", Field: "k"}}, nil)
	if err != nil || fmt.Sprintf("%v %v", agg.Values["n"], agg.Values["s"]) != "4 5" {
		t.Errorf("aggregate: %v %v", agg.Values, err)
	}
}

// Whatever one document holds, the query finds the others.
func TestNearestOddVectors(t *testing.T) {
	s, ctx := openStore(t)
	for i, v := range []any{
		vec(1e300, 1e300), vec(-1e300, 1e300), vec(1e-300, 5e-324), vec(1e-70, 1e75), vec(1.0000001e75, -1e75),
		vec("NaN", 1), vec("Infinity", "-Infinity"), vec("abc", 1), vec(nil, true), vec([]any{1}, []any{2}), vec(map[string]any{}, 1),
		vec(json.Number("1e-4000"), 1), vec(math.MaxFloat64, math.SmallestNonzeroFloat64),
		map[string]any{"__type__": "__vector__"}, map[string]any{"__type__": "__vector__", "value": "ab"},
		map[string]any{"__type__": 1, "value": []any{1, 1}}, "text", nil, 7,
	} {
		put(t, s, fmt.Sprintf("odd/x%02d", i), map[string]any{"v": v})
	}
	put(t, s, "odd/good", map[string]any{"v": vec(1, 1)})
	for _, m := range []string{"euclidean", "cosine", "dot_product"} {
		for _, q := range [][]float64{{1, 1}, {1e300, -1e300}, {1e-300, 1}, {1e-70, 1e75}, {1e-150, 1e-150}} {
			res, err := s.Query(ctx, query.Query{Collection: "odd", Nearest: &query.Nearest{Field: "v", Vector: q, Measure: m}}, nil)
			if err != nil {
				t.Fatalf("%s to %v: %v", m, q, err)
			}
			if len(res.Docs) != 14 {
				t.Errorf("%s to %v: %d documents, want 14", m, q, len(res.Docs))
			}
			if m == "euclidean" && q[0] == 1 && res.Docs[0].Path != "odd/good" {
				t.Errorf("nearest is %s", res.Docs[0].Path)
			}
		}
	}
}
