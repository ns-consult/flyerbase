package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/query"
)

// Indexes with a table of their own: with an array field, for array-contains beside an
// order, and with a vector, for nearest queries (query.ArrayIndex, vectors.go).
// They are declared, built and dropped as the others are (indexes.go).

// arrayFillBatch is how many documents are locked and read at a time while an index is
// filled.
const arrayFillBatch = 1000

// storedIndex is how projection_indexes holds an index with a table. A version that
// doesn't know such an index finds one without a group in it, which it can't build, and
// not a wrong one that it could.
type storedIndex struct {
	Fields []query.Order
	Array  *query.Index
}

func encodeIndex(ix query.Index) ([]byte, error) {
	if !ix.HasTable() {
		return json.Marshal(ix)
	}
	return json.Marshal(storedIndex{Fields: []query.Order{{}}, Array: &ix})
}

func decodeIndex(b []byte) (query.Index, error) {
	var st storedIndex
	if err := json.Unmarshal(b, &st); err != nil {
		return query.Index{}, err
	}
	if st.Array != nil {
		return *st.Array, nil
	}
	var ix query.Index
	err := json.Unmarshal(b, &ix)
	return ix, err
}

// dropArrayIndex drops an index with an array, or what a build left of it.
func dropArrayIndex(ctx context.Context, conn *pgxpool.Conn, table string, ix query.Index) error {
	ddl, err := query.ArrayIndexDDL(table, ix, "vector")
	if err != nil {
		return err
	}
	return briefly(ctx, conn, ddl.Drop)
}

// briefly runs statements that lock a generation's table. Whoever comes after a waiting
// lock waits as well, so this gives up soon if a long read is in the way.
func briefly(ctx context.Context, conn *pgxpool.Conn, sql string) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'; `+sql)
		return err
	})
}

func buildArrayIndex(ctx context.Context, conn *pgxpool.Conn, table string, ix query.Index) error {
	vectorType := ""
	if ix.Vector != "" {
		var err error
		if vectorType, err = installVectors(ctx, conn); err != nil {
			return err
		}
	}
	ddl, err := query.ArrayIndexDDL(table, ix, vectorType)
	if err != nil {
		return err
	}
	if err := briefly(ctx, conn, ddl.Create); err != nil {
		return err
	}
	if err := fillArrayIndex(ctx, conn, table, ix, ddl.Fill); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, ddl.Index); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, `ANALYZE `+query.ArrayTable(table, ix))
	return err
}

// fillArrayIndex adds the documents that were there before the trigger. It holds a lock
// on each while it reads it, so that no write comes between the reading and the row. It
// never waits for a write that holds one: the two could wait for each other. Such a
// document has its turn again a moment later.
func fillArrayIndex(ctx context.Context, conn *pgxpool.Conn, table string, ix query.Index, fill string) (err error) {
	// pg_temp comes first in the search path, whatever the schema is.
	if _, err := conn.Exec(ctx, `DROP TABLE IF EXISTS pg_temp.fb_array_fill;
		CREATE TEMP TABLE fb_array_fill AS
			SELECT row_number() OVER () AS n, path FROM `+table+` WHERE `+query.GroupColumn+` = '`+ix.Group+`' AND NOT deleted;
		CREATE INDEX ON pg_temp.fb_array_fill (n)`); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, derr := conn.Exec(cctx, `DROP TABLE IF EXISTS pg_temp.fb_array_fill`)
		if err == nil {
			err = derr
		}
	}()
	for from := 1; ; from += arrayFillBatch {
		paths, err := texts(ctx, conn, `SELECT path FROM pg_temp.fb_array_fill WHERE n >= $1 AND n < $2`, from, from+arrayFillBatch)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			return nil
		}
		for len(paths) > 0 {
			var left []string
			err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
				got, err := texts(ctx, tx, `SELECT path FROM `+table+` WHERE path = ANY($1) FOR SHARE SKIP LOCKED`, paths)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, fill, got); err != nil {
					return err
				}
				if len(got) < len(paths) { // the rest is being written, or is gone
					left, err = texts(ctx, tx, `SELECT path FROM `+table+` WHERE path = ANY($1) AND path <> ALL($2)`, paths, got)
				}
				return err
			})
			if err != nil {
				return err
			}
			if paths = left; len(paths) > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}
}

func texts(ctx context.Context, db querier, sql string, args ...any) ([]string, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// dropArrayTables drops the indexes with an array of a generation that is dropped.
func dropArrayTables(ctx context.Context, tx pgx.Tx, table string) error {
	_, err := tx.Exec(ctx, fmt.Sprintf(`DO $$ DECLARE t text; BEGIN
		FOR t IN SELECT relname FROM pg_class WHERE relnamespace = current_schema()::regnamespace AND relkind = 'r'
			AND starts_with(relname, '%s_ixa_') LOOP
			EXECUTE format('DROP FUNCTION IF EXISTS %%I CASCADE', regexp_replace(t, '_t$', '_f'));
			EXECUTE format('DROP TABLE %%I', t);
		END LOOP; END $$`, table))
	return err
}

// arrayRead compiles q for a declared index with an array, if one serves it and the live
// generation has it. Without one it returns false, and q is read as any other.
func (s *Store) arrayRead(ctx context.Context, tx pgx.Tx, q query.Query, extra query.Pred) (query.Compiled, bool, error) {
	have := s.arrays.Load()
	if have == nil {
		return query.Compiled{}, false, nil
	}
	ix, ok := query.ServingArray(q, *have)
	if !ok {
		return query.Compiled{}, false, nil
	}
	gen, ok, err := indexedGeneration(ctx, tx, ix)
	if err != nil || !ok {
		return query.Compiled{}, false, err
	}
	c, err := query.CompileArray(q, Table(gen), ix, extra)
	if err != nil {
		return query.Compiled{}, false, err
	}
	// For this transaction only: see CompileArray.
	_, err = tx.Exec(ctx, `SET LOCAL enable_sort = off; SET LOCAL enable_bitmapscan = off; SET LOCAL enable_seqscan = off`)
	return c, err == nil, err
}

// indexedGeneration returns the live generation if it has ix, which has a table, ready.
func indexedGeneration(ctx context.Context, tx pgx.Tx, ix query.Index) (gen int, ok bool, err error) {
	err = tx.QueryRow(ctx, `SELECT g.gen FROM projection_generations g
		JOIN pg_class c ON c.relnamespace = current_schema()::regnamespace AND c.relname = 'docs_g' || g.gen || '_' || $1
		JOIN pg_index i ON i.indexrelid = c.oid AND i.indisvalid
		WHERE g.live`, ix.Name()).Scan(&gen)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return gen, err == nil, err
}
