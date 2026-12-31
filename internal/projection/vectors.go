package projection

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/query"
)

// noVectors starts the reason why a vector index is skipped.
const noVectors = "Postgres has no pgvector"

var errNoVectors = errors.New(noVectors + ` (extension "vector"), so nearest queries read every document`)

// installVectors makes sure of pgvector and returns the name of its type.
func installVectors(ctx context.Context, conn *pgxpool.Conn) (string, error) {
	schema, err := vectorSchema(ctx, conn)
	if errors.Is(err, pgx.ErrNoRows) {
		// It needs a superuser, unless the server says otherwise.
		if _, err = conn.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public`); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) && !passing(pe) {
				return "", fmt.Errorf("%w: %s", errNoVectors, pe.Message)
			}
			return "", err
		}
		schema, err = vectorSchema(ctx, conn)
	}
	return schema + ".vector", err
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func vectorSchema(ctx context.Context, db rowQuerier) (schema string, err error) {
	err = db.QueryRow(ctx, `SELECT quote_ident(n.nspname) FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace WHERE e.extname = 'vector'`).Scan(&schema)
	return schema, err
}

// nearCandidates returns the condition that leaves only the candidates of a normalized
// nearest query for limit documents, from a declared index that serves it and that the live
// generation has. Without one it returns nil.
func (s *Store) nearCandidates(ctx context.Context, tx pgx.Tx, q query.Query, limit int, extra query.Pred) (query.Pred, error) {
	have := s.arrays.Load()
	if have == nil || limit <= 0 {
		return nil, nil
	}
	ix, ok := query.ServingVector(q, *have)
	if !ok {
		return nil, nil
	}
	gen, ok, err := indexedGeneration(ctx, tx, ix)
	if err != nil || !ok {
		return nil, err
	}
	schema, err := vectorSchema(ctx, tx)
	if err != nil {
		return nil, err
	}
	n, err := query.CompileNear(q, limit, Table(gen), ix, schema, extra)
	if err != nil {
		return nil, err
	}
	var r query.NearResult
	if err := tx.QueryRow(ctx, n.SQL, n.Args...).Scan(&r.Seen, &r.Last, &r.Paths, &r.LastPath, &r.Odd); err != nil {
		return nil, err
	}
	if p, ok := n.Candidates(r); ok {
		return p, nil
	}
	return nil, nil
}

// both is the condition that a and b, which may be nil, hold.
func both(a, b query.Pred) query.Pred {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return query.And(a, b)
}

// nearAggregate compiles aggs over the candidates of a nearest query. Without an index for
// them it returns c.
func (s *Store) nearAggregate(ctx context.Context, tx pgx.Tx, q query.Query, aggs []query.Aggregation, extra query.Pred, c query.Compiled) (query.Compiled, error) {
	limit := q.Limit
	q.Limit = 1 // Normalize's page limit does not apply
	norm, err := q.Normalize()
	if err != nil {
		return c, err
	}
	q.Limit = limit
	needs := extra
	for _, a := range aggs {
		if a.Field != "" { // as CompileAggregate
			needs = both(needs, query.Has(a.Field))
		}
	}
	near, err := s.nearCandidates(ctx, tx, norm, limit, needs)
	if err != nil || near == nil {
		return c, err
	}
	return query.CompileAggregate(q, aggs, "documents", both(extra, near))
}
