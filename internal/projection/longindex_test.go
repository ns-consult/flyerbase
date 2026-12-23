package projection

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// noise is n characters that don't compress, so Postgres can't squeeze them
// into an index entry.
func noise(n int) string {
	r := rand.New(rand.NewPCG(1, 2))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('0' + r.IntN(75))
	}
	return string(b)
}

// A long value in an indexed field must not stop the projection, and
// queries over the index still find and order such documents.
func TestLongIndexedValues(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ix := query.Index{Group: "p", Fields: []query.Order{{Field: "s", Direction: "asc"}, {Field: "n", Direction: "asc"}}}
	if err := e.store.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatal(err)
	}
	long := noise(5000)
	var list []any
	obj := map[string]any{}
	for i := range 1500 {
		list = append(list, long[i*3:i*3+9])
		obj[fmt.Sprintf("k%d", i)] = long[i*3 : i*3+9]
	}
	var seq uint64
	for id, v := range map[string]any{
		"b-long": long + "1", "a-long": long + "2", "short": "m", "other": long[:255], "list": list, "object": obj,
	} {
		seq = write(t, e.log, event.DocumentCreated, "p/"+id, commitlog.Any, map[string]any{"s": v, "n": 1})
	}
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatalf("the projection stopped: %v", err)
	}
	// The path of the longest document the Data API takes.
	path := "p/" + noise(1022)
	seq = write(t, e.log, event.DocumentCreated, path, commitlog.Any, map[string]any{"s": long, "n": 2})
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatalf("the projection stopped on a long path: %v", err)
	}

	find := func(q query.Query) string {
		t.Helper()
		q.Collection = "p"
		r, err := e.store.Query(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(paths(r), ",")
	}
	where := func(f, op string, v any) query.Filter { return query.Filter{Field: f, Op: op, Value: v} }
	byN := []query.Order{{Field: "n"}}
	for what, c := range map[string]struct{ got, want string }{
		"equality on the whole string": {find(query.Query{Where: []query.Filter{where("s", "==", long+"1")}, OrderBy: byN}), "p/b-long"},
		"equality on a prefix of it":   {find(query.Query{Where: []query.Filter{where("s", "==", long[:256])}, OrderBy: byN}), ""},
		"equality on a long array":     {find(query.Query{Where: []query.Filter{where("s", "==", list)}, OrderBy: byN}), "p/list"},
		"equality on another array":    {find(query.Query{Where: []query.Filter{where("s", "==", list[:1499])}, OrderBy: byN}), ""},
		"a range past the kept prefix": {find(query.Query{Where: []query.Filter{where("s", ">", long+"1"), where("s", "<", long+"3"), where("n", "==", 1)}}), "p/a-long"},
		"a closed range":               {find(query.Query{Where: []query.Filter{where("s", ">=", long+"1"), where("s", "<=", long+"1"), where("n", "==", 1)}}), "p/b-long"},
		"order past the kept prefix":   {find(query.Query{Where: []query.Filter{where("s", ">=", long[:200]), where("s", "<", long[:200]+"\u007f"), where("n", "==", 1)}, OrderBy: []query.Order{{Field: "s"}}}), "p/other,p/a-long,p/b-long"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %s, want %s", what, c.got, c.want)
		}
	}

	// Pages go on from inside a run of strings alike in what orders them.
	var got []string
	q := query.Query{Collection: "p", Limit: 1, Where: []query.Filter{where("n", "==", 1)}, OrderBy: []query.Order{{Field: "s"}}}
	for range 10 {
		r, err := e.store.Query(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, paths(r)...)
		if r.Next == "" {
			break
		}
		q.StartAfter = r.Next
	}
	all := find(query.Query{Where: []query.Filter{where("n", "==", 1)}, OrderBy: []query.Order{{Field: "s"}}})
	if strings.Join(got, ",") != all || len(got) != 6 {
		t.Errorf("paged %v, want %s", got, all)
	}
}
