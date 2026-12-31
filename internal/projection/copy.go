package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/nulchar"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// A copy is a generation that holds the database as it was at one time
// (issue #1249). Whoever asks for it builds it, not a Supervisor, which knows
// nothing of these two states but how to drop them. It has no durable
// consumer, doesn't follow the log, and can never go live.
const (
	StateCopying = "copying"
	StateCopy    = "copy"
)

// ErrEventsMissing means that a copy can't be right: an event before its time
// is in neither the archive nor the log.
var ErrEventsMissing = errors.New("events are missing")

// ErrCopyRunning means that a copy is being built, which may have read what is
// to be erased.
var ErrCopyRunning = errors.New("a copy of the database is being built")

// copyLock is held, shared, by whoever builds a copy, and alone by an erasure
// that removes documents from copies: a copy that has read a document before
// it was erased would otherwise write it after.
const copyLock = `hashtextextended(current_schema() || ':projection.copy', 0)`

// Copy builds a copy.
type Copy struct {
	JS    jetstream.JetStream
	Scope subject.Scope
	Store *Store
	// Shards is the database's shard count (0 or 1: not sharded).
	Shards int
	// At is the time of the copy: it holds what the log has before the first
	// event that is younger. AtSeq is instead the last event of a database with
	// one shard. An atomic batch is never split: one that begins in time counts.
	At    time.Time
	AtSeq uint64
	// Archive, if set, is where the log's older events are.
	Archive       archive.Store
	ArchivePrefix string
	// ErasedOK takes events that the log no longer has for those of erased
	// documents. Only right for a log that nothing has compacted.
	ErasedOK bool
	Logger   *slog.Logger

	maxBatch int           // default 2000
	built    func(gen int) // called before the copy is said to be complete (tests)
}

// Cut is where a copy ends in one stream.
type Cut struct {
	Shard int `json:"shard"`
	// Last is the last event in the copy, 0 if there is none, and LastTime its time.
	Last     uint64     `json:"last"`
	LastTime *time.Time `json:"lastTime,omitempty"`
	// Next is the first one after it, 0 if the log had no more, and NextTime its time.
	Next     uint64     `json:"next,omitempty"`
	NextTime *time.Time `json:"nextTime,omitempty"`
	Events   int        `json:"events"`
}

// Copied is a finished copy.
type Copied struct {
	Gen       int    `json:"generation"`
	Table     string `json:"table"`
	Documents int64  `json:"documents"`
	Cuts      []Cut  `json:"cuts"`
}

// Run builds the copy. If it fails, what there is of it is dropped.
func (c *Copy) Run(ctx context.Context) (Copied, error) {
	if c.At.IsZero() == (c.AtSeq == 0) {
		return Copied{}, errors.New("a copy needs a time or a sequence")
	}
	if c.At.After(time.Now()) {
		return Copied{}, errors.New("the time of the copy is still to come")
	}
	shards := []subject.Shard{{}}
	if c.Shards > 1 {
		if c.AtSeq > 0 {
			return Copied{}, errors.New("each shard has sequences of its own: a copy of a sharded database needs a time")
		}
		var err error
		if shards, err = c.Scope.Shards(c.Shards); err != nil {
			return Copied{}, err
		}
	}
	// The lock is the session's, so it goes with the connection, whatever happens.
	conn, err := pgx.ConnectConfig(ctx, c.Store.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return Copied{}, err
	}
	defer closeSoon(ctx, conn)
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock_shared(`+copyLock+`)`).Scan(&locked); err != nil {
		return Copied{}, fmt.Errorf("lock: %w", err)
	}
	if !locked {
		return Copied{}, errors.New("documents are being erased right now: try again in a moment")
	}
	// Postgres notices a closed connection a moment later only, and an erasure
	// right after this copy would still find the lock.
	defer unlockSoon(ctx, conn)
	gen, err := c.Store.NewGeneration(ctx, StateCopying, 0, nil)
	if err != nil {
		return Copied{}, err
	}
	done, err := c.fill(ctx, conn, gen, shards)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if derr := c.Store.dropCopy(cctx, gen); derr != nil {
			err = fmt.Errorf("%w (and generation %d is still there, drop it: %w)", err, gen, derr)
		}
		return Copied{}, err
	}
	return done, nil
}

func unlockSoon(ctx context.Context, conn *pgx.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, _ = conn.Exec(cctx, `SELECT pg_advisory_unlock_shared(`+copyLock+`)`)
}

func closeSoon(ctx context.Context, conn *pgx.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = conn.Close(cctx)
}

func (c *Copy) fill(ctx context.Context, conn *pgx.Conn, gen int, shards []subject.Shard) (Copied, error) {
	done := Copied{Gen: gen, Table: Table(gen)}
	for _, sh := range shards {
		m := &Materializer{JS: c.JS, Scope: c.Scope, Store: c.Store, Gen: gen, Shard: sh, db: conn}
		cut, err := c.replay(ctx, m)
		if err != nil {
			return done, fmt.Errorf("%s: %w", m.stream(), err)
		}
		cut.Shard = sh.K
		done.Cuts = append(done.Cuts, cut)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM `+Table(gen)+` WHERE NOT deleted`).Scan(&done.Documents); err != nil {
		return done, err
	}
	if c.built != nil {
		c.built(gen)
	}
	var at *time.Time
	if !c.At.IsZero() {
		at = &c.At
	}
	tag, err := conn.Exec(ctx, `UPDATE projection_generations SET state = $2, as_of = $3 WHERE gen = $1 AND state = $4`, gen, StateCopy, at, StateCopying)
	if err != nil {
		return done, err
	}
	if tag.RowsAffected() == 0 {
		return done, fmt.Errorf("generation %d was dropped meanwhile", gen)
	}
	return done, nil
}

// errCut ends the replay: the event is after the copy's time.
var errCut = errors.New("the copy ends here")

// replay applies one stream's events up to the cut.
func (c *Copy) replay(ctx context.Context, m *Materializer) (Cut, error) {
	log := c.Logger
	if log == nil {
		log = slog.Default()
	}
	most := c.maxBatch
	if most == 0 {
		most = 2000
	}
	var (
		cut  Cut
		b    batch
		n    int
		held int
		tx   string // the batch that the last event is part of
	)
	flush := func() error {
		if n == 0 {
			return nil
		}
		err := m.apply(ctx, &b, cut.Last)
		b, n, held = batch{}, 0, 0
		return err
	}
	err := c.events(ctx, m, func(seq uint64, subj string, raw []byte) error {
		if !strings.HasPrefix(subj, m.prefix()+".") || subject.IsRestoredMark(subj) {
			return nil // a transaction's read check, not a document event
		}
		var head struct {
			Time time.Time `json:"time"`
			TxID string    `json:"transactionid"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			// As the live projection does.
			log.ErrorContext(ctx, "projection copy: skipping event", "seq", seq, "subject", subj, "err", err)
			return nil
		}
		if late := c.AtSeq > 0 && seq > c.AtSeq || c.AtSeq == 0 && head.Time.After(c.At); late && (tx == "" || head.TxID != tx) {
			cut.Next, cut.NextTime = seq, &head.Time
			return errCut
		}
		if err := b.add(subj, raw, seq); err != nil {
			log.ErrorContext(ctx, "projection copy: skipping event", "seq", seq, "subject", subj, "err", err)
		}
		tx = head.TxID
		cut.Last, cut.LastTime = seq, &head.Time
		cut.Events, n, held = cut.Events+1, n+1, held+len(raw)
		if n >= most || held >= commitlog.MaxHeld {
			return flush()
		}
		return nil
	})
	if err != nil && !errors.Is(err, errCut) {
		return cut, err
	}
	return cut, flush()
}

// events calls fn with every message of m's stream, from the first one to the
// last one that it has when this begins, until fn returns an error.
func (c *Copy) events(ctx context.Context, m *Materializer, fn func(seq uint64, subj string, raw []byte) error) error {
	s, err := c.JS.Stream(ctx, m.stream())
	if err != nil {
		return err
	}
	next := uint64(1)
	if c.Archive != nil {
		segs, err := archive.Segments(ctx, c.Archive, c.ArchivePrefix, m.stream())
		if err != nil {
			return fmt.Errorf("list archive: %w", err)
		}
		if hw := archive.HighWater(segs); hw > 0 {
			if first := segs[0].First; first > 1 {
				return fmt.Errorf("%w: the archive begins at %d, so what was written before that isn't known", ErrEventsMissing, first)
			}
			// Everything that it holds is read from there: below its high water a
			// compacted stream has only each document's latest event.
			if err := archive.ReadFrom(ctx, c.Archive, c.ArchivePrefix, m.stream(), next, func(r archive.Record) error {
				if uint64(r.Seq) > hw {
					return archive.ErrStop
				}
				return fn(uint64(r.Seq), r.Subject, []byte(r.Event))
			}); err != nil {
				return err
			}
			next = hw + 1
		}
	}
	info, err := s.Info(ctx)
	if err != nil {
		return err
	}
	last := info.State.LastSeq
	if last < next {
		return nil
	}
	cons, err := c.JS.OrderedConsumer(ctx, m.stream(), jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: next})
	if err != nil {
		return err
	}
	it, err := cons.Messages(commitlog.PullAtMost(c.JS, 2000))
	if err != nil {
		return err
	}
	defer it.Stop()
	for info.State.Msgs > 0 && next <= last {
		wait, cancel := context.WithTimeout(ctx, 30*time.Second)
		msg, err := it.Next(jetstream.NextContext(wait))
		cancel()
		if err != nil {
			return fmt.Errorf("read the log at %d: %w", next, err)
		}
		md, err := msg.Metadata()
		if err != nil {
			return err
		}
		seq := md.Sequence.Stream
		// A restored log has unused sequences before its mark.
		if seq > next && !c.ErasedOK && !subject.IsRestoredMark(msg.Subject()) {
			return missing(next, seq-1, c.Archive != nil)
		}
		if seq > last {
			return nil
		}
		if err := fn(seq, msg.Subject(), msg.Data()); err != nil {
			return err
		}
		next = seq + 1
	}
	if next <= last && !c.ErasedOK {
		return missing(next, last, c.Archive != nil)
	}
	return nil
}

func missing(from, to uint64, archived bool) error {
	where := "the log no longer has them, and no archive was given"
	if archived {
		where = "neither the archive nor the log has them"
	}
	if from == to {
		return fmt.Errorf("%w: number %d. %s", ErrEventsMissing, from, strings.Replace(where, "them", "it", 1))
	}
	return fmt.Errorf("%w: numbers %d to %d. %s", ErrEventsMissing, from, to, where)
}

// dropCopy removes a copy, or what there is of one. No service works on it.
func (s *Store) dropCopy(ctx context.Context, gen int) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM projection_shard_applied WHERE gen = $1`, gen); err != nil {
		return err
	}
	return s.DropGeneration(ctx, gen)
}

// EraseFromCopies removes documents from every copy, since copies don't follow
// the log. Call it once their events are gone from the log and the archive: it
// fails with ErrCopyRunning while a copy is being built, which can have read
// them before.
func (s *Store) EraseFromCopies(ctx context.Context, paths []string) (int, error) {
	if len(paths) == 0 {
		return 0, nil
	}
	clean := make([]string, len(paths))
	for i, p := range paths {
		clean[i] = projectedPath(p)
	}
	n := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+copyLock+`)`).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return ErrCopyRunning
		}
		rows, err := tx.Query(ctx, `SELECT gen FROM projection_generations
			WHERE state = ANY($1) AND to_regclass('docs_g' || gen) IS NOT NULL`, []string{StateCopying, StateCopy})
		if err != nil {
			return err
		}
		gens, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil {
			return err
		}
		for _, g := range gens {
			tag, err := tx.Exec(ctx, `DELETE FROM `+Table(g)+` WHERE path = ANY($1)`, clean)
			if err != nil {
				return err
			}
			n += int(tag.RowsAffected())
		}
		return nil
	})
	return n, err
}

// projectedPath is a document's path as a generation has it.
func projectedPath(p string) string { return strings.ToValidUTF8(nulchar.Clean(p), "\uFFFD") }

// Selection is a collection (posts) or a document (posts/p1), and with Below
// everything under it too.
type Selection struct {
	Path  string
	Below bool
}

// How a document of a copy is different from the live one.
const (
	DiffChanged = "changed" // it is another one now
	DiffGone    = "gone"    // it is in the copy only
	DiffNew     = "new"     // it is in the live database only
)

// Difference is a document that is different in a copy and in the live
// generation.
type Difference struct {
	Path   string
	Change string
	// Data and Types are the copy's, as JSON. Nil for DiffNew.
	Data, Types json.RawMessage
	// LiveSeq is the live document's sequence, 0 if there is none.
	LiveSeq uint64
}

// Diff returns up to limit documents in sel that are different in the copy and
// in the live generation, in the order of their paths, from the first one
// after the path after. All of them without a selection.
func (s *Store) Diff(ctx context.Context, gen int, sel []Selection, after string, limit int) ([]Difference, error) {
	var state string
	if err := s.Pool.QueryRow(ctx, `SELECT state FROM projection_generations WHERE gen = $1`, gen).Scan(&state); errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("there is no generation %d", gen)
	} else if err != nil {
		return nil, err
	}
	if state != StateCopy {
		return nil, fmt.Errorf("generation %d isn't a finished copy: its state is %q", gen, state)
	}
	live, err := s.Live(ctx)
	if err != nil {
		return nil, err
	}
	var collections, documents, below []string
	for _, x := range sel {
		p := projectedPath(strings.Trim(x.Path, "/"))
		if p == "" {
			return nil, errors.New("an empty path")
		}
		if strings.Count(p, "/")%2 == 0 {
			collections = append(collections, p)
		} else {
			documents = append(documents, p)
		}
		if x.Below {
			below = append(below, p+"/")
		}
	}
	const side = `(SELECT path, data, types, seq FROM %s WHERE NOT deleted AND path COLLATE "C" > $1
		AND ($2 OR collection = ANY($3) OR path = ANY($4) OR EXISTS (SELECT 1 FROM unnest($5::text[]) p WHERE starts_with(path, p))))`
	rows, err := s.Pool.Query(ctx, `
		SELECT coalesce(c.path, l.path), c.path IS NOT NULL, c.data::text, c.types::text, l.seq
		FROM `+fmt.Sprintf(side, Table(gen))+` c FULL JOIN `+fmt.Sprintf(side, Table(live))+` l ON c.path = l.path
		WHERE c.path IS NULL OR l.path IS NULL OR c.data IS DISTINCT FROM l.data OR c.types IS DISTINCT FROM l.types
		ORDER BY coalesce(c.path, l.path) COLLATE "C" LIMIT $6`,
		after, len(sel) == 0, collections, documents, below, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Difference, error) {
		var d Difference
		var there bool
		var data, types *string
		var seq *int64
		if err := r.Scan(&d.Path, &there, &data, &types, &seq); err != nil {
			return d, err
		}
		switch {
		case !there:
			d.Change = DiffNew
		case seq == nil:
			d.Change = DiffGone
		default:
			d.Change = DiffChanged
		}
		if seq != nil {
			d.LiveSeq = uint64(*seq)
		}
		if data != nil {
			d.Data = json.RawMessage(*data)
		}
		if types != nil {
			d.Types = json.RawMessage(*types)
		}
		return d, nil
	})
}
