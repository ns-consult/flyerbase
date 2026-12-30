package projection

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestCompositeIndexIsUsed checks that a declared index lets Postgres read
// an equality-plus-order query in index order, without a sort.
func TestCompositeIndexIsUsed(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT 'cities/c' || i, 'cities',
		       jsonb_build_object('state', 'S' || (i % 50), 'pop', i, 'name', 'n' || i), i
		FROM generate_series(1, 5000) i;
		ANALYZE docs_g1;`); err != nil {
		t.Fatal(err)
	}
	ix := query.Index{Group: "cities", Fields: []query.Order{{Field: "state", Direction: "asc"}, {Field: "pop", Direction: "desc"}}}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatalf("not idempotent: %v", err)
	}

	q := query.Query{Collection: "cities", Limit: 10,
		Where:   []query.Filter{{Field: "state", Op: "==", Value: "S7"}},
		OrderBy: []query.Order{{Field: "pop", Direction: "desc"}}}
	var def string
	if err := st.Pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE indexname = $1`, Table(1)+"_"+ix.Name()).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "collection_group = 'cities'") {
		t.Fatalf("index is not partial on its collection group: %s", def)
	}
	for _, table := range []string{Table(1), "documents"} {
		text := explain(t, st, q, table)
		if !strings.Contains(text, Table(1)+"_"+ix.Name()) || strings.Contains(text, "Sort") {
			t.Fatalf("plan on %s does not read the composite index in order:\n%s", table, text)
		}
	}

	// And the results are right.
	r, err := st.Query(ctx, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Docs) != 10 || r.Docs[0].Path != "cities/c4957" || fmt.Sprint(r.Docs[9].Data["pop"]) != "4507" {
		t.Fatalf("%v .. %v", r.Docs[0], r.Docs[9])
	}
}

func explain(t *testing.T, st *Store, q query.Query, table string) string {
	t.Helper()
	ctx := context.Background()
	c, err := query.Compile(q, table, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := st.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.Exec(ctx, `RESET enable_seqscan`) }()
	rows, err := conn.Query(ctx, "EXPLAIN "+c.SQL, c.Args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan = append(plan, line)
	}
	return strings.Join(plan, "\n")
}

// TestGroupColumnMigration upgrades a generation made before composite
// indexes were partial: Migrate adds the group column and repoints the view,
// and EnsureIndexes replaces the old index that covered every collection.
func TestGroupColumnMigration(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Turn generation 1 back into the old shape.
	if _, err := st.Pool.Exec(ctx, `
		DROP VIEW documents;
		ALTER TABLE docs_g1 DROP COLUMN collection_group;
		CREATE VIEW documents AS SELECT * FROM docs_g1;
		INSERT INTO docs_g1 (path, collection, data, seq) VALUES
		  ('cities/sf', 'cities', '{"state":"CA","pop":1}', 1),
		  ('a/b/cities/x', 'a/b/cities', '{"state":"CA","pop":2}', 2),
		  ('towns/t', 'towns', '{"state":"CA","pop":3}', 3);
		CREATE INDEX docs_g1_ix_0123456789ab ON docs_g1 (collection, (data #> '{state}')) WHERE NOT deleted;
		CREATE INDEX docs_g1_ixp_0123456789ab ON docs_g1 (collection, (data #> '{state}')) WHERE NOT deleted;`); err != nil {
		t.Fatal(err)
	}
	for range 2 { // idempotent
		if err := st.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var groups []string
	rows, err := st.Pool.Query(ctx, `SELECT collection_group FROM documents ORDER BY path`)
	if err != nil {
		t.Fatal(err)
	}
	groups, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || strings.Join(groups, ",") != "cities,cities,towns" {
		t.Fatalf("groups %v, %v", groups, err)
	}

	ix := query.Index{Group: "cities", Fields: []query.Order{{Field: "state", Direction: "asc"}, {Field: "pop", Direction: "asc"}}}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatal(err)
	}
	rows, err = st.Pool.Query(ctx, `SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'docs_g1' AND indexname LIKE 'docs_g1_ix%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || strings.Join(names, ",") != Table(1)+"_"+ix.Name() {
		t.Fatalf("indexes %v, %v", names, err)
	}

	r, err := st.Query(ctx, query.Query{Collection: "cities", Where: []query.Filter{{Field: "state", Op: "==", Value: "CA"}},
		OrderBy: []query.Order{{Field: "pop"}}}, nil)
	if err != nil || len(r.Docs) != 1 || r.Docs[0].Path != "cities/sf" {
		t.Fatalf("%+v %v", r.Docs, err)
	}
}

// TestCollectionGroupQueries reads a group across nesting levels, with the
// automatic group index and with a declared COLLECTION_GROUP index.
func TestCollectionGroupQueries(t *testing.T) {
	ctx := context.Background()
	st := &Store{Pool: testenv.Postgres(t)}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO docs_g1 (path, collection, data, seq)
		SELECT p || '/comments/c' || i, p || '/comments', jsonb_build_object('n', i, 'kind', 'k' || (i % 3)), i
		FROM generate_series(1, 3000) i, (VALUES ('posts/a'), ('posts/b/threads/t'), ('users/u')) v(p);
		INSERT INTO docs_g1 (path, collection, data, seq) VALUES
		  ('comments/top', 'comments', '{"n": 0, "kind": "k0"}', 9000),
		  ('posts/a/notes/x', 'posts/a/notes', '{"n": 1, "kind": "k1"}', 9001);
		ANALYZE docs_g1;`); err != nil {
		t.Fatal(err)
	}
	ix := query.Index{Group: "comments", GroupScope: true, Fields: []query.Order{{Field: "kind", Direction: "asc"}, {Field: "n", Direction: "desc"}}}
	if err := st.EnsureIndexes(ctx, 1, []query.Index{ix}, true); err != nil {
		t.Fatal(err)
	}
	q := query.Query{CollectionGroup: "comments", Limit: 4,
		Where:   []query.Filter{{Field: "kind", Op: "==", Value: "k0"}},
		OrderBy: []query.Order{{Field: "n", Direction: "desc"}}}
	if text := explain(t, st, q, "documents"); !strings.Contains(text, Table(1)+"_"+ix.Name()) || strings.Contains(text, "Sort") {
		t.Fatalf("plan does not read the group index in order:\n%s", text)
	}
	r, err := st.Query(ctx, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Ties on n break by path, descending with the last order.
	want := "users/u/comments/c3000,posts/b/threads/t/comments/c3000,posts/a/comments/c3000,users/u/comments/c2997"
	if got := strings.Join(paths(r), ","); got != want {
		t.Fatalf("got %s", got)
	}
	// Path order needs only the automatic group index, and pages across
	// nesting levels.
	page := query.Query{CollectionGroup: "comments", Limit: 2, Where: []query.Filter{{Field: "n", Op: "==", Value: 0}}}
	r, err = st.Query(ctx, page, nil)
	if err != nil || strings.Join(paths(r), ",") != "comments/top" {
		t.Fatalf("%v %v", paths(r), err)
	}
	all := query.Query{CollectionGroup: "comments", Limit: 1000}
	if text := explain(t, st, all, "documents"); !strings.Contains(text, Table(1)+"_group") {
		t.Fatalf("plan does not use the group index:\n%s", text)
	}
	n := 0
	for all.StartAfter = ""; ; {
		r, err := st.Query(ctx, all, nil)
		if err != nil {
			t.Fatal(err)
		}
		n += len(r.Docs)
		if r.Next == "" {
			break
		}
		all.StartAfter = r.Next
	}
	if n != 9001 {
		t.Fatalf("read %d documents of the group", n)
	}
}
