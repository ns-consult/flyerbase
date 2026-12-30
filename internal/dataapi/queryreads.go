package dataapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
)

// QueryRead is a query that a transaction read, or an aggregation over one.
// The transaction commits only if no write since changed the result: one that
// created, changed or removed a document that is in it now, or was. That also
// holds for a result without documents, which no ReadVersion can stand for.
//
// Nothing holds other writers back. The commit looks through what the log has
// since the query's position, for a document that matches the query, and then
// appends its batch right after what it looked at (commitlog.AppendBatchAt). If
// another write came between, it looks at that one too and appends again.
type QueryRead struct {
	// Query is the query as it was asked, a page of it with its cursor.
	query.Query
	// ReadAt, and on a sharded database Positions, are from its result.
	ReadAt    uint64   `json:"readAt"`
	Positions []uint64 `json:"positions,omitempty"`
	// Until is the result's NextCursor, if the transaction asked for no
	// further page: what comes after it isn't part of what it read.
	Until string `json:"until,omitempty"`
	// Whole is what the query was asked with (QueryRequest.Whole).
	Whole *WholeQuery `json:"whole,omitempty"`
}

const (
	// maxQueryReads is the most queries that a transaction may have read.
	maxQueryReads = 100
	// maxQueryChanges is the most writes that a commit looks at for its
	// queries, one request to the log each. With more, the transaction has
	// been open for long beside busy collections, and must run again.
	maxQueryChanges = 2000
	// maxFollow bounds how often a batch is appended again after another
	// write came between. Each time has the same chance, whatever is written.
	maxFollow = 200
	// followAlone is how many times it goes without asking other writers to
	// wait for it (commitlog.Log.Hold).
	followAlone = 5
)

// resultChanged is an ErrConflict about a query of the transaction.
type resultChanged struct{ error }

func (r resultChanged) Unwrap() error { return r.error }

// queryRead is a QueryRead made ready.
type queryRead struct {
	q     query.Query
	until string
	whole *WholeQuery
	// seen is, for each shard, how far the query's result is known to hold.
	seen []uint64
}

func (a *API) queryReads(rs []QueryRead) ([]*queryRead, error) {
	if len(rs) > maxQueryReads {
		return nil, fmt.Errorf("%w: a transaction reads at most %d queries", ErrBadInput, maxQueryReads)
	}
	out := make([]*queryRead, len(rs))
	for i, r := range rs {
		qr := &queryRead{until: r.Until, whole: r.Whole}
		// An aggregation's limit may be above a page's.
		r.Limit = min(r.Limit, query.MaxLimit)
		var err error
		if qr.q, err = r.Normalize(); err == nil && r.Until != "" {
			_, err = query.DecodeCursor(r.Until)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: query %d: %w", ErrBadInput, i, err)
		}
		n := a.shards()
		switch {
		case len(r.Positions) == n:
			qr.seen = append(qr.seen, r.Positions...)
		case len(r.Positions) > 0:
			return nil, fmt.Errorf("%w: query %d has %d positions, and the database has %d shards", ErrBadInput, i, len(r.Positions), n)
		default:
			for range n {
				qr.seen = append(qr.seen, r.ReadAt/uint64(n))
			}
		}
		out[i] = qr
	}
	return out, nil
}

// documents says where in the log the query's documents are.
func (r *queryRead) documents() commitlog.Documents {
	if r.q.IsGroup() {
		return commitlog.Documents{Under: r.q.Parent}
	}
	return commitlog.Documents{Collection: r.q.Collection}
}

// shard is the one shard that holds all the documents that the query may read,
// which are then below one top-level document. ok is false if there is none.
func (a *API) shard(r *queryRead) (k int, ok bool) {
	if a.Shards == nil {
		return 0, true
	}
	below := r.q.Collection + "/x"
	if r.q.IsGroup() {
		below = r.q.Parent + "/x/x"
	}
	if strings.Count(below, "/") < 3 {
		return 0, false
	}
	k, err := a.Shards.OneShard([]string{below})
	return k, err == nil
}

func (a *API) shardLog(k int) *commitlog.Log {
	if a.Shards == nil {
		return a.Log
	}
	return a.Shards.Logs[k]
}

// queriesHold checks each query's result up to the end of every shard's log.
func (a *API) queriesHold(ctx context.Context, p Principal, rs []*queryRead) error {
	left := maxQueryChanges
	for k := range a.shards() {
		var on []*queryRead
		for _, r := range rs {
			if one, ok := a.shard(r); !ok || one == k {
				on = append(on, r)
			}
		}
		if len(on) == 0 {
			continue
		}
		end, err := a.shardLog(k).LastFromLeader(ctx)
		if err != nil {
			return err
		}
		if err := a.holdUpTo(ctx, p, on, k, end, &left); err != nil {
			return err
		}
	}
	return nil
}

// appendAfterChecks is appendBatch for a transaction that read queries, or more
// documents than the batch has room to check. All of them, too, must be in the
// batch's shard.
func (a *API) appendAfterChecks(ctx context.Context, p Principal, txID string, writes []commitlog.Write, reads, more []commitlog.Read, rs []*queryRead) ([]uint64, error) {
	k := 0
	if a.Shards != nil {
		paths := make([]string, 0, len(writes)+len(reads)+len(more))
		for _, w := range writes {
			paths = append(paths, w.Path)
		}
		for _, r := range reads {
			paths = append(paths, r.Path)
		}
		for _, r := range more {
			paths = append(paths, r.Path)
		}
		var err error
		if k, err = a.Shards.OneShard(paths); err != nil {
			return nil, err
		}
	}
	for _, r := range rs {
		if one, ok := a.shard(r); !ok || one != k {
			return nil, fmt.Errorf("%w: a transaction that writes may only query below the top-level document that it writes to", commitlog.ErrCrossShard)
		}
	}
	l, left := a.shardLog(k), maxQueryChanges
	docs := &docReads{reads: more}
	var hold time.Duration // the last one asked for
	var held time.Time
	defer func() {
		if hold > 0 {
			l.Hold(0)
		}
	}()
	for try := range maxFollow {
		if try >= followAlone && time.Since(held) > 2*hold {
			hold = min(max(2*hold, 25*time.Millisecond), 100*time.Millisecond)
			held = time.Now()
			l.Hold(hold)
		}
		end, err := l.LastFromLeader(ctx)
		if err != nil {
			return nil, err
		}
		if err := a.docsHoldUpTo(ctx, l, docs, end, &left); err != nil {
			return nil, err
		}
		if err := a.holdUpTo(ctx, p, rs, k, end, &left); err != nil {
			return nil, err
		}
		seqs, err := l.AppendBatchAt(ctx, txID, writes, reads, end)
		if errors.Is(err, commitlog.ErrMoved) {
			continue
		}
		if err != nil || a.Shards == nil {
			return seqs, err
		}
		for i, seq := range seqs {
			seqs[i] = commitlog.Version{Shard: k, Seq: seq}.Encode(a.shards())
		}
		return seqs, nil
	}
	return nil, resultChanged{fmt.Errorf("%w: other writes kept coming between; run the transaction again", ErrConflict)}
}

// docReads are the documents of a transaction that are checked before its batch.
type docReads struct {
	reads []commitlog.Read
	paths map[string]bool
	seen  uint64 // how far in the log they are known to hold
}

// docsHoldUpTo fails with a conflict if one of the documents was written after
// it was read, and up to sequence end. The first time it asks for each document,
// and then only for what else was written since: end moves with each try.
func (a *API) docsHoldUpTo(ctx context.Context, l *commitlog.Log, d *docReads, end uint64, left *int) error {
	if len(d.reads) == 0 {
		return nil
	}
	conflict := func(ctx context.Context, path string, seq uint64) error {
		// It may have changed again since. The client's next try reads it at
		// this version or later.
		if _, last, _, err := l.Latest(ctx, path); err == nil {
			seq = last
		}
		return resultChanged{versionConflict(path, a.apiVersion(path, seq), "%s changed since the transaction read it", path)}
	}
	if d.paths == nil {
		paths := make(map[string]bool, len(d.reads))
		for _, r := range d.reads {
			paths[r.Path] = true
		}
		err := each(ctx, d.reads, func(ctx context.Context, _ int, r commitlog.Read) error {
			if r.Version > end {
				return resultChanged{fmt.Errorf("%w: %s was read at a version that the log doesn't have", ErrConflict, r.Path)}
			}
			seq, err := l.ChangedSince(ctx, r.Path, r.Version, end)
			if err == nil && seq > 0 {
				err = conflict(ctx, r.Path, seq)
			}
			return err
		})
		if err != nil {
			return err
		}
		d.paths, d.seen = paths, end
	}
	for d.seen < end {
		c, found, err := l.NextChange(ctx, commitlog.Documents{}, d.seen, end)
		if err != nil {
			return err
		}
		if !found {
			d.seen = end
			break
		}
		if d.paths[c.Path] {
			return conflict(ctx, c.Path, c.Seq)
		}
		if *left--; *left < 0 {
			return resultChanged{fmt.Errorf("%w: too much was written since the transaction's documents were checked; run it again", ErrConflict)}
		}
		d.seen = c.Seq
	}
	return nil
}

// holdUpTo fails with a conflict if a write to shard k after what is known, and
// up to sequence end, changed one of the queries' results. left counts down the
// writes that it may look at.
func (a *API) holdUpTo(ctx context.Context, p Principal, rs []*queryRead, k int, end uint64, left *int) error {
	for _, r := range rs {
		if r.seen[k] > end {
			// The log was replaced by one that doesn't go as far.
			return resultChanged{fmt.Errorf("%w: a query was read at a position that the log doesn't have", ErrConflict)}
		}
		for r.seen[k] < end {
			c, found, err := a.shardLog(k).NextChange(ctx, r.documents(), r.seen[k], end)
			if err != nil {
				return err
			}
			if !found {
				r.seen[k] = end
				break
			}
			changes, err := a.changes(ctx, p, r, c)
			if err != nil {
				return err
			}
			if changes && c.Event.Type == event.DocumentErased {
				return resultChanged{fmt.Errorf("%w: a document was erased where a query read", ErrConflict)}
			}
			if changes {
				return resultChanged{versionConflict(c.Path, a.apiVersion(c.Path, c.Seq), "%s changed a query's result since it was read", c.Path)}
			}
			if *left--; *left < 0 {
				return resultChanged{fmt.Errorf("%w: too much was written beside a query since it was read; run the transaction again", ErrConflict)}
			}
			r.seen[k] = c.Seq
		}
	}
	return nil
}

// changes reports whether a write may have changed the query's result: whether
// the document was in it before, or is now. The caller only learns of documents
// that the rules let it list, as they were all that its result had.
func (a *API) changes(ctx context.Context, p Principal, r *queryRead, c commitlog.Change) (bool, error) {
	if !r.q.Scope(c.Path) {
		return false, nil
	}
	if c.Event.Type == event.DocumentErased {
		return true, nil // it no longer says what the document was
	}
	dd, err := c.Event.Document()
	if err != nil {
		return false, err
	}
	var docs []projection.Doc
	for _, d := range []projection.Doc{{Path: c.Path, Data: dd.Old}, {Path: c.Path, Data: dd.New, Types: dd.Types}} {
		if d.Data == nil {
			continue
		}
		in, err := r.has(d)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrBadInput, err)
		}
		if in {
			docs = append(docs, d)
		}
	}
	if len(docs) == 0 {
		return false, nil
	}
	// The rules saw the query's limit, or for an aggregation without one
	// nothing. Without whole the transaction doesn't say which it was.
	asked := []map[string]any{{"limit": r.q.Limit}, nil}
	if w := r.whole; w != nil {
		asked = []map[string]any{{}}
		ruleQuery{limit: w.Limit, offset: w.Offset}.into(asked[0])
	}
	for _, rctx := range asked {
		may, err := a.mayList(ctx, p, r.q.CollectionGroup, docs, rctx)
		if err != nil {
			return false, err
		}
		for _, ok := range may {
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}

// has reports whether d belongs to what the query read.
func (r *queryRead) has(d projection.Doc) (bool, error) {
	doc := query.Document{Path: d.Path, Data: d.Data, Types: d.Types}
	if !query.Match(r.q, doc) && (d.Types != nil || !spelled(d.Data)) {
		return false, nil
	}
	return query.InWindow(r.q, doc, r.until)
}

// spelled reports whether a value could be a NaN or an infinity. An event's old
// document has no types to tell such a one from the text that spells it.
func spelled(v any) bool {
	switch v := v.(type) {
	case string:
		_, ok := query.ParseDouble(v)
		return ok
	case []any:
		for _, e := range v {
			if spelled(e) {
				return true
			}
		}
	case map[string]any:
		for _, e := range v {
			if spelled(e) {
				return true
			}
		}
	}
	return false
}
