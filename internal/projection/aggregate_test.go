package projection

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

func TestAggregate(t *testing.T) {
	st := seedQuery(t)
	ctx := context.Background()
	count := query.Aggregation{Alias: "n", Op: "count"}
	sum := query.Aggregation{Alias: "total", Op: "sum", Field: "pop"}
	avg := query.Aggregation{Alias: "mean", Op: "avg", Field: "pop"}
	f := func(field, op string, v any) query.Filter { return query.Filter{Field: field, Op: op, Value: v} }
	cases := []struct {
		name  string
		q     query.Query
		aggs  []query.Aggregation
		extra query.Pred
		want  map[string]any
	}{
		// tok's pop is a string: counted, but not summed or averaged.
		{"all", query.Query{Collection: "cities"}, []query.Aggregation{count, sum, avg}, nil,
			map[string]any{"n": int64(6), "total": json.Number("27085000.5"), "mean": 5417000.1}},
		{"integers stay exact", query.Query{Collection: "cities", Where: []query.Filter{f("state", "==", "CA")}}, []query.Aggregation{sum}, nil,
			map[string]any{"total": json.Number("4770000")}},
		{"up to", query.Query{Collection: "cities"}, []query.Aggregation{{Op: "count", UpTo: 3}}, nil,
			map[string]any{"aggregate_0": int64(3)}},
		{"nothing to sum", query.Query{Collection: "cities"}, []query.Aggregation{{Alias: "s", Op: "sum", Field: "`no such`"}, {Alias: "a", Op: "avg", Field: "nope"}}, nil,
			map[string]any{"s": json.Number("0"), "a": nil}},
		{"limit takes the first in order", query.Query{Collection: "cities", Limit: 2, OrderBy: []query.Order{{Field: "pop", Direction: "desc"}}},
			[]query.Aggregation{count, sum}, nil, map[string]any{"n": int64(2), "total": json.Number("21500000")}},
		{"or", query.Query{Collection: "cities", Where: []query.Filter{{Or: []query.Filter{f("state", "==", "TX"), f("capital", "==", true)}}}},
			[]query.Aggregation{count}, nil, map[string]any{"n": int64(2)}},
		{"extra predicate (rules)", query.Query{Collection: "cities"}, []query.Aggregation{count}, query.Cmp("state", "==", "CA"),
			map[string]any{"n": int64(2)}},
		// Summing a field reads only the documents that have it, as Firestore does.
		{"aggregated fields must be present", query.Query{Collection: "cities"}, []query.Aggregation{count, {Alias: "s", Op: "sum", Field: "meta.rank"}}, nil,
			map[string]any{"n": int64(5), "s": json.Number("15")}},
		{"collection group", query.Query{CollectionGroup: "landmarks"}, []query.Aggregation{count}, nil, map[string]any{"n": int64(1)}},
		{"beyond the page limit", query.Query{Collection: "cities", Limit: 5000}, []query.Aggregation{count}, nil, map[string]any{"n": int64(6)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := st.Aggregate(ctx, c.q, c.aggs, c.extra)
			if err != nil {
				t.Fatal(err)
			}
			if r.ReadAt != 99 || len(r.Values) != len(c.want) {
				t.Fatalf("%+v", r)
			}
			for k, v := range c.want {
				if r.Values[k] != v {
					t.Errorf("%s = %#v, want %#v", k, r.Values[k], v)
				}
			}
		})
	}
	for _, bad := range [][]query.Aggregation{
		nil,
		{count, count},
		{{Op: "max", Field: "pop"}},
		{{Op: "sum"}},
		{{Op: "count", Field: "pop"}},
		{{Op: "sum", Field: "pop", UpTo: 2}},
		{{Op: "avg", Field: "__name__"}},
		{count, sum, avg, {Op: "count"}, {Op: "count"}, {Op: "count"}},
	} {
		if _, err := st.Aggregate(ctx, query.Query{Collection: "cities"}, bad, nil); !errors.Is(err, query.ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}
