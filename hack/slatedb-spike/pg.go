package main

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
)

// PG is the Postgres projection as flyerbase-data runs it: the real
// projection.Store for reads, and the materializer's upsert (copied from
// internal/projection, which does not export it) for writes.
type PG struct{ st *projection.Store }

func OpenPG(ctx context.Context, url string) (*PG, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	// A fresh schema per run, as the tests do.
	schema := fmt.Sprintf("slatespike_%d", time.Now().UnixNano())
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		return nil, err
	}
	pool.Close()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	if pool, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		return nil, err
	}
	st := &projection.Store{Pool: pool}
	return &PG{st: st}, st.Migrate(ctx)
}

const upsert = `
	INSERT INTO docs_g1 (path, collection, data, seq, deleted, create_time, update_time, types)
	SELECT DISTINCT ON (path) path, collection, data, seq, deleted, create_time, update_time, types
	FROM unnest($1::text[], $2::text[], $3::jsonb[], $4::bigint[], $5::bool[], $6::timestamptz[], $7::timestamptz[], $8::jsonb[])
	     AS t(path, collection, data, seq, deleted, create_time, update_time, types)
	ORDER BY path, seq DESC
	ON CONFLICT (path) DO UPDATE
	SET data = excluded.data, seq = excluded.seq, deleted = excluded.deleted, updated_at = now(),
	    update_time = excluded.update_time, types = excluded.types,
	    create_time = COALESCE(excluded.create_time, docs_g1.create_time)
	WHERE docs_g1.seq < excluded.seq`

func (p *PG) Apply(ctx context.Context, docs []Doc, applied uint64) error {
	var ps, cs, ds []string
	var seqs []int64
	var dels []bool
	var cts, uts []time.Time
	var ts []*string
	now := time.Now()
	for _, d := range docs {
		ps = append(ps, d.Path)
		cs = append(cs, projection.Collection(d.Path))
		ds = append(ds, string(d.Data))
		seqs = append(seqs, int64(d.Seq))
		dels = append(dels, d.Deleted)
		cts = append(cts, now)
		uts = append(uts, now)
		ts = append(ts, nil)
	}
	return pgx.BeginFunc(ctx, p.st.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, upsert, ps, cs, ds, seqs, dels, cts, uts, ts); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE projection_generations SET applied = GREATEST(applied, $2) WHERE gen = $1`, 1, int64(applied))
		return err
	})
}

func (p *PG) Get(ctx context.Context, path string) (bool, error) {
	_, ok, err := p.st.Get(ctx, path)
	return ok, err
}

func (p *PG) QueryEq(ctx context.Context, collection, field string, value any) (int, error) {
	r, err := p.st.Query(ctx, query.Query{Collection: collection, Where: []query.Filter{{Field: field, Op: "==", Value: value}}}, nil)
	if err != nil {
		return 0, err
	}
	return len(r.Docs), nil
}
