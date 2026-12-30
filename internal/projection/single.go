package projection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/query"
)

// Firestore indexes every field. Here a query that orders by one field, or filters it by
// range, has the index of that field built the first time that somebody runs one on a
// collection of some size: writes pay for the fields that queries use, not for all.
//
// Whoever runs the query writes the index down in projection_single_indexes, and the
// Supervisor builds it on every generation, later ones too.
const (
	// singleMinDocs is how many documents a collection group must have. Below that,
	// Postgres sorts them all in a few milliseconds.
	singleMinDocs = 1000
	// singleMaxPerGroup bounds what queries can make a write cost.
	singleMaxPerGroup = 50
	singleMaxSeen     = 10_000
)

// singleTable has a row for each index that a query wanted. refused says why it isn't
// built: "" for one that is, or will be.
const singleTable = `
	CREATE TABLE IF NOT EXISTS projection_single_indexes (
		coll_group  text NOT NULL,
		field       text NOT NULL,
		group_scope boolean NOT NULL,
		refused     text NOT NULL DEFAULT '',
		created_at  timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (coll_group, field, group_scope)
	);`

// Why an index isn't built.
const (
	refusedExempt  = "exempt"   // by the index file's fieldOverrides
	refusedTooLong = "too long" // a document's path and value don't fit in an index entry
)

// SingleIndexes writes down the single-field indexes that queries want. Set it as a
// Store's Singles.
type SingleIndexes struct {
	Logger *slog.Logger
	// MinDocs replaces singleMinDocs.
	MinDocs int

	mu   sync.Mutex
	next map[string]time.Time // when to look at an index again
	busy int
}

// want writes down, in the background, the indexes that q could use.
func (x *SingleIndexes) want(s *Store, q query.Query) {
	if x == nil {
		return
	}
	for _, ix := range query.SingleFieldIndexes(q) {
		if !x.begin(ix) {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			again, err := x.record(ctx, s, ix)
			if err != nil {
				again = time.Minute
				x.log().DebugContext(ctx, "single-field index not written down", "index", ix.String(), "err", err)
			}
			x.mu.Lock()
			defer x.mu.Unlock()
			x.busy--
			x.next[ix.String()] = time.Now().Add(again)
		}()
	}
}

func (x *SingleIndexes) log() *slog.Logger {
	if x.Logger != nil {
		return x.Logger
	}
	return slog.Default()
}

// begin reports whether it is time to look at ix, and nobody else does.
func (x *SingleIndexes) begin(ix query.Index) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	now, key := time.Now(), ix.String()
	if x.busy >= 2 || now.Before(x.next[key]) {
		return false
	}
	if x.next == nil || len(x.next) >= singleMaxSeen {
		x.next = map[string]time.Time{}
	}
	x.next[key] = now.Add(time.Minute)
	x.busy++
	return true
}

// record writes ix down if its collection group is large enough, and returns when to
// look again.
func (x *SingleIndexes) record(ctx context.Context, s *Store, ix query.Index) (time.Duration, error) {
	least := x.MinDocs
	if least == 0 {
		least = singleMinDocs
	}
	var docs, others int
	var known bool
	if err := s.Pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM (SELECT 1 FROM documents WHERE `+query.GroupColumn+` = $1 AND NOT deleted LIMIT $2) d),
			(SELECT count(*) FROM projection_single_indexes WHERE coll_group = $1 AND refused = ''),
			EXISTS (SELECT 1 FROM projection_single_indexes WHERE coll_group = $1 AND field = $3 AND group_scope = $4)`,
		ix.Group, least, ix.Fields[0].Field, ix.GroupScope).Scan(&docs, &others, &known); err != nil {
		return 0, err
	}
	switch {
	case known:
		return time.Hour, nil
	case docs < least:
		return time.Minute, nil
	case others >= singleMaxPerGroup:
		x.log().WarnContext(ctx, "no index for a field that a query orders or filters by: the collection group has as many as it may",
			"index", ix.String(), "most", singleMaxPerGroup)
		return time.Hour, nil
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO projection_single_indexes (coll_group, field, group_scope) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
		ix.Group, ix.Fields[0].Field, ix.GroupScope)
	return time.Hour, err
}

// BuildSingleIndexes builds the single-field indexes that queries wanted on every
// generation that lacks them, and drops the ones that exempt says to leave out. One
// process does it at a time; for the others it returns at once.
func (s *Store) BuildSingleIndexes(ctx context.Context, exempt func(query.Index) bool, log *slog.Logger) error {
	todo, err := s.singleWork(ctx, exempt)
	if err != nil || len(todo) == 0 {
		return err
	}
	return s.withIndexLock(ctx, func(conn *pgxpool.Conn) error {
		todo, err := s.singleWork(ctx, exempt) // another process may have been at it
		if err != nil {
			return err
		}
		built := map[int]bool{}
		for _, w := range todo {
			start := time.Now()
			if w.drop {
				if _, err := conn.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+w.name); err != nil {
					return fmt.Errorf("drop %s: %w", w.name, err)
				}
			}
			if !w.build {
				continue
			}
			ddl, err := query.IndexDDL(Table(w.gen), w.ix, true)
			if err != nil {
				return err
			}
			if _, err := conn.Exec(ctx, ddl); err != nil {
				if tooLong(err) {
					// The next round drops what is left of it.
					if err := s.refuseSingle(ctx, w.ix, refusedTooLong); err != nil {
						return err
					}
					log.WarnContext(ctx, "no index for a field: a document's path and value are too long for one", "index", w.ix.String())
					continue
				}
				return fmt.Errorf("index %s: %w", w.ix, err)
			}
			built[w.gen] = true
			log.InfoContext(ctx, "built an index that queries wanted", "index", w.ix.String(), "generation", w.gen, "seconds", time.Since(start).Seconds())
		}
		return analyze(ctx, conn, built)
	})
}

type singleTask struct {
	ix          query.Index
	gen         int
	name        string
	drop, build bool
}

// singleWork is what BuildSingleIndexes has to do.
func (s *Store) singleWork(ctx context.Context, exempt func(query.Index) bool) ([]singleTask, error) {
	rows, err := s.Pool.Query(ctx, `SELECT coll_group, field, group_scope, refused FROM projection_single_indexes ORDER BY created_at, coll_group, field, group_scope`)
	if err != nil {
		return nil, err
	}
	type wanted struct {
		ix      query.Index
		refused string
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (wanted, error) {
		w := wanted{ix: query.Index{Fields: []query.Order{{Direction: "asc"}}}}
		return w, r.Scan(&w.ix.Group, &w.ix.Fields[0].Field, &w.ix.GroupScope, &w.refused)
	})
	if err != nil || len(all) == 0 {
		return nil, err
	}
	for i, w := range all {
		now := w.refused
		if out := exempt != nil && exempt(w.ix); out && now == "" {
			now = refusedExempt
		} else if !out && now == refusedExempt {
			now = ""
		}
		if now != w.refused {
			if err := s.refuseSingle(ctx, w.ix, now); err != nil {
				return nil, err
			}
			all[i].refused = now
		}
	}
	rows, err = s.Pool.Query(ctx, `SELECT c.relname, i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE c.relnamespace = current_schema()::regnamespace AND starts_with(c.relname, 'docs_g')`)
	if err != nil {
		return nil, err
	}
	valid := map[string]bool{}
	var name string
	var ok bool
	if _, err := pgx.ForEachRow(rows, []any{&name, &ok}, func() error { valid[name] = ok; return nil }); err != nil {
		return nil, err
	}
	gens, err := s.Generations(ctx)
	if err != nil {
		return nil, err
	}
	var todo []singleTask
	for _, g := range gens {
		if g.State != StateActive && g.State != StateScratch {
			continue
		}
		for _, w := range all {
			t := singleTask{ix: w.ix, gen: g.Gen, name: Table(g.Gen) + "_" + w.ix.Name()}
			good, there := valid[t.name]
			// One that isn't valid is left of a build that was stopped.
			t.drop = there && (!good || w.refused != "")
			t.build = !good && w.refused == ""
			if t.drop || t.build {
				todo = append(todo, t)
			}
		}
	}
	return todo, nil
}

func (s *Store) refuseSingle(ctx context.Context, ix query.Index, why string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE projection_single_indexes SET refused = $4 WHERE coll_group = $1 AND field = $2 AND group_scope = $3`,
		ix.Group, ix.Fields[0].Field, ix.GroupScope, why)
	return err
}

// tooLong reports whether err is Postgres refusing an index entry for its size.
func tooLong(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "54000"
}

// dropTooLong drops the index of generation gen that can't hold a document that the log
// has, so that it doesn't stop the projection. A declared one has failed then, which only
// happens if the document was written before the index was declared or by somebody who
// didn't know of it. It reports whether err was about such an index.
func (s *Store) dropTooLong(ctx context.Context, gen int, err error) (bool, error) {
	var pe *pgconn.PgError
	if !tooLong(err) || !errors.As(err, &pe) || pe.ConstraintName == "" {
		return false, nil
	}
	short, ok := strings.CutPrefix(pe.ConstraintName, Table(gen)+"_")
	if !ok {
		return false, nil
	}
	singles, err := s.singleIndexes(ctx)
	if err != nil {
		return false, err
	}
	drop := func() (bool, error) {
		_, err := s.Pool.Exec(ctx, `DROP INDEX IF EXISTS `+pgx.Identifier{pe.ConstraintName}.Sanitize())
		return err == nil, err
	}
	for _, ix := range singles {
		if ix.Name() == short {
			if err := s.refuseSingle(ctx, ix, refusedTooLong); err != nil {
				return false, err
			}
			return drop()
		}
	}
	var declared bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projection_indexes WHERE name = $1)`, short).Scan(&declared); err != nil || !declared {
		return false, err
	}
	if err := s.failIndex(ctx, gen, short, pe); err != nil {
		return false, err
	}
	return drop()
}

// singleIndexes are the single-field indexes that queries wanted, refused ones too.
func (s *Store) singleIndexes(ctx context.Context) ([]query.Index, error) {
	rows, err := s.Pool.Query(ctx, `SELECT coll_group, field, group_scope FROM projection_single_indexes`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (query.Index, error) {
		ix := query.Index{Fields: []query.Order{{Direction: "asc"}}}
		return ix, r.Scan(&ix.Group, &ix.Fields[0].Field, &ix.GroupScope)
	})
}

func (s *Store) singleNames(ctx context.Context) (map[string]bool, error) {
	ixs, err := s.singleIndexes(ctx)
	names := map[string]bool{}
	for _, ix := range ixs {
		names[ix.Name()] = true
	}
	return names, err
}
