package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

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
	// Shards has each shard's sequence instead, on a sharded database.
	Shards map[int]uint64
	// Next is a cursor for the following page, empty on the last page.
	Next string
}

// maxCapBytes bounds the documents' data in one read of a query with a Cap,
// which may be many times a page: the reader holds all of it in memory.
var maxCapBytes = 64 << 20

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
		var err error
		if res.ReadAt, res.Shards, err = s.readAt(ctx, tx); err != nil {
			return err
		}
		if ac, ok, err := s.arrayRead(ctx, tx, q, extra); err != nil {
			return err
		} else if ok {
			c = ac
		}
		if near, err := s.nearCandidates(ctx, tx, q, q.Limit, extra); err != nil {
			return err
		} else if near != nil {
			if c, err = query.Compile(q, "documents", both(extra, near)); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, c.SQL, c.Args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last query.Cursor
		size := 0
		for rows.Next() {
			var d Doc
			var raw []byte
			var seq int64
			vals := make([][]byte, len(c.OrderBy))
			dest := []any{&d.Path, &raw, &seq, &d.CreateTime, &d.UpdateTime, &d.Types}
			for i := range vals {
				dest = append(dest, &vals[i])
			}
			if c.Distance {
				dest = append(dest, &d.Distance)
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			if size += len(raw); q.Cap > 0 && size > maxCapBytes {
				return fmt.Errorf("%w: the documents it matches hold more than %d MiB; add a limit or filters", query.ErrInvalid, maxCapBytes>>20)
			}
			d.Seq = uint64(seq)
			if d.Data, err = fields(raw); err != nil {
				return err
			}
			res.Docs = append(res.Docs, d)
			last = query.Cursor{Path: d.Path}
			for i, v := range vals {
				last.Add(c.OrderBy[i].Field, v, d.Types)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(res.Docs) == q.Limit && !c.Distance {
			res.Next = last.Encode()
		}
		return nil
	})
	if err == nil {
		s.Singles.want(s, q)
	}
	return res, err
}

// AggregateResult is the result of an aggregation query.
type AggregateResult struct {
	// Values by alias: count as int64, sum as a json.Number holding the
	// exact sum, avg as float64 or nil.
	Values map[string]any
	// ReadAt and Shards are as in QueryResult.
	ReadAt uint64
	Shards map[int]uint64
}

// Aggregate computes aggregations over a query against the live
// generation, in one snapshot as Query reads. extra is ANDed in.
func (s *Store) Aggregate(ctx context.Context, q query.Query, aggs []query.Aggregation, extra query.Pred) (AggregateResult, error) {
	c, err := query.CompileAggregate(q, aggs, "documents", extra)
	if err != nil {
		return AggregateResult{}, err
	}
	aggs, _ = query.NormalizeAggregations(aggs)
	res := AggregateResult{Values: map[string]any{}}
	err = pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		if res.ReadAt, res.Shards, err = s.readAt(ctx, tx); err != nil {
			return err
		}
		if q.Nearest != nil {
			if c, err = s.nearAggregate(ctx, tx, q, aggs, extra, c); err != nil {
				return err
			}
		}
		dest := make([]any, len(aggs))
		counts := make([]int64, len(aggs))
		sums := make([]string, len(aggs))
		avgs := make([]*string, len(aggs))
		for i, a := range aggs {
			switch a.Op {
			case query.AggCount:
				dest[i] = &counts[i]
			case query.AggSum:
				dest[i] = &sums[i]
			default:
				dest[i] = &avgs[i]
			}
		}
		if err := tx.QueryRow(ctx, c.SQL, c.Args...).Scan(dest...); err != nil {
			return err
		}
		for i, a := range aggs {
			switch a.Op {
			case query.AggCount:
				res.Values[a.Alias] = counts[i]
			case query.AggSum:
				res.Values[a.Alias] = sumValue(sums[i])
			default:
				res.Values[a.Alias] = nil
				if avgs[i] != nil {
					if res.Values[a.Alias], err = avgValue(*avgs[i]); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err == nil {
		s.Singles.want(s, q)
	}
	return res, err
}

// sumValue is a sum as JSON holds it: the exact number, or a string for NaN
// and the infinities, as documents spell them.
func sumValue(s string) any {
	switch s {
	case "NaN", "Infinity", "-Infinity":
		return s
	}
	return json.Number(s)
}

// avgValue divides the "<sum> <count>" of an avg column as doubles.
func avgValue(s string) (any, error) {
	sum, count, _ := strings.Cut(s, " ")
	f, err := strconv.ParseFloat(sum, 64) // out of range is an infinity
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return nil, err
	}
	n, err := strconv.ParseFloat(count, 64)
	if err != nil {
		return nil, err
	}
	return query.SpellDouble(f / n), nil
}
