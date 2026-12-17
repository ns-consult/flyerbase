package projection

import (
	"context"
	"fmt"
	"strings"
	"testing"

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
	c, err := query.Compile(q, Table(1), nil)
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
	rows, err := conn.Query(ctx, "EXPLAIN "+c.SQL, c.Args...)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan = append(plan, line)
	}
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, Table(1)+"_"+ix.Name()) || strings.Contains(text, "Sort") {
		t.Fatalf("plan does not read the composite index in order:\n%s", text)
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
