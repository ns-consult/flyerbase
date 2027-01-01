package projection

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func layoutState(t *testing.T, st *Store) (valid, broken int) {
	t.Helper()
	if err := st.Pool.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE i.indisvalid), count(*) FILTER (WHERE NOT i.indisvalid)
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = to_regclass('docs_g1') AND c.relname = ANY($1)`, layoutIndexes("docs_g1")).Scan(&valid, &broken); err != nil {
		t.Fatal(err)
	}
	return valid, broken
}

// After an upgrade a generation can lack an index that every new one has. Its build
// waits for whoever holds an older snapshot, and the documents can't wait for that. A
// build that is cut off is done again.
func TestWritesGoOnWhileTheLayoutIsBuilt(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := t.Context()
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	all := len(layoutIndexes("docs_g1"))
	if valid, broken := layoutState(t, st); valid != all || broken != 0 {
		t.Fatalf("a new generation has %d and %d", valid, broken)
	}
	if _, err := pool.Exec(ctx, `DROP INDEX docs_g1_data, docs_g1_places`); err != nil {
		t.Fatal(err)
	}
	old, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(context.Background()) }()
	if _, err := old.Exec(ctx, `SELECT count(*) FROM docs_g1, projection_generations`); err != nil {
		t.Fatal(err)
	}
	// Nor does a service that starts wait for such a reader.
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := st.Migrate(short); err != nil {
		t.Fatalf("migrate beside a long reader: %v", err)
	}
	start := func() (stop func()) {
		sctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- (&Supervisor{JS: js, Scope: scope, Store: st, Poll: 50 * time.Millisecond}).Run(sctx) }()
		return func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the supervisor goes on after its end")
			}
		}
	}
	stop := start()
	waitApplied(t, st, 1, write(t, l, event.DocumentCreated, "posts/p1", 0, map[string]any{"title": "a"}))
	// Cut the build off once it has left something behind.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, broken := layoutState(t, st); broken > 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no build has started")
		}
	}
	stop()
	if _, broken := layoutState(t, st); broken == 0 {
		t.Fatal("the build was not cut off")
	}

	stop = start()
	defer func() { stop() }()
	waitApplied(t, st, 1, write(t, l, event.DocumentCreated, "posts/p2", 0, map[string]any{"title": "b"}))
	if err := old.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		valid, broken := layoutState(t, st)
		if valid == all && broken == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d of %d indexes are there, and %d are broken", valid, all, broken)
		}
	}
}

// Somebody else's build that is still under way is left alone. When it then ends without
// an index, the layout isn't done.
func TestTheLayoutIsBuiltWhenSomebodyElsesBuildFails(t *testing.T) {
	pool := testenv.Postgres(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	st := &Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DROP INDEX docs_g1_group`); err != nil {
		t.Fatal(err)
	}
	old, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback(context.Background()) }()
	if _, err := old.Exec(ctx, `SELECT count(*) FROM docs_g1`); err != nil {
		t.Fatal(err)
	}

	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	pid := other.Conn().PgConn().PID()
	built := make(chan error, 1)
	go func() {
		_, err := other.Exec(ctx, `CREATE INDEX CONCURRENTLY docs_g1_group ON docs_g1 `+groupIndexCols)
		built <- err
	}()
	until := func(what, sql string, args ...any) {
		t.Helper()
		for {
			var ok bool
			if err := pool.QueryRow(ctx, sql, args...).Scan(&ok); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if ok {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	until("the other build waits", `SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_stat_progress_create_index p ON p.index_relid = i.indexrelid
		WHERE p.pid = $1 AND NOT i.indisvalid)`, int32(pid))

	done := make(chan error, 1)
	go func() { done <- st.EnsureLayout(ctx, 1) }()
	until("ours waits for it", `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, int32(pid))
	if _, err := pool.Exec(ctx, `SELECT pg_cancel_backend($1)`, int32(pid)); err != nil {
		t.Fatal(err)
	}
	if err := <-built; err == nil {
		t.Fatal("the other build wasn't cut off")
	}
	if err := old.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if valid, broken := layoutState(t, st); valid != len(layoutIndexes("docs_g1")) || broken != 0 {
		t.Fatalf("%d indexes are there, and %d are broken", valid, broken)
	}
}
