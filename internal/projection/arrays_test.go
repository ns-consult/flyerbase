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
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const arrayIndexes = `{"indexes":[
	{"collectionGroup":"posts","fields":[{"fieldPath":"scopes","arrayConfig":"CONTAINS"},{"fieldPath":"tenant","order":"ASCENDING"},{"fieldPath":"t","order":"DESCENDING"}]},
	{"collectionGroup":"posts","fields":[{"fieldPath":"scopes","arrayConfig":"CONTAINS"},{"fieldPath":"t","order":"ASCENDING"}]},
	{"collectionGroup":"posts","fields":[{"fieldPath":"scopes","arrayConfig":"CONTAINS"},{"fieldPath":"tenant"},{"fieldPath":"t","order":"DESCENDING"},{"fieldPath":"u","order":"ASCENDING"}]},
	{"collectionGroup":"posts","queryScope":"COLLECTION_GROUP","fields":[{"fieldPath":"scopes","arrayConfig":"CONTAINS"},{"fieldPath":"t","order":"DESCENDING"}]}]}`

func arrayStore(t *testing.T) (*Store, query.IndexConfig) {
	t.Helper()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	conf, err := query.ParseIndexConfig(strings.NewReader(arrayIndexes))
	if err != nil {
		t.Fatal(err)
	}
	if len(conf.Arrays) != 4 {
		t.Fatalf("%v", conf.Arrays)
	}
	return st, conf
}

func build(t *testing.T, st *Store, ixs []query.Index) {
	t.Helper()
	if err := st.DeclareIndexes(t.Context(), ixs); err != nil {
		t.Fatal(err)
	}
	if err := st.BuildDeclaredIndexes(t.Context(), 0, slog.Default()); err != nil {
		t.Fatal(err)
	}
	all, err := st.IndexStates(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if left := PendingIndexes(all, ixs); len(left) > 0 {
		t.Fatalf("not ready: %+v", left)
	}
}

type putter struct {
	st  *Store
	rng *rand.Rand
	seq uint64
}

var someTimes = []any{1, 2, 2.5, 3, "a", "b", strings.Repeat("long", 80) + "1", strings.Repeat("long", 80) + "2", nil, true, "NaN", "Infinity", []any{1}, map[string]any{"a": 1}}

var someScopes = []any{"s1", "s2", "s3", 1, 1.0, "1", nil, true, map[string]any{"k": 1}, []any{"s1"}}

// put writes, writes again or deletes a few documents in one batch, as a materializer does.
func (p *putter) put(ctx context.Context) error {
	var b batch
	for range 1 + p.rng.IntN(8) {
		p.seq++
		coll := []string{"posts", "a/b/posts", "other"}[p.rng.IntN(3)]
		path := fmt.Sprintf("%s/d%d", coll, p.rng.IntN(150))
		data, types := map[string]any{"body": p.seq}, map[string]string{}
		set := func(f string, v any) {
			if p.rng.IntN(12) == 0 {
				return
			}
			data[f] = v
			if s, ok := v.(string); ok && (s == "NaN" || s == "Infinity") && p.rng.IntN(2) == 0 {
				types[f] = "double"
			}
		}
		set("t", someTimes[p.rng.IntN(len(someTimes))])
		set("u", p.rng.IntN(3))
		set("tenant", []any{"x", "y"}[p.rng.IntN(2)])
		scopes := []any{}
		for range p.rng.IntN(5) {
			scopes = append(scopes, someScopes[p.rng.IntN(len(someScopes))])
		}
		set("scopes", scopes)
		if p.rng.IntN(15) == 0 {
			data["scopes"] = "s1"
		}
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if p.rng.IntN(10) == 0 {
			if _, err := p.st.Pool.Exec(ctx, `DELETE FROM docs_g1 WHERE path = $1`, path); err != nil {
				return err
			}
			continue
		}
		if err := p.upsert(ctx, &b, path, coll, raw, types, p.rng.IntN(8) == 0); err != nil {
			return err
		}
	}
	return nil
}

func (p *putter) upsert(ctx context.Context, _ *batch, path, coll string, raw []byte, types map[string]string, deleted bool) error {
	ty, _ := json.Marshal(types)
	var data any = string(raw)
	if deleted {
		data = nil
	}
	_, err := p.st.Pool.Exec(ctx, upsertSQL(1), []string{path}, []string{coll}, []any{data}, []int64{int64(p.seq)}, []bool{deleted}, []any{nil}, []any{nil}, []any{string(ty)})
	return err
}

// An index with an array gives the pages that a query without one gives, whatever was
// written before, while and after it was built.
func TestArrayIndexesAnswerAlike(t *testing.T) {
	st, conf := arrayStore(t)
	ctx := t.Context()
	p := &putter{st: st, rng: rand.New(rand.NewPCG(7, 9)), seq: 1}
	for range 150 {
		if err := p.put(ctx); err != nil {
			t.Fatal(err)
		}
	}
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
	plain := &Store{Pool: st.Pool}      // knows of no index
	compare := func(extra query.Pred) { // extra is what the rules add
		t.Helper()
		served, found := 0, 0
		for _, q := range arrayQueries() {
			nq, err := q.Normalize()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := query.ServingArray(nq, conf.Arrays); !ok {
				t.Fatalf("no index serves %+v", q)
			}
			served++
			for page := 0; ; page++ {
				want, err := plain.Query(ctx, q, extra)
				if err != nil {
					t.Fatal(err)
				}
				got, err := st.With(false).Query(ctx, q, extra)
				if err != nil {
					t.Fatalf("%+v: %v", q, err)
				}
				name := func(d Doc) string { return d.Path }
				w, g := pathsOf(want.Docs, name), pathsOf(got.Docs, name)
				if !slices.Equal(w, g) || want.Next != got.Next {
					t.Fatalf("%+v page %d:\ngot  %v\nwant %v", q, page, g, w)
				}
				found += len(g)
				if want.Next == "" {
					break
				}
				if page%2 == 0 {
					q.StartAfter, q.StartAt = want.Next, ""
				} else {
					q.StartAfter, q.StartAt = "", want.Next
				}
				if page > 40 {
					break
				}
			}
		}
		if found < 500 {
			t.Errorf("%d queries found only %d documents", served, found)
		}
	}
	compare(nil)
	for range 100 {
		if err := p.put(ctx); err != nil {
			t.Fatal(err)
		}
	}
	compare(query.Or(query.Cmp("u", "==", 1), query.Has("tenant")))
	// The rows are just those that a new index would have.
	for _, ix := range conf.Arrays {
		sum := func() (s string) {
			if err := st.Pool.QueryRow(ctx, `SELECT count(*) || ' ' || coalesce(md5(string_agg(r::text, ',' ORDER BY r::text)), '') FROM `+query.ArrayTable(Table(1), ix)+` r`).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return s
		}
		kept := sum()
		ddl, err := query.ArrayIndexDDL(Table(1), ix, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Pool.Exec(ctx, ddl.Drop); err != nil {
			t.Fatal(err)
		}
		build(t, st, conf.All())
		if again := sum(); kept != again || strings.HasPrefix(kept, "0 ") {
			t.Errorf("%s: kept %s, built %s", ix, kept, again)
		}
	}
}

func pathsOf(ds []Doc, name func(Doc) string) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = name(d)
	}
	return out
}

func arrayQueries() []query.Query {
	var out []query.Query
	for _, s := range []any{"s1", "s2", 1, "1", nil, map[string]any{"k": 1}, []any{"s1"}} {
		has := query.Filter{Field: "scopes", Op: "array-contains", Value: s}
		tenant := query.Filter{Field: "tenant", Op: "==", Value: "x"}
		for _, dir := range []string{"asc", "desc"} {
			by := []query.Order{{Field: "t", Direction: dir}}
			out = append(out,
				query.Query{Collection: "posts", Limit: 3, Where: []query.Filter{has}, OrderBy: by},
				query.Query{CollectionGroup: "posts", Limit: 3, Where: []query.Filter{has}, OrderBy: by},
				query.Query{Collection: "posts", Limit: 3, Where: []query.Filter{tenant, has}, OrderBy: by},
				query.Query{Collection: "posts", Limit: 3, Where: []query.Filter{tenant, has}, OrderBy: append(slices.Clone(by), query.Order{Field: "u", Direction: map[string]string{"asc": "desc", "desc": "asc"}[dir]})},
				query.Query{Collection: "posts", Limit: 3, Where: []query.Filter{tenant, has, {Field: "u", Op: "in", Value: []any{0, 2}}}, OrderBy: by},
				query.Query{Collection: "posts", Limit: 3, Where: []query.Filter{tenant, has}, OrderBy: append([]query.Order{{Field: "tenant", Direction: "desc"}}, by...)})
			for _, op := range []string{"<", "<=", ">", ">="} {
				for _, v := range []any{2, "b", strings.Repeat("long", 80) + "1", math.Inf(1)} {
					out = append(out, query.Query{Collection: "posts", Limit: 4, Where: []query.Filter{has, {Field: "t", Op: op, Value: v}}, OrderBy: by})
				}
			}
		}
	}
	return out
}

// A page reads about as many rows as it has, for a scope with few documents and for one
// with many, with a tenant and without, and further on as at the start.
func TestArrayIndexReadsAPageOnly(t *testing.T) {
	st, conf := arrayStore(t)
	ctx := t.Context()
	// Scope big is in half of the documents, and each of the others in 40 of 20,000.
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'posts/p' || i, 'posts', jsonb_build_object('t', i, 'tenant', 'x' || i % 2,
			'scopes', jsonb_build_array('s' || i % 500, CASE WHEN i % 4 < 2 THEN 'big' ELSE 'rest' END)), i
		FROM generate_series(1, 20000) i; ANALYZE docs_g1`); err != nil {
		t.Fatal(err)
	}
	build(t, st, conf.All())
	for _, scope := range []string{"s7", "big"} {
		has := query.Filter{Field: "scopes", Op: "array-contains", Value: scope}
		by := []query.Order{{Field: "t", Direction: "desc"}}
		for name, q := range map[string]query.Query{
			"tenant": {Collection: "posts", Limit: 10, OrderBy: by, Where: []query.Filter{has, {Field: "tenant", Op: "==", Value: "x1"}}},
			"order":  {Collection: "posts", Limit: 10, OrderBy: by, Where: []query.Filter{has}},
			"group":  {CollectionGroup: "posts", Limit: 10, OrderBy: by, Where: []query.Filter{has}},
		} {
			for page := range 3 {
				ix, ok := query.ServingArray(must(q.Normalize()), conf.Arrays)
				if !ok {
					t.Fatalf("%s: no index", name)
				}
				rows, plan := st.arrayPlan(t, q, ix)
				if rows > 12 || !strings.Contains(plan, ix.Name()) {
					t.Errorf("%s of %s, page %d read %v rows:\n%s", name, scope, page, rows, plan)
				}
				r, err := st.Query(ctx, q, nil)
				if err != nil || len(r.Docs) != 10 {
					t.Fatalf("%d documents, %v", len(r.Docs), err)
				}
				q.StartAfter = r.Next
			}
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// arrayPlan runs a query as Store.Query does, and says how many rows of the index it read.
func (s *Store) arrayPlan(t *testing.T, q query.Query, ix query.Index) (float64, string) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, ok, err := s.With(false).arrayRead(ctx, tx, must(q.Normalize()), nil)
	if err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	var raw []byte
	if err := tx.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+c.SQL, c.Args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	type node struct {
		Index   string  `json:"Index Name"`
		Rows    float64 `json:"Actual Rows"`
		Removed float64 `json:"Rows Removed by Filter"`
		Plans   []node  `json:"Plans"`
	}
	var plans []struct{ Plan node }
	if err := json.Unmarshal(raw, &plans); err != nil {
		t.Fatal(err)
	}
	rows := math.Inf(1)
	var walk func(node)
	walk = func(n node) {
		if strings.HasSuffix(n.Index, ix.Name()) {
			rows = n.Rows + n.Removed
		}
		for _, p := range n.Plans {
			walk(p)
		}
	}
	walk(plans[0].Plan)
	return rows, string(raw)
}

// Nothing of an index stays once it isn't declared any more, a build that stopped halfway
// begins again, and a generation takes its indexes with it.
func TestArrayIndexIsDropped(t *testing.T) {
	st, conf := arrayStore(t)
	ctx := t.Context()
	left := func(want int) {
		t.Helper()
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relname LIKE '%\_ixa\_%\_t')
			+ (SELECT count(*) FROM pg_proc WHERE pronamespace = current_schema()::regnamespace AND proname LIKE '%\_ixa\_%')
			+ (SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid WHERE c.relnamespace = current_schema()::regnamespace AND NOT t.tgisinternal)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("%d tables, functions and triggers, want %d", n, want)
		}
	}
	ddl, err := query.ArrayIndexDDL(Table(1), conf.Arrays[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, ddl.Create); err != nil { // and the process died
		t.Fatal(err)
	}
	build(t, st, conf.All())
	left(16)
	build(t, st, conf.Indexes)
	left(0)

	if _, err := st.Pool.Exec(ctx, ddl.Create); err != nil {
		t.Fatal(err)
	}
	build(t, st, conf.Indexes) // half built, and then taken out of the file
	left(0)

	gen, err := st.NewGeneration(ctx, StateActive, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	build(t, st, conf.All())
	left(32)
	if err := st.DropGeneration(ctx, gen); err != nil {
		t.Fatal(err)
	}
	left(16)
}

// A version from before such indexes reads one that it can't build, and no other.
func TestArrayIndexForAnOlderVersion(t *testing.T) {
	ix := query.Index{Group: "posts", Contains: "scopes", Fields: []query.Order{{Field: "t", Direction: "asc"}}}
	b, err := encodeIndex(ix)
	if err != nil {
		t.Fatal(err)
	}
	var older struct {
		Group      string
		Fields     []query.Order
		GroupScope bool
	}
	if err := json.Unmarshal(b, &older); err != nil {
		t.Fatal(err)
	}
	if _, err := query.IndexDDL(Table(1), query.Index{Group: older.Group, Fields: older.Fields}, true); err == nil {
		t.Error("it would build an index")
	}
	if back, err := decodeIndex(b); err != nil || back.String() != ix.String() {
		t.Errorf("%s %v", back, err)
	}
}

// Writes that hold documents while an index is filled neither stop it nor are lost.
func TestArrayIndexFillsBesideWriters(t *testing.T) {
	st, conf := arrayStore(t)
	ctx := t.Context()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'posts/p' || i, 'posts', jsonb_build_object('t', i, 'tenant', 'x', 'scopes', '["a"]'::jsonb), 1 FROM generate_series(1, 3000) i`); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				// Backwards, against the order in which the index is filled.
				if _, err := st.Pool.Exec(ctx, `UPDATE docs_g1 SET data = jsonb_set(data, '{scopes}', to_jsonb(ARRAY['w' || $1::int]))
					WHERE path IN (SELECT 'posts/p' || n FROM generate_series($2::int, $2::int - 60, -1) n)`, w, 3000-(i*61+w*997)%2900); err != nil && !strings.Contains(err.Error(), "deadlock") {
					t.Error(err)
					return
				}
			}
		})
	}
	build(t, st, conf.Arrays[1:2])
	close(stop)
	wg.Wait()
	var wrong int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM docs_g1 d FULL JOIN `+query.ArrayTable(Table(1), conf.Arrays[1])+` x ON x.x_path = d.path
		AND x.x_elem = jsonb_hash_extended(d.data #> '{scopes,0}', 0) WHERE d.path IS NULL OR x.x_path IS NULL`).Scan(&wrong); err != nil || wrong > 0 {
		t.Errorf("%d rows are missing or too many, %v", wrong, err)
	}
}
