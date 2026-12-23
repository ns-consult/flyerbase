package projection

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"github.com/ns-consult/flyerbase/internal/query"
)

// QueryResult is one page of a query.
type QueryResult struct {
	Docs []Doc
	// ReadAt is the log sequence the live generation had applied when the
	// page was read. Every document is as of that sequence, so a realtime
	// listener can continue from it.
	ReadAt uint64
	// Next is a cursor for the following page, empty on the last page.
	Next string
}

// Query runs a structured query against the live generation. extra, if not
// nil, is ANDed into the filter (rules-as-filters uses it).
func (s *Store) Query(ctx context.Context, q query.Query, extra query.Pred) (QueryResult, error) {
	c, err := query.Compile(q, "documents", extra)
	if err != nil {
		return QueryResult{}, err
	}
	q, _ = q.Normalize()
	var res QueryResult
	// One snapshot for the rows and the applied sequence: the materializer
	// updates both in the same transaction.
	err = pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var applied int64
		if err := tx.QueryRow(ctx, `SELECT applied FROM projection_generations WHERE live`).Scan(&applied); err != nil {
			return err
		}
		res.ReadAt = uint64(applied)
		rows, err := tx.Query(ctx, c.SQL, c.Args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last query.Cursor
		for rows.Next() {
			var d Doc
			var raw []byte
			var seq int64
			vals := make([][]byte, len(c.OrderBy))
			dest := []any{&d.Path, &raw, &seq, &d.CreateTime, &d.UpdateTime}
			for i := range vals {
				dest = append(dest, &vals[i])
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			d.Seq = uint64(seq)
			if err := json.Unmarshal(raw, &d.Data); err != nil {
				return err
			}
			res.Docs = append(res.Docs, d)
			last = query.Cursor{Path: d.Path}
			for _, v := range vals {
				last.Values = append(last.Values, json.RawMessage(v))
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(res.Docs) == q.Limit {
			res.Next = last.Encode()
		}
		return nil
	})
	return res, err
}
