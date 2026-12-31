package projection

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Generation states. Active and scratch generations are materialized; only
// active ones may become live. A dropping generation is torn down by the
// Supervisor.
const (
	StateActive   = "active"
	StateScratch  = "scratch"
	StateDropping = "dropping"
)

// ErrLive is returned when an operation needs a generation that is not live.
var ErrLive = errors.New("generation is live")

// Generation describes one projection generation.
type Generation struct {
	Gen       int        `json:"generation"`
	Live      bool       `json:"live"`
	Applied   uint64     `json:"applied"`
	State     string     `json:"state"`
	StartSeq  uint64     `json:"startSeq,omitempty"`
	StartTime *time.Time `json:"startTime,omitempty"`
	Created   time.Time  `json:"created"`
	// AsOf is the time of a copy that was made for a time.
	AsOf *time.Time `json:"asOf,omitempty"`
}

// Generations lists every generation, oldest first.
func (s *Store) Generations(ctx context.Context) ([]Generation, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT gen, live, applied, state, start_seq, start_time, created_at
		FROM projection_generations ORDER BY gen`)
	if err != nil {
		return nil, err
	}
	gens, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Generation, error) {
		var g Generation
		var applied, start int64
		err := r.Scan(&g.Gen, &g.Live, &applied, &g.State, &start, &g.StartTime, &g.Created)
		g.Applied, g.StartSeq = uint64(applied), uint64(start)
		return g, err
	})
	if err != nil {
		return nil, err
	}
	// Few databases have a copy, and the Supervisor asks every few seconds.
	for i := range gens {
		if g := &gens[i]; g.State == StateCopy {
			err := s.Pool.QueryRow(ctx, `SELECT as_of FROM projection_generations WHERE gen = $1`, g.Gen).Scan(&g.AsOf)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) { // it has just been dropped
				return nil, err
			}
		}
	}
	return gens, nil
}

// NewGeneration creates the next generation's empty table. A scratch
// generation replays from startSeq or startTime instead of the beginning,
// for debugging, and can never go live.
func (s *Store) NewGeneration(ctx context.Context, state string, startSeq uint64, startTime *time.Time) (int, error) {
	if state != StateActive && state != StateScratch && state != StateCopying {
		return 0, fmt.Errorf("new generation state %q", state)
	}
	var gen int
	if err := s.Pool.QueryRow(ctx, `SELECT coalesce(max(gen), 0) + 1 FROM projection_generations`).Scan(&gen); err != nil {
		return 0, err
	}
	made, err := s.createGeneration(ctx, gen, state, startSeq, startTime)
	if err != nil {
		return 0, err
	}
	if !made {
		return 0, fmt.Errorf("somebody else has just made generation %d: try again", gen)
	}
	return gen, nil
}

// MarkDropping asks the Supervisor to stop and remove a generation.
func (s *Store) MarkDropping(ctx context.Context, gen int) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE projection_generations SET state = 'dropping' WHERE gen = $1 AND NOT live`, gen)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("generation %d: %w or does not exist", gen, ErrLive)
	}
	return nil
}

// DropGeneration removes a generation's table and bookkeeping. The caller
// must have stopped its materializer.
func (s *Store) DropGeneration(ctx context.Context, gen int) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var live bool
		if err := tx.QueryRow(ctx, `SELECT live FROM projection_generations WHERE gen = $1 FOR UPDATE`, gen).Scan(&live); err != nil {
			return err
		}
		if live {
			return fmt.Errorf("generation %d: %w", gen, ErrLive)
		}
		if err := dropArrayTables(ctx, tx, Table(gen)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DROP TABLE IF EXISTS `+Table(gen)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM projection_index_errors WHERE gen = $1`, gen); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM projection_generations WHERE gen = $1`, gen)
		return err
	})
}

// CollectionSum is one collection's row count and checksum in a generation.
type CollectionSum struct {
	Count int64  `json:"count"`
	Sum   string `json:"sum"`
}

// Comparison is two generations compared at the same applied sequence.
type Comparison struct {
	A, B        int                         `json:"-"`
	At          uint64                      `json:"at"`
	Collections map[string][2]CollectionSum `json:"collections"`
	Mismatched  []string                    `json:"mismatched,omitempty"`
}

// Equal reports whether every collection matched.
func (c Comparison) Equal() bool { return len(c.Mismatched) == 0 }

// ErrNotAligned means the two generations had not applied the same sequence.
var ErrNotAligned = errors.New("generations are at different sequences")

// Compare checksums every collection of two generations in one snapshot.
// Both must have applied the same log sequence in that snapshot, or the
// result would compare different points in time; Compare returns
// ErrNotAligned then, and callers retry (CompareWhenAligned).
func (s *Store) Compare(ctx context.Context, a, b int) (Comparison, error) {
	c := Comparison{A: a, B: b, Collections: map[string][2]CollectionSum{}}
	err := pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var aa, ab int64
		if err := tx.QueryRow(ctx, `SELECT
				(SELECT applied FROM projection_generations WHERE gen = $1),
				(SELECT applied FROM projection_generations WHERE gen = $2)`, a, b).Scan(&aa, &ab); err != nil {
			return err
		}
		if aa != ab {
			return fmt.Errorf("%w: %d at %d, %d at %d", ErrNotAligned, a, aa, b, ab)
		}
		c.At = uint64(aa)
		for i, gen := range []int{a, b} {
			rows, err := tx.Query(ctx, fmt.Sprintf(`
				SELECT collection, count(*), md5(string_agg(path || ':' || seq || ':' || md5(data::text), ',' ORDER BY path COLLATE "C"))
				FROM %s WHERE NOT deleted GROUP BY collection`, Table(gen)))
			if err != nil {
				return err
			}
			for rows.Next() {
				var coll string
				var cs CollectionSum
				if err := rows.Scan(&coll, &cs.Count, &cs.Sum); err != nil {
					rows.Close()
					return err
				}
				pair := c.Collections[coll]
				pair[i] = cs
				c.Collections[coll] = pair
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Comparison{}, err
	}
	for coll, pair := range c.Collections {
		if pair[0] != pair[1] {
			c.Mismatched = append(c.Mismatched, coll)
		}
	}
	return c, nil
}

// CompareWhenAligned retries Compare until both generations have applied
// the same sequence, which happens as soon as writes pause.
func (s *Store) CompareWhenAligned(ctx context.Context, a, b int, timeout time.Duration) (Comparison, error) {
	deadline := time.Now().Add(timeout)
	for {
		c, err := s.Compare(ctx, a, b)
		if !errors.Is(err, ErrNotAligned) || time.Now().After(deadline) {
			return c, err
		}
		select {
		case <-ctx.Done():
			return Comparison{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
