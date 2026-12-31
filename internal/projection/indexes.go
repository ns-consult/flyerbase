package projection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/query"
)

// Declared composite indexes. Whoever has the index file writes its list down in
// projection_indexes, and the Supervisor makes every generation match it: it builds what
// lacks, one at a time, and drops what nobody declares any more. So a command can see the
// state of each without the file.
const indexTables = `
	CREATE TABLE IF NOT EXISTS projection_indexes (
		name       text PRIMARY KEY,
		index      jsonb,
		-- When it was taken out of the file; its index stays a while longer.
		removed_at timestamptz
	);
	-- Builds that failed. A row goes when the index is there.
	CREATE TABLE IF NOT EXISTS projection_index_errors (
		gen      int NOT NULL,
		name     text NOT NULL,
		error    text NOT NULL,
		attempts int NOT NULL DEFAULT 1,
		at       timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (gen, name)
	);`

// removedIndexGrace is how long an index that was taken out of the file is kept: until
// every replica has read the new file, and somebody who took it out by mistake can put it
// back.
const removedIndexGrace = 5 * time.Minute

// States of a declared index in one generation.
const (
	IndexReady    = "ready"
	IndexBuilding = "building" // or waiting for its turn
	IndexFailed   = "failed"   // it is built again later
	IndexRemoved  = "removed"  // from the file, and dropped soon
	// IndexSkipped is one that this Postgres can't have. Queries go without it.
	IndexSkipped = "skipped"
)

// IndexState is the state of one composite index in a generation.
type IndexState struct {
	Index string `json:"index"`
	Name  string `json:"name"` // in Postgres
	State string `json:"state"`
	// Percent is how far the build that runs now is with the table.
	Percent *int   `json:"percent,omitempty"`
	Error   string `json:"error,omitempty"`

	ix       query.Index
	there    bool
	attempts int
	due      bool // to be built, or built again, now
	expired  bool // removed long enough ago
}

// IndexesNow is what GET /indexes of the data service says.
type IndexesNow struct {
	// Revision is that of the index file that this replica has read (query.IndexConfig).
	Revision string       `json:"revision"`
	Indexes  []IndexState `json:"indexes"`
}

// DeclareIndexes says that ixs are the composite indexes to have, and no others.
func (s *Store) DeclareIndexes(ctx context.Context, ixs []query.Index) error {
	names, specs := make([]string, len(ixs)), make([]string, len(ixs))
	for i, ix := range ixs {
		b, err := encodeIndex(ix)
		if err != nil {
			return err
		}
		names[i], specs[i] = ix.Name(), string(b)
	}
	arrays := slices.DeleteFunc(slices.Clone(ixs), func(ix query.Index) bool { return !ix.HasTable() })
	s.arrays.Store(&arrays)
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE projection_indexes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO projection_indexes (name, index)
			SELECT DISTINCT ON (n) n, i::jsonb FROM unnest($1::text[], $2::text[]) x(n, i)
			ON CONFLICT (name) DO UPDATE SET index = excluded.index, removed_at = NULL`, names, specs); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE projection_indexes SET removed_at = now() WHERE removed_at IS NULL AND name <> ALL($1)`, names)
		return err
	})
}

// IndexStates lists the composite indexes of a generation, by collection group: every
// declared one, and those that are still there and aren't declared any more.
func (s *Store) IndexStates(ctx context.Context, gen int) ([]IndexState, error) {
	return indexStates(ctx, s.Pool, gen, removedIndexGrace)
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func indexStates(ctx context.Context, db querier, gen int, grace time.Duration) ([]IndexState, error) {
	rows, err := db.Query(ctx, `
		SELECT x.name, x.index, x.removed_at IS NOT NULL, x.removed_at < now() - $3::interval,
			i.indexrelid IS NOT NULL OR to_regclass($1 || '_' || x.name || '_t') IS NOT NULL, coalesce(i.indisvalid, false), p.pid IS NOT NULL,
			(100 * p.blocks_done / nullif(p.blocks_total, 0))::int,
			coalesce(e.error, ''), coalesce(e.attempts, 0),
			e.at IS NULL OR e.at < now() - least(interval '1 minute' * 2 ^ least(e.attempts - 1, 10), interval '1 hour')
		FROM projection_indexes x
		LEFT JOIN pg_class c ON c.relnamespace = current_schema()::regnamespace AND c.relname = $1 || '_' || x.name
		LEFT JOIN pg_index i ON i.indexrelid = c.oid
		LEFT JOIN pg_stat_progress_create_index p ON p.index_relid = c.oid
		LEFT JOIN projection_index_errors e ON e.gen = $2 AND e.name = x.name`, Table(gen), gen, grace)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (IndexState, error) {
		var st IndexState
		var spec []byte
		var removed, valid, running bool
		var expired *bool
		var percent *int
		if err := r.Scan(&st.Name, &spec, &removed, &expired, &st.there, &valid, &running, &percent, &st.Error, &st.attempts, &st.due); err != nil {
			return st, err
		}
		st.Index = st.Name
		if spec != nil {
			if st.ix, err = decodeIndex(spec); err != nil {
				return st, err
			}
			st.Index = st.ix.String()
		}
		st.expired = expired != nil && *expired && !running
		switch {
		case removed:
			st.State, st.Error, st.due = IndexRemoved, "", false
		case valid:
			st.State, st.Error, st.due = IndexReady, "", false
		case running:
			st.State, st.Error, st.Percent, st.due = IndexBuilding, "", percent, false
		case strings.HasPrefix(st.Error, noVectors):
			st.State = IndexSkipped
		case st.Error != "":
			st.State = IndexFailed
		default:
			st.State = IndexBuilding
		}
		return st, nil
	})
	slices.SortFunc(all, func(a, b IndexState) int { return strings.Compare(a.Index, b.Index) })
	return slices.DeleteFunc(all, func(st IndexState) bool { return st.State == IndexRemoved && !st.there }), err
}

// BuildDeclaredIndexes makes the composite indexes of every generation match the declared
// ones. An index that can't be built is written down and tried again later, and the others
// go on. One process does this at a time; for the others it returns at once.
func (s *Store) BuildDeclaredIndexes(ctx context.Context, grace time.Duration, log *slog.Logger) error {
	if t, err := s.nextIndexTask(ctx, grace); err != nil || t == nil {
		return err
	}
	return s.withIndexLock(ctx, func(conn *pgxpool.Conn) error {
		built := map[int]bool{}
		for {
			// Looked up each time, since the file can change during a long build.
			t, err := s.nextIndexTask(ctx, grace)
			if err != nil {
				return err
			}
			if t == nil {
				break
			}
			start := time.Now()
			if t.there {
				if err := t.drop(ctx, conn); err != nil {
					return fmt.Errorf("drop %s_%s: %w", t.table, t.Name, err)
				}
				if t.State == IndexRemoved {
					log.InfoContext(ctx, "dropped an index that isn't declared any more", "index", t.Index, "generation", t.gen)
				}
			}
			if t.State == IndexRemoved {
				continue
			}
			if err := t.build(ctx, conn); err != nil {
				var pe *pgconn.PgError
				if ctx.Err() != nil || !errors.Is(err, query.ErrInvalid) && !errors.Is(err, errNoVectors) && (!errors.As(err, &pe) || passing(pe)) {
					return fmt.Errorf("index %s: %w", t.Index, err)
				}
				log.WarnContext(ctx, "an index can't be built; it is tried again later", "index", t.Index, "generation", t.gen, "attempt", t.attempts+1, "err", err)
				// What is left of the build would still cost every write.
				if derr := t.drop(ctx, conn); derr != nil {
					return errors.Join(err, derr)
				}
				if err := s.failIndex(ctx, t.gen, t.Name, err); err != nil {
					return err
				}
				continue
			}
			if _, err := s.Pool.Exec(ctx, `DELETE FROM projection_index_errors WHERE gen = $1 AND name = $2`, t.gen, t.Name); err != nil {
				return err
			}
			built[t.gen] = true
			log.InfoContext(ctx, "built a declared index", "index", t.Index, "generation", t.gen, "seconds", time.Since(start).Seconds())
		}
		return analyze(ctx, conn, built)
	})
}

// passing reports whether err says nothing about the index: a deadlock, a server that
// stops, a lost connection.
func passing(err *pgconn.PgError) bool {
	return err.Code == "55P03" || slices.Contains([]string{"08", "40", "57"}, err.Code[:min(2, len(err.Code))])
}

func (s *Store) failIndex(ctx context.Context, gen int, name string, why error) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO projection_index_errors (gen, name, error) VALUES ($1, $2, $3)
		ON CONFLICT (gen, name) DO UPDATE SET error = excluded.error, attempts = projection_index_errors.attempts + 1, at = now()`, gen, name, why.Error())
	return err
}

type indexTask struct {
	IndexState
	gen   int
	table string
}

func (t *indexTask) build(ctx context.Context, conn *pgxpool.Conn) error {
	if t.ix.HasTable() {
		return buildArrayIndex(ctx, conn, t.table, t.ix)
	}
	ddl, err := query.IndexDDL(t.table, t.ix, true)
	if err == nil {
		_, err = conn.Exec(ctx, ddl)
	}
	return err
}

func (t *indexTask) drop(ctx context.Context, conn *pgxpool.Conn) error {
	if t.ix.HasTable() {
		return dropArrayIndex(ctx, conn, t.table, t.ix)
	}
	_, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+t.table+"_"+t.Name)
	return err
}

// nextIndexTask is the next index to build or to drop, or nil.
func (s *Store) nextIndexTask(ctx context.Context, grace time.Duration) (*indexTask, error) {
	gens, err := s.Generations(ctx)
	if err != nil {
		return nil, err
	}
	// Reads go to the live generation, so it is first.
	slices.SortStableFunc(gens, func(a, b Generation) int {
		if a.Live == b.Live {
			return 0
		} else if a.Live {
			return -1
		}
		return 1
	})
	for _, g := range gens {
		if g.State != StateActive && g.State != StateScratch {
			continue
		}
		if err := s.findUndeclared(ctx, g.Gen); err != nil {
			return nil, err
		}
		all, err := indexStates(ctx, s.Pool, g.Gen, grace)
		if err != nil {
			return nil, err
		}
		ready := !slices.ContainsFunc(all, func(st IndexState) bool { return st.State == IndexBuilding || st.State == IndexFailed })
		for _, st := range all {
			// An index in an older layout has served until its successor is there.
			if st.due || st.State == IndexRemoved && st.expired && (ready || !legacyIndex(st)) {
				return &indexTask{IndexState: st, gen: g.Gen, table: Table(g.Gen)}, nil
			}
		}
	}
	return nil, nil
}

// legacyIndex reports whether nobody can tell what st was for, as with the names of
// older layouts.
func legacyIndex(st IndexState) bool { return st.Index == st.Name }

// findUndeclared writes down the composite indexes of a generation that no file has
// declared since there are lists of them. Without any list it leaves everything alone:
// nobody here has said what to keep.
func (s *Store) findUndeclared(ctx context.Context, gen int) error {
	rows, err := s.Pool.Query(ctx, `
		SELECT substr(c.relname, length($1) + 2) FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relnamespace = current_schema()::regnamespace AND i.indrelid = to_regclass($1)
		AND EXISTS (SELECT 1 FROM unnest($2::text[]) p WHERE starts_with(c.relname, $1 || '_' || p))
		AND EXISTS (SELECT 1 FROM projection_indexes)
		AND NOT EXISTS (SELECT 1 FROM projection_indexes x WHERE c.relname = $1 || '_' || x.name)`, Table(gen), query.IndexPrefixes())
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(names) == 0 {
		return err
	}
	singles, err := s.singleNames(ctx)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return singles[n] })
	_, err = s.Pool.Exec(ctx, `INSERT INTO projection_indexes (name, removed_at) SELECT n, now() FROM unnest($1::text[]) n ON CONFLICT DO NOTHING`, names)
	return err
}

// withIndexLock runs do if no other process builds indexes.
func (s *Store) withIndexLock(ctx context.Context, do func(*pgxpool.Conn) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	const lock = `(hashtextextended(current_schema() || ':projection.single_indexes', 0))`
	var mine bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock`+lock).Scan(&mine); err != nil || !mine {
		return err
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock`+lock); err != nil {
			_ = conn.Conn().Close(uctx) // it goes with the session
		}
	}()
	return do(conn)
}

// analyze gathers statistics on new indexes' values. Without them the planner guesses.
func analyze(ctx context.Context, conn *pgxpool.Conn, gens map[int]bool) error {
	for gen := range gens {
		if _, err := conn.Exec(ctx, `ANALYZE `+Table(gen)); err != nil {
			return err
		}
	}
	return nil
}

// ErrIndexFailed is what WaitForIndexes returns when an index couldn't be built.
var ErrIndexFailed = errors.New("an index couldn't be built")

// WaitForIndexes waits until want, or without it every declared index, is ready in a
// generation. It gives up when one of them has failed. With each look it calls progress.
func (s *Store) WaitForIndexes(ctx context.Context, gen int, want []query.Index, progress func([]IndexState)) error {
	for {
		all, err := s.IndexStates(ctx, gen)
		if err != nil {
			return err
		}
		left := PendingIndexes(all, want)
		if progress != nil {
			progress(left)
		}
		if len(left) == 0 {
			return nil
		}
		var failed []string
		for _, st := range left {
			if st.State == IndexFailed {
				failed = append(failed, st.Index+": "+st.Error)
			}
		}
		if len(failed) > 0 {
			return fmt.Errorf("%w: %s", ErrIndexFailed, strings.Join(failed, "; "))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d indexes aren't ready, %s among them: %w", len(left), left[0].Index, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// PendingIndexes are those of want, or of all declared ones, that aren't ready.
func PendingIndexes(all []IndexState, want []query.Index) []IndexState {
	var out []IndexState
	if want == nil {
		for _, st := range all {
			if st.State == IndexBuilding || st.State == IndexFailed {
				out = append(out, st)
			}
		}
		return out
	}
	for _, ix := range want {
		i := slices.IndexFunc(all, func(st IndexState) bool { return st.Name == ix.Name() })
		switch {
		case i < 0 || all[i].State == IndexRemoved: // the service hasn't read the file yet
			out = append(out, IndexState{Index: ix.String(), Name: ix.Name(), State: IndexBuilding})
		case all[i].State != IndexReady && all[i].State != IndexSkipped:
			out = append(out, all[i])
		}
	}
	return out
}
