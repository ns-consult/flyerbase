package projection

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// analyzed runs q on generation 1 and returns its plan, and how many documents it read.
func analyzed(t *testing.T, st *Store, q query.Query) (string, int) {
	t.Helper()
	c, err := query.Compile(q, Table(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.Pool.Query(context.Background(), "EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+c.SQL, c.Args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	read := 0
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan.WriteString(line + "\n")
		if m := regexp.MustCompile(`(?:Removed by Filter: |Scan.* rows=)(\d+)`).FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			read += n
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return plan.String(), read
}

// wantedIndexes waits until n indexes are written down.
func wantedIndexes(t *testing.T, st *Store, n int) {
	t.Helper()
	got := 0
	for range 200 {
		if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM projection_single_indexes`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got == n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%d indexes are written down, want %d", got, n)
}

// A query with one order, or a range on one field, gets an index without anybody
// declaring it, and then reads about as many documents as it returns. With
// SINGLE_FIELD_DOCS=1000000 on as many documents.
func TestSingleFieldIndexes(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t), Singles: &SingleIndexes{}}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	docs := 50_000
	if n, err := strconv.Atoi(os.Getenv("SINGLE_FIELD_DOCS")); err == nil {
		docs = n
	}
	if _, err := st.Pool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT c || '/x' || i, c, jsonb_build_object('t', i::bigint * 7919 %% %[1]d, 'same', 1, 's', 'v' || i), i
		FROM (SELECT i, CASE WHEN i %% 10 = 0 THEN 'teams/a/tasks' ELSE 'tasks' END c FROM generate_series(1, %[1]d) i) x`, docs)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `ANALYZE docs_g1`); err != nil {
		t.Fatal(err)
	}
	desc := []query.Order{{Field: "t", Direction: "desc"}}
	where := func(op string, v any) []query.Filter { return []query.Filter{{Field: "t", Op: op, Value: v}} }
	queries := map[string]query.Query{
		"ordered":                  {Collection: "tasks", OrderBy: desc, Limit: 50},
		"over":                     {Collection: "tasks", Where: where(">", docs/2), Limit: 50},
		"under":                    {Collection: "tasks", Where: where("<", docs/2)},
		"between":                  {Collection: "tasks", Where: append(where(">", docs/2), where("<", docs/2+10)...), Limit: 50},
		"all alike":                {Collection: "tasks", OrderBy: []query.Order{{Field: "same"}}, Limit: 50},
		"a collection group":       {CollectionGroup: "tasks", OrderBy: desc, Limit: 50},
		"over, a collection group": {CollectionGroup: "tasks", Where: where(">", docs/2), Limit: 50},
	}
	before := map[string]string{}
	run := func(name string) string {
		var got []string
		q := queries[name]
		for range 4 { // pages
			r, err := st.Query(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, paths(r)...)
			if q.StartAfter = r.Next; r.Next == "" {
				break
			}
		}
		return strings.Join(got, " ")
	}
	for name := range queries {
		start := time.Now()
		before[name] = run(name)
		t.Logf("%s: %s without an index", name, time.Since(start))
	}
	wantedIndexes(t, st, 3)
	start := time.Now()
	if err := st.BuildSingleIndexes(ctx, nil, slog.Default()); err != nil {
		t.Fatal(err)
	}
	t.Logf("built in %s", time.Since(start))
	for name, q := range queries {
		start := time.Now()
		if got := run(name); got != before[name] {
			t.Errorf("%s: %s\nwithout an index: %s", name, got, before[name])
		}
		t.Logf("%s: %s", name, time.Since(start))
		for page := range 4 {
			plan, read := analyzed(t, st, q)
			if limit := max(q.Limit, 100); !strings.Contains(plan, "using docs_g1_ix") || read > 2*limit {
				t.Errorf("%s, page %d: %d documents read\n%s", name, page, read, plan)
			}
			r, err := st.Query(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if q.StartAfter = r.Next; r.Next == "" {
				break
			}
		}
	}
	if todo, err := st.singleWork(ctx, nil); err != nil || len(todo) != 0 {
		t.Errorf("still to do: %+v, %v", todo, err)
	}
}

// Which indexes are written down, built, left out and dropped.
func TestSingleFieldIndexesKept(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t), Singles: &SingleIndexes{}}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT c || '/' || i, c, jsonb_build_object('t', i), i FROM generate_series(1, 1000) i, (VALUES ('many')) v(c)
		UNION ALL SELECT 'few/' || i, 'few', jsonb_build_object('t', i), i FROM generate_series(1, 999) i`); err != nil {
		t.Fatal(err)
	}
	byField := func(coll, f string) query.Query {
		return query.Query{Collection: coll, OrderBy: []query.Order{{Field: f}}, Limit: 1}
	}
	ask := func(q query.Query) {
		t.Helper()
		if _, err := st.Query(ctx, q, nil); err != nil {
			t.Fatal(err)
		}
	}
	names := func() string {
		t.Helper()
		var s string
		if err := st.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(c.relname || CASE WHEN i.indisvalid THEN '' ELSE ' broken' END, ',' ORDER BY c.relname), '')
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relnamespace = current_schema()::regnamespace AND c.relname LIKE '%\_ix_\_%'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	build := func(exempt func(query.Index) bool) {
		t.Helper()
		if err := st.BuildSingleIndexes(ctx, exempt, slog.Default()); err != nil {
			t.Fatal(err)
		}
	}
	ixt := query.Index{Group: "many", Fields: []query.Order{{Field: "t", Direction: "asc"}}}.Name()

	ask(byField("few", "t"))
	ask(byField("many", "t"))
	ask(byField("many", "t"))
	ask(query.Query{Collection: "many", Where: []query.Filter{{Field: "t", Op: "==", Value: 3}}})
	ask(query.Query{Collection: "many"})
	wantedIndexes(t, st, 1)
	build(nil)
	if got, want := names(), "docs_g1_"+ixt; got != want {
		t.Fatalf("indexes %q, want %q", got, want)
	}

	// A new generation gets it too.
	if err := st.CreateGeneration(ctx, 2); err != nil {
		t.Fatal(err)
	}
	build(nil)
	if got, want := names(), "docs_g1_"+ixt+",docs_g2_"+ixt; got != want {
		t.Fatalf("with a second generation: %q, want %q", got, want)
	}

	// What a stopped build left is built again.
	if _, err := st.Pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'docs_g2_`+ixt+`'::regclass`); err != nil {
		t.Fatal(err)
	}
	build(nil)
	if got := names(); strings.Contains(got, "broken") || !strings.Contains(got, "docs_g2_") {
		t.Fatalf("after a stopped build: %q", got)
	}

	// The index file leaves the field out, and later no longer does.
	conf, err := query.ParseIndexConfig(strings.NewReader(`{"indexes":[],"fieldOverrides":[{"collectionGroup":"many","fieldPath":"t","indexes":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	build(conf.Exempt)
	if got := names(); got != "" {
		t.Fatalf("left out: %q", got)
	}
	build(nil)
	if got := names(); got == "" {
		t.Fatal("not left out any more, and not built")
	}

	// Queries on any number of fields make so many and no more.
	for i := range singleMaxPerGroup + 5 {
		ix := query.Index{Group: "many", Fields: []query.Order{{Field: fmt.Sprintf("f%d", i), Direction: "asc"}}}
		if _, err := st.Singles.record(ctx, st, ix); err != nil {
			t.Fatal(err)
		}
	}
	wantedIndexes(t, st, singleMaxPerGroup)
}

// An index that nobody declared doesn't stop the projection when a document's path and
// value don't fit in it, whether the document or the index is there first.
func TestSingleFieldIndexTooLong(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	want := func(f string) string {
		t.Helper()
		if _, err := e.store.Pool.Exec(ctx, `INSERT INTO projection_single_indexes (coll_group, field, group_scope) VALUES ('p', $1, false)`, f); err != nil {
			t.Fatal(err)
		}
		if err := e.store.BuildSingleIndexes(ctx, nil, slog.Default()); err != nil {
			t.Fatal(err)
		}
		return "docs_g1_" + query.Index{Group: "p", Fields: []query.Order{{Field: f, Direction: "asc"}}}.Name()
	}
	there := func(name string) (ok bool) {
		t.Helper()
		if err := e.store.Pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	first := want("s")
	if !there(first) {
		t.Fatal("no index")
	}
	r := rand.New(rand.NewPCG(3, 4))
	long := make([]rune, 300) // four bytes each, and nothing to compress
	for i := range long {
		long[i] = rune(0x10000 + r.IntN(0xf0000))
	}
	path := "c/" + noise(990) + "/p/x"
	seq := write(t, e.log, event.DocumentCreated, path, commitlog.Any, map[string]any{"s": string(long), "u": string(long)})
	seq = max(seq, write(t, e.log, event.DocumentCreated, "p/y", commitlog.Any, map[string]any{"s": "a", "u": "a"}))
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatalf("the projection stopped: %v", err)
	}
	if there(first) {
		t.Error("the index is still there")
	}
	second := want("u")
	if err := e.store.BuildSingleIndexes(ctx, nil, slog.Default()); err != nil {
		t.Fatal(err)
	}
	if there(first) || there(second) {
		t.Error("an index that can't hold every document is there")
	}
}

// The Supervisor builds what a query of any process wants.
func TestSupervisorBuildsSingleFieldIndexes(t *testing.T) {
	e := setup(t)
	e.stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- (&Supervisor{JS: e.log.JS, Scope: scope, Store: e.store, Poll: 20 * time.Millisecond}).Run(ctx)
	}()
	seq := write(t, e.log, event.DocumentCreated, "p/a", commitlog.Any, map[string]any{"n": 1})
	if err := e.store.WaitFor(ctx, seq, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	reader := &Store{Pool: e.store.Pool, Singles: &SingleIndexes{MinDocs: 1}}
	if _, err := reader.Query(ctx, query.Query{Collection: "p", OrderBy: []query.Order{{Field: "n"}}}, nil); err != nil {
		t.Fatal(err)
	}
	name := "docs_g1_" + query.Index{Group: "p", Fields: []query.Order{{Field: "n", Direction: "asc"}}}.Name()
	there := false
	for range 200 {
		if err := e.store.Pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&there); err != nil {
			t.Fatal(err)
		}
		if there {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !there {
		t.Error("no index")
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
