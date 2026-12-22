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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/query"
)

// Doc is one document as the projection holds it.
type Doc struct {
	Path    string
	Data    map[string]any
	Seq     uint64
	Deleted bool
}

// Store reads and writes projection tables in one Postgres schema.
type Store struct {
	Pool *pgxpool.Pool
}

// ErrNotCaughtUp is returned by WaitFor when the projection does not reach
// the requested sequence in time.
var ErrNotCaughtUp = errors.New("projection has not caught up")

// Table returns the table name for a generation.
func Table(gen int) string { return fmt.Sprintf("docs_g%d", gen) }

// Migrate creates the bookkeeping tables and generation 1 if they are missing.
func (s *Store) Migrate(ctx context.Context) error {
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
	if _, err := s.Pool.Exec(ctx, `
		ALTER TABLE projection_generations
			ADD COLUMN IF NOT EXISTS state      text NOT NULL DEFAULT 'active',
			ADD COLUMN IF NOT EXISTS start_seq  bigint NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS start_time timestamptz;
		CREATE TABLE IF NOT EXISTS projection_shard_applied (
			gen     int NOT NULL,
			shard   int NOT NULL,
			applied bigint NOT NULL DEFAULT 0,
			PRIMARY KEY (gen, shard)
		);`); err != nil {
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
	return nil
}

// CreateGeneration creates an empty generation table.
func (s *Store) CreateGeneration(ctx context.Context, gen int) error {
	t := Table(gen)
	if _, err := s.Pool.Exec(ctx, fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %[1]s (
			path       text PRIMARY KEY,
			collection text NOT NULL,
			data       jsonb,
			seq        bigint NOT NULL,
			deleted    boolean NOT NULL DEFAULT false,
			updated_at timestamptz NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS %[1]s_collection ON %[1]s (collection) WHERE NOT deleted;
		CREATE INDEX IF NOT EXISTS %[1]s_data ON %[1]s USING gin (data jsonb_path_ops) WHERE NOT deleted;`, t)); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO projection_generations (gen, durable) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		gen, Durable(gen))
	return err
}

// EnsureIndexes creates the automatic GIN index and the declared composite
// indexes on a generation. On the live generation pass concurrently, so
// writes from the materializer are not blocked while an index builds.
// Indexes are only ever added here; dropping one is a new generation.
func (s *Store) EnsureIndexes(ctx context.Context, gen int, ixs []query.Index, concurrently bool) error {
	t := Table(gen)
	conc := ""
	if concurrently {
		conc = "CONCURRENTLY "
	}
	stmts := []string{fmt.Sprintf(`CREATE INDEX %sIF NOT EXISTS %s_data ON %s USING gin (data jsonb_path_ops) WHERE NOT deleted`, conc, t, t)}
	for _, ix := range ixs {
		ddl, err := query.IndexDDL(t, ix, concurrently)
		if err != nil {
			return err
		}
		stmts = append(stmts, ddl)
	}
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
	err := s.Pool.QueryRow(ctx, `SELECT path, data, seq, deleted FROM documents WHERE path = $1`, docPath).
		Scan(&d.Path, &raw, &seq, &d.Deleted)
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
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &d.Data); err != nil {
			return Doc{}, false, err
		}
	}
	return d, true, nil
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
