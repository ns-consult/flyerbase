// Package projection keeps a queryable copy of each database in Postgres,
// built from the commit log by a materializer. The log is the source of
// truth: a projection can be dropped and rebuilt at any time.
//
// Each rebuild writes a new generation table (docs_g1, docs_g2, ...). The
// view `documents` points at the live generation, so switching generations
// is one transaction and readers never see a half-built projection.
package projection

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Doc is one document as the projection holds it.
type Doc struct {
	Path    string
	Data    map[string]any
	Seq     uint64
	Deleted bool
	// CreateTime and UpdateTime are the times of the events that created
	// and last changed the document (issue #316). CreateTime is nil when
	// the projection started after the document was created.
	CreateTime, UpdateTime *time.Time
	// Types names the Firestore types of values in Data that are not
	// plain JSON (ADR-0016); nil when there are none.
	Types map[string]string
	// Distance is a nearest query's, for each of its results.
	Distance *float64
}

// Store reads and writes projection tables in one Postgres schema.
type Store struct {
	Pool *pgxpool.Pool
	// Sharded says that the database has more than one shard: Query and
	// Aggregate then also tell where each shard was.
	Sharded bool
	// Singles, if set, has the single-field indexes built that queries want.
	Singles *SingleIndexes
	// arrays are the declared indexes with an array field.
	arrays atomic.Pointer[[]query.Index]
}

// With is the same store for a database that is sharded, or isn't.
func (s *Store) With(sharded bool) *Store {
	out := &Store{Pool: s.Pool, Sharded: sharded, Singles: s.Singles}
	out.arrays.Store(s.arrays.Load())
	return out
}

// ErrNotCaughtUp is returned by WaitFor when the projection does not reach
// the requested sequence in time.
var ErrNotCaughtUp = errors.New("projection has not caught up")

// Table returns the table name for a generation.
func Table(gen int) string { return fmt.Sprintf("docs_g%d", gen) }

// Migrate creates the bookkeeping tables and generation 1 if they are missing.
//
// Every service that uses the projection calls it when it starts, so on a new
// or re-created database several do at once. One goes at a time: Postgres does
// not make CREATE ... IF NOT EXISTS or CREATE OR REPLACE safe against another
// session doing the same.
func (s *Store) Migrate(ctx context.Context) error {
	// A connection of its own, as migrate needs the pool's. Closing it
	// releases the lock.
	conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = conn.Close(cctx)
		cancel()
	}()
	// Asked for again and again rather than waited for in Postgres: a
	// waiting statement holds a snapshot, which an index being built
	// concurrently would in turn wait for.
	for {
		var locked bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended(current_schema() || ':projection.migrate', 0))`).Scan(&locked); err != nil {
			return fmt.Errorf("migrate lock: %w", err)
		}
		if locked {
			return s.migrate(ctx)
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *Store) migrate(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS projection_generations (
			gen        int PRIMARY KEY,
			durable    text NOT NULL,
			applied    bigint NOT NULL DEFAULT 0,
			live       boolean NOT NULL DEFAULT false,
			created_at timestamptz NOT NULL DEFAULT now()
		);`)
	if err != nil {
		return err
	}
	// as_of is the newest of these columns: whoever adds one names it here.
	if _, err := s.Pool.Exec(ctx, unlessColumn("projection_generations", "as_of", `ALTER TABLE projection_generations
			ADD COLUMN IF NOT EXISTS state      text NOT NULL DEFAULT 'active',
			ADD COLUMN IF NOT EXISTS start_seq  bigint NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS start_time timestamptz,
			ADD COLUMN IF NOT EXISTS as_of      timestamptz`)+`;
		CREATE TABLE IF NOT EXISTS projection_shard_applied (
			gen     int NOT NULL,
			shard   int NOT NULL,
			applied bigint NOT NULL DEFAULT 0,
			PRIMARY KEY (gen, shard)
		);`+singleTable+indexTables); err != nil {
		return err
	}
	if _, err := s.Pool.Exec(ctx, query.SQLFunctions); err != nil {
		return fmt.Errorf("query functions: %w", err)
	}
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM projection_generations`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if err := s.CreateGeneration(ctx, 1); err != nil {
			return err
		}
		return s.Switch(ctx, 1)
	}
	if err := s.migrateGroupColumn(ctx); err != nil {
		return err
	}
	if err := s.migrateTimeColumns(ctx); err != nil {
		return err
	}
	return s.migrateTypesColumn(ctx)
}

// migrateTypesColumn adds the types column (ADR-0016) to generations made
// before it, then repoints the documents view. Nullable, so adding it does
// not rewrite the table.
func (s *Store) migrateTypesColumn(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, `
		SELECT g.gen, g.live FROM projection_generations g
		WHERE g.state <> 'dropping' AND to_regclass('docs_g' || g.gen) IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM information_schema.columns c
		    WHERE c.table_schema = current_schema() AND c.table_name = 'docs_g' || g.gen AND c.column_name = 'types')`)
	if err != nil {
		return err
	}
	type genLive struct {
		gen  int
		live bool
	}
	old, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (genLive, error) {
		var g genLive
		return g, r.Scan(&g.gen, &g.live)
	})
	if err != nil {
		return err
	}
	for _, g := range old {
		if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS types jsonb`, Table(g.gen))); err != nil {
			return fmt.Errorf("generation %d: %w", g.gen, err)
		}
		if g.live {
			if err := s.Switch(ctx, g.gen); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateTimeColumns adds the create and update time columns to
// generations made before them, then repoints the documents view. The
// columns are nullable, so adding them does not rewrite the table; rows
// get times as they are next written.
func (s *Store) migrateTimeColumns(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, `
		SELECT g.gen, g.live FROM projection_generations g
		WHERE g.state <> 'dropping' AND to_regclass('docs_g' || g.gen) IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM information_schema.columns c
		    WHERE c.table_schema = current_schema() AND c.table_name = 'docs_g' || g.gen AND c.column_name = 'update_time')`)
	if err != nil {
		return err
	}
	type genLive struct {
		gen  int
		live bool
	}
	old, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (genLive, error) {
		var g genLive
		return g, r.Scan(&g.gen, &g.live)
	})
	if err != nil {
		return err
	}
	for _, g := range old {
		if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS create_time timestamptz, ADD COLUMN IF NOT EXISTS update_time timestamptz`, Table(g.gen))); err != nil {
			return fmt.Errorf("generation %d: %w", g.gen, err)
		}
		if g.live {
			if err := s.Switch(ctx, g.gen); err != nil {
				return err
			}
		}
	}
	return nil
}

// migrateGroupColumn adds the collection group column to generations made
// before it existed, then repoints the documents view so it has the column.
// Adding a stored column rewrites the table under an exclusive lock, once.
func (s *Store) migrateGroupColumn(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, `
		SELECT g.gen, g.live FROM projection_generations g
		WHERE g.state <> 'dropping' AND to_regclass('docs_g' || g.gen) IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM information_schema.columns c
		    WHERE c.table_schema = current_schema() AND c.table_name = 'docs_g' || g.gen AND c.column_name = $1)`,
		query.GroupColumn)
	if err != nil {
		return err
	}
	type genLive struct {
		gen  int
		live bool
	}
	old, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (genLive, error) {
		var g genLive
		return g, r.Scan(&g.gen, &g.live)
	})
	if err != nil {
		return err
	}
	for _, g := range old {
		t := Table(g.gen)
		if _, err := s.Pool.Exec(ctx, addGroupColumn(t)+fmt.Sprintf(`; CREATE INDEX IF NOT EXISTS %s_group ON %s %s`, t, t, groupIndexCols)); err != nil {
			return fmt.Errorf("generation %d: %w", g.gen, err)
		}
		if g.live {
			if err := s.Switch(ctx, g.gen); err != nil {
				return err
			}
		}
	}
	return nil
}

// groupIndexCols serve the queries of one collection by its group, in the
// order of the paths. placeIndexes are for the others.
const groupIndexCols = `(` + query.GroupColumn + `, (path COLLATE "C")) WHERE NOT deleted`

// placeIndexes are for the queries over more than one collection that need no
// composite index: a collection group, and all collections (a recursive
// delete), in the order of their paths.
func placeIndexes(table, conc string) []string {
	return []string{
		fmt.Sprintf(`CREATE INDEX %sIF NOT EXISTS %s_places ON %s ((%s)) WHERE NOT deleted`, conc, table, table, query.PathPrefixSQL),
		fmt.Sprintf(`CREATE INDEX %sIF NOT EXISTS %s_group_places ON %s (%s, (%s)) WHERE NOT deleted`, conc, table, table, query.GroupColumn, query.PathPrefixSQL),
	}
}

// unlessColumn is alter for a table that lacks column. ADD COLUMN IF NOT EXISTS locks
// the table before it looks, so with a long reader about, such as a dump, it would hold up
// everybody behind it for nothing, at every start.
func unlessColumn(table, column, alter string) string {
	return fmt.Sprintf(`DO $do$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = to_regclass('%s') AND attname = '%s' AND NOT attisdropped) THEN
			%s;
		END IF;
	END $do$`, table, column, alter)
}

func addGroupColumn(table string) string {
	return fmt.Sprintf(`ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s`, table, query.GroupColumnDDL)
}

// CreateGeneration creates an empty generation table.
func (s *Store) CreateGeneration(ctx context.Context, gen int) error {
	_, err := s.createGeneration(ctx, gen, StateActive, 0, nil)
	return err
}

// createGeneration creates gen's table, then its row with its state and
// start: the row is what the Supervisor starts a materializer for, so it
// must never be seen without its start (a scratch replay would read the
// whole log). It says whether the row is a new one.
func (s *Store) createGeneration(ctx context.Context, gen int, state string, startSeq uint64, startTime *time.Time) (bool, error) {
	t := Table(gen)
	if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %[1]s (
			path       text PRIMARY KEY,
			collection text NOT NULL,
			data       jsonb,
			seq        bigint NOT NULL,
			deleted    boolean NOT NULL DEFAULT false,
			updated_at timestamptz NOT NULL DEFAULT now(),
			create_time timestamptz,
			update_time timestamptz,
			types      jsonb,
			%[2]s
		);
		CREATE INDEX IF NOT EXISTS %[1]s_collection ON %[1]s (collection) WHERE NOT deleted;
		CREATE INDEX IF NOT EXISTS %[1]s_group ON %[1]s %[3]s;
		CREATE INDEX IF NOT EXISTS %[1]s_data ON %[1]s USING gin (data jsonb_path_ops) WHERE NOT deleted;
		%[4]s;`, t, query.GroupColumnDDL, groupIndexCols, strings.Join(placeIndexes(t, ""), ";\n"))); err != nil {
		return false, err
	}
	tag, err := s.Pool.Exec(ctx, `INSERT INTO projection_generations (gen, durable, state, start_seq, start_time) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		gen, Durable(gen), state, int64(startSeq), startTime)
	return err == nil && tag.RowsAffected() > 0, err
}

// EnsureIndexes creates the automatic GIN index and the declared composite
// indexes on a generation. On the live generation pass concurrently, so
// writes from the materializer are not blocked while an index builds.
// Declared indexes are only ever added here, except that composite indexes in
// an older layout (query.LegacyIndexPrefixes) are dropped once their
// replacements exist, since every write maintains them. The Supervisor keeps
// to what DeclareIndexes says instead (indexes.go).
func (s *Store) EnsureIndexes(ctx context.Context, gen int, ixs []query.Index, concurrently bool) error {
	t := Table(gen)
	stmts, err := s.layout(ctx, t, concurrently)
	if err != nil {
		return err
	}
	conc := ""
	if concurrently {
		conc = "CONCURRENTLY "
	}
	for _, ix := range ixs {
		ddl, err := query.IndexDDL(t, ix, concurrently)
		if err != nil {
			return err
		}
		stmts = append(stmts, ddl)
	}
	rows, err := s.Pool.Query(ctx, `SELECT indexname FROM pg_indexes
		WHERE schemaname = current_schema() AND tablename = $1
		AND EXISTS (SELECT 1 FROM unnest($2::text[]) p WHERE starts_with(indexname, $1 || '_' || p))`, t, query.LegacyIndexPrefixes)
	if err != nil {
		return err
	}
	legacy, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range legacy {
		stmts = append(stmts, fmt.Sprintf(`DROP INDEX %sIF EXISTS %s`, conc, name))
	}
	for _, ix := range ixs {
		if name := ix.LegacyName(); name != "" {
			stmts = append(stmts, fmt.Sprintf(`DROP INDEX %sIF EXISTS %s_%s`, conc, t, name))
		}
	}
	return s.execAll(ctx, stmts)
}

// EnsureLayout is EnsureIndexes without the composite indexes.
func (s *Store) EnsureLayout(ctx context.Context, gen int) error {
	t := Table(gen)
	stmts, err := s.layout(ctx, t, true)
	if err != nil {
		return err
	}
	// A build that was interrupted leaves an index that no query uses and every write
	// pays for, and IF NOT EXISTS takes it for the real one. One that is under way can
	// still end like that, also after its service is gone, so the end is looked at again.
	for {
		_, left, err := s.unfinishedLayout(ctx, t)
		if err != nil {
			return err
		}
		drop := make([]string, len(left))
		for i, name := range left {
			drop[i] = "DROP INDEX CONCURRENTLY IF EXISTS " + name
		}
		if err := s.execAll(ctx, append(drop, stmts...)); err != nil {
			return err
		}
		if n, _, err := s.unfinishedLayout(ctx, t); err != nil || n == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// unfinishedLayout counts the layout's indexes on t that no query can use yet, and names
// those that nobody is building.
func (s *Store) unfinishedLayout(ctx context.Context, t string) (n int, left []string, err error) {
	err = s.Pool.QueryRow(ctx, `
		SELECT count(*), coalesce(array_agg(c.oid::regclass::text) FILTER (WHERE
			NOT EXISTS (SELECT 1 FROM pg_stat_progress_create_index p WHERE p.index_relid = c.oid)), '{}')
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = to_regclass($1) AND NOT i.indisvalid AND c.relname = ANY($2)`,
		t, layoutIndexes(t)).Scan(&n, &left)
	return n, left, err
}

// layoutIndexes names the indexes that layout makes.
func layoutIndexes(t string) []string {
	return []string{t + "_data", t + "_group", t + "_places", t + "_group_places"}
}

// layout adds the group column to a generation that lacks it, and returns what makes the
// indexes that every generation has.
func (s *Store) layout(ctx context.Context, t string, concurrently bool) ([]string, error) {
	conc := ""
	if concurrently {
		conc = "CONCURRENTLY "
	}
	if _, err := s.Pool.Exec(ctx, unlessColumn(t, query.GroupColumn, addGroupColumn(t))); err != nil {
		return nil, fmt.Errorf("%s: %w", t, err)
	}
	return append([]string{
		fmt.Sprintf(`CREATE INDEX %sIF NOT EXISTS %s_data ON %s USING gin (data jsonb_path_ops) WHERE NOT deleted`, conc, t, t),
		fmt.Sprintf(`CREATE INDEX %sIF NOT EXISTS %s_group ON %s %s`, conc, t, t, groupIndexCols),
	}, placeIndexes(t, conc)...), nil
}

func (s *Store) execAll(ctx context.Context, stmts []string) error {
	for _, st := range stmts {
		if _, err := s.Pool.Exec(ctx, st); err != nil {
			return fmt.Errorf("%s: %w", st, err)
		}
	}
	return nil
}

// Durable is the JetStream consumer name that feeds a generation.
func Durable(gen int) string { return fmt.Sprintf("projection-g%d", gen) }

// Switch makes gen the live generation by repointing the documents view.
func (s *Store) Switch(ctx context.Context, gen int) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`CREATE OR REPLACE VIEW documents AS SELECT * FROM %s`, Table(gen))); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE projection_generations SET live = (gen = $1)`, gen)
		return err
	})
}

// Live returns the live generation.
func (s *Store) Live(ctx context.Context) (int, error) {
	var g int
	err := s.Pool.QueryRow(ctx, `SELECT gen FROM projection_generations WHERE live`).Scan(&g)
	return g, err
}

// Applied returns the highest log sequence applied to a generation.
func (s *Store) Applied(ctx context.Context, gen int) (uint64, error) {
	var a int64
	err := s.Pool.QueryRow(ctx, `SELECT applied FROM projection_generations WHERE gen = $1`, gen).Scan(&a)
	return uint64(a), err
}

// LiveApplied returns the highest log sequence applied to the live generation.
func (s *Store) LiveApplied(ctx context.Context) (uint64, error) {
	var a int64
	err := s.Pool.QueryRow(ctx, `SELECT applied FROM projection_generations WHERE live`).Scan(&a)
	return uint64(a), err
}

// ShardApplied returns the highest sequence of shard k's stream applied to
// generation gen, for a sharded database (ADR-0013). Unsharded databases
// record their sequence in Applied.
func (s *Store) ShardApplied(ctx context.Context, gen, k int) (uint64, error) {
	var a int64
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(max(applied), 0) FROM projection_shard_applied WHERE gen = $1 AND shard = $2`, gen, k).Scan(&a)
	return uint64(a), err
}

// WaitForShard is WaitFor for shard k of a sharded database: it waits until
// the live generation has applied seq of that shard's stream.
func (s *Store) WaitForShard(ctx context.Context, k int, seq uint64, timeout time.Duration) error {
	return s.waitUntil(ctx, seq, timeout, func() (int64, error) {
		var a int64
		err := s.Pool.QueryRow(ctx, `
			SELECT coalesce(max(a.applied), 0) FROM projection_shard_applied a
			JOIN projection_generations g ON g.gen = a.gen AND g.live
			WHERE a.shard = $1`, k).Scan(&a)
		return a, err
	})
}

// Get reads a live document. Deleted documents are reported as not found.
func (s *Store) Get(ctx context.Context, docPath string) (Doc, bool, error) {
	var d Doc
	var raw []byte
	var seq int64
	err := s.Pool.QueryRow(ctx, `SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = $1`, docPath).
		Scan(&d.Path, &raw, &seq, &d.Deleted, &d.CreateTime, &d.UpdateTime, &d.Types)
	if errors.Is(err, pgx.ErrNoRows) {
		return Doc{}, false, nil
	}
	if err != nil {
		return Doc{}, false, err
	}
	d.Seq = uint64(seq)
	if d.Deleted {
		return d, false, nil
	}
	if d.Data, err = fields(raw); err != nil {
		return Doc{}, false, err
	}
	return d, true, nil
}

// fields reads a live row's data. Rows written before empty documents were
// stored as {} hold null for them.
func fields(raw []byte) (map[string]any, error) {
	data := map[string]any{}
	if len(raw) == 0 {
		return data, nil
	}
	if err := event.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if data == nil {
		data = map[string]any{}
	}
	return data, nil
}

// collectionIDsSQL finds the first document below $1 in the order of the
// automatic index, then the first behind that one's collection, and so on, until
// it finds one that isn't below $1. Its cost is that of the collections there are,
// not of the documents in them or beside them. The cut keys let the index find the
// place, and the whole keys decide. In a key, U+0001 stands for a slash, and
// nothing sorts between it and U+0002, so a collection's path with U+0002 behind it
// is behind all that the collection has.
var collectionIDsSQL = func() string {
	id := `split_part(substr(path, length($1) + 1), '/', 1)`
	first := func(from string) string {
		return fmt.Sprintf(`SELECT path FROM documents WHERE NOT deleted AND %[1]s >= left(%[3]s, 256) AND %[2]s >= %[3]s
			ORDER BY %[1]s, %[2]s LIMIT 1`, query.PathPrefixSQL, `fb_path(path) COLLATE "C"`, from)
	}
	// No bound at the end inside: the database would think that a sort is cheaper
	// than the index.
	return `WITH RECURSIVE found(path) AS (
		(` + first(`fb_path($1)`) + `)
		UNION ALL
		SELECT n.path FROM (SELECT fb_path($1 || ` + id + `) || chr(2) AS behind FROM found WHERE starts_with(path, $1)) f,
			LATERAL (` + first(`f.behind`) + `) n
	) SELECT id FROM (SELECT ` + id + ` AS id FROM found WHERE starts_with(path, $1)) c ORDER BY id COLLATE "C"`
}()

// LivePaths lists every live document path, in byte order. Documents under
// a missing parent are included: whoever walks collections from the root
// would miss them.
func (s *Store) LivePaths(ctx context.Context) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `SELECT path FROM documents WHERE NOT deleted ORDER BY path COLLATE "C"`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CollectionIDs lists, in order, the ids of the collections directly
// under parent (a document path, or "" for the top level) that hold a
// live document.
func (s *Store) CollectionIDs(ctx context.Context, parent string) ([]string, error) {
	prefix := ""
	if parent != "" {
		prefix = parent + "/"
	}
	rows, err := s.Pool.Query(ctx, collectionIDsSQL, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Missing lists, in byte order, the ids directly in a collection that have
// no live document but a live one somewhere below them, as Firestore's
// console shows them in italics. It returns at most limit ids that come
// behind after, and whether there are more.
func (s *Store) Missing(ctx context.Context, collection, after string, limit int) (ids []string, more bool, err error) {
	rows, err := s.Pool.Query(ctx, `SELECT id FROM (
			SELECT DISTINCT split_part(substr(path, length($1) + 1), '/', 1) COLLATE "C" AS id
			FROM documents
			WHERE starts_with(path, $1) AND NOT deleted AND strpos(substr(path, length($1) + 1), '/') > 0) below
		WHERE id > $2 COLLATE "C"
			AND NOT EXISTS (SELECT 1 FROM documents d WHERE d.path = $1 || below.id AND NOT d.deleted)
		ORDER BY id LIMIT $3`, collection+"/", after, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	if len(ids) > limit {
		return ids[:limit], true, rows.Err()
	}
	return ids, false, rows.Err()
}

// WaitFor blocks until the live generation has applied seq, which gives a
// caller that just wrote at seq read-your-writes.
func (s *Store) WaitFor(ctx context.Context, seq uint64, timeout time.Duration) error {
	return s.waitUntil(ctx, seq, timeout, func() (int64, error) {
		var a int64
		err := s.Pool.QueryRow(ctx, `SELECT applied FROM projection_generations WHERE live`).Scan(&a)
		return a, err
	})
}

func (s *Store) waitUntil(ctx context.Context, seq uint64, timeout time.Duration, applied func() (int64, error)) error {
	deadline := time.Now().Add(timeout)
	backoff := time.Millisecond
	for {
		applied, err := applied()
		if err != nil {
			return err
		}
		if uint64(applied) >= seq {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: at %d, want %d", ErrNotCaughtUp, applied, seq)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 20*time.Millisecond)
	}
}

// Collection returns the collection path of a document path:
// "posts/p1/comments/c1" -> "posts/p1/comments".
func Collection(docPath string) string {
	return path.Dir(strings.Trim(docPath, "/"))
}

// Vacuum runs a plain VACUUM on every generation's table, so the dead
// tuples an erasure leaves (the old row versions with the erased data)
// are marked free for reuse (ADR-0014, section 5). It takes no exclusive
// lock; the bytes go once Postgres reuses the space or a later VACUUM FULL
// rewrites the table.
func (s *Store) Vacuum(ctx context.Context) (int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT gen FROM projection_generations
		WHERE state <> 'dropping' AND to_regclass('docs_g' || gen) IS NOT NULL ORDER BY gen`)
	if err != nil {
		return 0, err
	}
	gens, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return 0, err
	}
	for _, g := range gens {
		if _, err := s.Pool.Exec(ctx, "VACUUM "+Table(g)); err != nil {
			return 0, fmt.Errorf("vacuum %s: %w", Table(g), err)
		}
	}
	return len(gens), nil
}
