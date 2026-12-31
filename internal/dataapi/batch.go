package dataapi

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
)

// BatchWrite is one write in a batch or transaction.
type BatchWrite struct {
	// Op is create, set, update, merge or delete. Merge writes the fields
	// in UpdateMask (default: every leaf of Data) and creates the document
	// if it does not exist.
	Op         string         `json:"op"`
	Path       string         `json:"path"`
	Data       map[string]any `json:"data,omitempty"`
	UpdateMask []string       `json:"updateMask,omitempty"`
	// Transforms change fields from their value at commit (create, set,
	// update and merge).
	Transforms []Transform `json:"transforms,omitempty"`
	// Types names the Firestore types of values in Data that are not
	// plain JSON (ADR-0016). A create or set replaces the document's map;
	// an update or merge replaces the entries its mask touches.
	Types map[string]string `json:"types,omitempty"`
	// IfVersion, when set, must match the document's current version
	// (0: the document must not exist).
	IfVersion *uint64 `json:"ifVersion,omitempty"`
	// IfUpdateTime, when set, must be the document's update time, which no two
	// of its versions share.
	IfUpdateTime *time.Time `json:"ifUpdateTime,omitempty"`
}

// ReadVersion is a document a transaction read, at the version it saw
// (0: it did not exist).
type ReadVersion struct {
	Path    string `json:"path"`
	Version uint64 `json:"version"`
}

// CommitRequest is a batch of writes, optionally with the reads of a
// transaction that must still be current when the writes commit.
type CommitRequest struct {
	Reads []ReadVersion `json:"reads,omitempty"`
	// Queries are the queries of a transaction, whose results must still be
	// the same.
	Queries []QueryRead  `json:"queries,omitempty"`
	Writes  []BatchWrite `json:"writes"`
	// IdempotencyKey makes a repeat of this commit safe; see
	// HeaderIdempotencyKey.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

// CommitResult lists each write's result, in request order.
type CommitResult struct {
	TransactionID string        `json:"transactionId"`
	Writes        []WriteResult `json:"writes"`
}

// Commit applies every write or none. Each write is authorized as it would
// be on its own, against the document's current state in the log, and the
// log checks every write's version atomically.
//
// Reads make it a transaction: the commit fails with ErrConflict if any of
// them has changed. Reads of documents that are also written become those
// writes' version preconditions. The log checks every other read inside the
// batch, against its document's last sequence. It has room for so many, and the
// rest are checked as queries are. Reads with no writes are only
// checked; see check. Queries are reads too; see QueryRead.
//
// A document that is written without a precondition makes no conflict: if it
// moves before the batch commits, the batch is built again; see commitOnce.
func (a *API) Commit(ctx context.Context, p Principal, req CommitRequest) (_ CommitResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.commit")
	defer func() { endSpan(span, err) }()
	if len(req.Writes) == 0 && len(req.Reads)+len(req.Queries) > 0 {
		return a.check(ctx, p, req.Reads, req.Queries)
	}
	// A batch with no reads and no ifVersion asked for no precondition.
	unconditional := len(req.Reads)+len(req.Queries) == 0
	for _, w := range req.Writes {
		unconditional = unconditional && w.IfVersion == nil && w.IfUpdateTime == nil
	}
	if req.IdempotencyKey == "" {
		req.IdempotencyKey = keyFrom(ctx)
	}
	if err := checkKey(p, req.IdempotencyKey); err != nil {
		return CommitResult{}, err
	}
	if req.IdempotencyKey != "" {
		res, err := a.commitOnce(ctx, p, req, unconditional)
		if err != nil && len(req.Writes) > 0 {
			// It may have failed only because an earlier attempt with the
			// key committed: its preconditions and rules now see that.
			// A failed lookup comes back as ErrUnknownOutcome; else err.
			r, ok, serr := a.storedCommit(ctx, p, req, err)
			if ok || (errors.Is(serr, ErrUnknownOutcome) && !errors.Is(err, ErrUnknownOutcome)) {
				return r, serr
			}
		}
		return res, err
	}
	return a.commitOnce(ctx, p, req, unconditional)
}

// commitOnce commits a batch, and builds it again when a concurrent write moved
// one of its documents meanwhile. The versions that it is appended against are
// the ones that it read to build the events. So a document that the client set
// no precondition on makes no conflict, and one that it did set one on is named.
func (a *API) commitOnce(ctx context.Context, p Principal, req CommitRequest, unconditional bool) (CommitResult, error) {
	for attempt := 0; ; attempt++ {
		res, err := a.commit(ctx, p, req, attempt > 0)
		if errors.Is(err, errNeedsBatch) {
			ctx = withWholeBatch(ctx, true)
			res, err = a.commit(ctx, p, req, attempt > 0)
		}
		if !errors.As(err, new(movedMeanwhile)) {
			return res, err
		}
		if rebuildWait(ctx, attempt) {
			continue
		}
		if unconditional {
			// Out of time or tries: the client set no precondition, so this
			// isn't a conflict. The refused batch wrote nothing.
			return res, notCommitted(ctx, "the batch's documents kept changing under concurrent writes")
		}
		return res, err
	}
}

// rebuilds bounds how often a write is built again after a concurrent write
// moved its document.
const rebuilds = 20

// rebuildWait waits before a write is built again after its attempt'th try,
// and reports whether it should be: not after too many, or when ctx is done.
//
// The first time it doesn't wait: another write came first, and that one is
// done. A document that has moved again by then is either much written, or
// the log has just changed its leader and refuses a version that its own read
// still gives, until it has caught up. Both need time, up to about 2 seconds
// in all. The waits vary so that writers of one document don't go on meeting.
func rebuildWait(ctx context.Context, attempt int) bool {
	if ctx.Err() != nil || attempt >= rebuilds {
		return false
	}
	if attempt == 0 {
		return true
	}
	d := min(time.Millisecond<<attempt, 200*time.Millisecond)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d/2 + rand.N(d/2)):
		return true
	}
}

// notCommitted is the error of a write that was built again until its time or
// its tries were up.
func notCommitted(ctx context.Context, what string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNotCommitted, what, err)
	}
	return fmt.Errorf("%w: %s", ErrNotCommitted, what)
}

// MaxReads is the most documents that a transaction may read. Firestore has no
// such number, only a limit on size and time.
const MaxReads = 10_000

// checksAtOnce is how many of a transaction's reads are checked side by side.
const checksAtOnce = 16

// each calls fn for every item, some at once, and returns the error of one of
// the first that failed. After an error it doesn't start more.
func each[T any](parent context.Context, items []T, fn func(ctx context.Context, i int, item T) error) error {
	g, ctx := errgroup.WithContext(parent)
	g.SetLimit(checksAtOnce)
	for i, item := range items {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error { return fn(ctx, i, item) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	return parent.Err() // it may have stopped before the last item
}

// movedMeanwhile is an ErrConflict from the log: a document moved after the
// batch had read it, and before it committed. The log doesn't say which.
type movedMeanwhile struct{ error }

func (m movedMeanwhile) Unwrap() error { return m.error }

// commit is one attempt at Commit; latest makes a retry read the written
// documents from the log's leader.
func (a *API) commit(ctx context.Context, p Principal, req CommitRequest, latest bool) (CommitResult, error) {
	if len(req.Writes) == 0 || len(req.Writes) > commitlog.MaxBatch {
		return CommitResult{}, fmt.Errorf("%w: a batch holds 1 to %d writes", ErrBadInput, commitlog.MaxBatch)
	}
	if len(req.Reads) > MaxReads {
		return CommitResult{}, fmt.Errorf("%w: a transaction reads at most %d documents", ErrBadInput, MaxReads)
	}
	queries, err := a.queryReads(req.Queries)
	if err != nil {
		return CommitResult{}, err
	}
	written := map[string]int{}
	for i, w := range req.Writes {
		if err := checkDocPath(w.Path); err != nil {
			return CommitResult{}, err
		}
		if _, dup := written[w.Path]; dup {
			return CommitResult{}, fmt.Errorf("%w: %s is written twice", ErrBadInput, w.Path)
		}
		written[w.Path] = i
	}

	// Fold reads of written documents into the writes' preconditions.
	expect := make([]uint64, len(req.Writes))
	for i, w := range req.Writes {
		expect[i] = commitlog.Any
		if w.IfVersion != nil {
			expect[i] = *w.IfVersion
		}
	}
	var others []ReadVersion
	for _, r := range req.Reads {
		if err := checkDocPath(r.Path); err != nil {
			return CommitResult{}, err
		}
		i, ok := written[r.Path]
		if !ok {
			others = append(others, r)
			continue
		}
		if expect[i] != commitlog.Any && expect[i] != r.Version {
			return CommitResult{}, fmt.Errorf("%w: %s read at %d but written with ifVersion %d", ErrBadInput, r.Path, r.Version, expect[i])
		}
		expect[i] = r.Version
	}
	reads := make([]commitlog.Read, len(others))
	err = each(ctx, others, func(ctx context.Context, i int, r ReadVersion) error {
		v, ok := a.logSeq(r.Path, r.Version)
		if !ok {
			return fmt.Errorf("%w: %s changed since it was read at version %d", errCrossShardRead, r.Path, r.Version)
		}
		if v == 0 {
			// Read as missing: a deleted document is missing too, at the
			// delete's version, so check against that.
			l, err := a.log(r.Path)
			if err != nil {
				return err
			}
			_, cur, exists, err := l.Latest(ctx, r.Path)
			if err != nil {
				return err
			}
			if !exists {
				v = cur
			}
		}
		reads[i] = commitlog.Read{Path: r.Path, Version: v}
		return nil
	})
	if err != nil {
		return CommitResult{}, err
	}
	// The batch has room for some of them. The others are checked before it.
	var more []commitlog.Read
	if n := commitlog.MaxBatch; len(reads) > n {
		reads, more = reads[:n:n], reads[n:]
	}

	txID, at := event.NewID(), a.writeTime()
	whole, _ := ctx.Value(wholeBatchKey{}).(bool)
	whole = whole || a.Firestore != nil && a.current().Firestore.UsesAfter()
	ctx = withWholeBatch(ctx, whole)
	if whole {
		// getAfter() and existsAfter() see the whole batch, whatever its
		// order: work out every write before the rules see the first.
		after := make(map[string]map[string]any, len(req.Writes))
		afterTypes := make(map[string]map[string]string, len(req.Writes))
		for i, w := range req.Writes {
			// prepare may change the write's data in place (a set over a
			// stored document does its transforms there), so the dry run
			// gets a copy, or the real one would do them twice.
			w.Data = deepCopyMap(w.Data)
			op, err := batchOp(w, expect[i])
			if err != nil {
				return CommitResult{}, err
			}
			op.latest, op.at, op.ifUpdateTime, op.dry = latest, at, w.IfUpdateTime, true
			pw, err := a.prepare(ctx, p, w.Path, op)
			if err != nil {
				return CommitResult{}, fmt.Errorf("write %d (%s): %w", i, w.Path, err)
			}
			after[w.Path] = pw.next
			afterTypes[w.Path] = pw.nextTypes
		}
		ctx = withAfterTypes(withAfter(ctx, after), afterTypes)
	}
	pws := make([]prepared, len(req.Writes))
	seqs := make([]uint64, len(req.Writes)) // API versions
	var writes []commitlog.Write            // the writes that change something
	var logged []int                        // and their places in req.Writes
	var missing []string                    // what a delete doesn't find
	for i, w := range req.Writes {
		if a.Manifests != nil {
			w.Data = deepCopyMap(w.Data) // the batch may have to be begun again: errNeedsBatch
		}
		op, err := batchOp(w, expect[i])
		if err != nil {
			return CommitResult{}, err
		}
		op.latest, op.at, op.ifUpdateTime, op.rulesFirst = latest, at, w.IfUpdateTime, true
		pw, err := a.prepare(ctx, p, w.Path, op)
		if op.kind == event.DocumentDeleted && errors.Is(err, ErrNotFound) {
			missing = append(missing, w.Path)
			continue
		}
		if err != nil {
			return CommitResult{}, fmt.Errorf("write %d (%s): %w", i, w.Path, err)
		}
		pws[i] = pw
		if pw.same {
			// Not written, but the batch commits only if it still holds.
			reads = append(reads, commitlog.Read{Path: w.Path, Version: pw.version})
			seqs[i] = a.apiVersion(w.Path, pw.version)
			continue
		}
		cw := commitlog.Write{Path: w.Path, Expect: pw.version, Event: pw.ev}
		if req.IdempotencyKey != "" {
			cw.MsgID = keyedMsgID(p, req.IdempotencyKey, i)
		}
		writes, logged = append(writes, cw), append(logged, i)
	}
	for _, w := range writes {
		w.Event.TransactionID = txID
		w.Event.TransactionSize = len(writes)
	}
	if req.IdempotencyKey != "" && len(writes) < len(req.Writes) {
		// A write may change nothing because an earlier attempt committed.
		// Then the others must not be written again either.
		if r, ok, err := a.storedCommit(ctx, p, req, errRepeat); ok || !errors.Is(err, errRepeat) {
			return r, err
		}
	}
	if len(missing) > 0 {
		return CommitResult{}, &MissingError{Paths: missing}
	}
	if len(writes) == 0 {
		txID = "" // the log has no trace of it
		if err = a.unchanged(ctx, append(reads, more...)); err == nil {
			err = a.queriesHold(ctx, p, queries)
		}
	} else {
		var vs []uint64
		if len(queries)+len(more) == 0 {
			vs, err = a.appendBatch(ctx, txID, writes, reads)
		} else {
			vs, err = a.appendAfterChecks(ctx, p, txID, writes, reads, more, queries)
		}
		for k, v := range vs {
			seqs[logged[k]] = v
		}
	}
	if errors.Is(err, commitlog.ErrBatch) || errors.Is(err, commitlog.ErrCrossShard) {
		return CommitResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if errors.As(err, new(resultChanged)) {
		return CommitResult{}, err
	}
	if errors.Is(err, ErrConflict) {
		// The log says only that a precondition failed: name the read that
		// moved and its version now, for the client's retry.
		if vc := a.movedRead(ctx, req.Reads); vc != nil {
			return CommitResult{}, vc
		}
		return CommitResult{}, movedMeanwhile{err}
	}
	if err != nil {
		return CommitResult{}, err
	}
	if req.IdempotencyKey != "" && len(writes) > 0 {
		// A repeat of a commit that committed gets the first one's
		// sequences back from the log, not a new commit.
		l, err := a.log(writes[0].Path)
		if err != nil {
			return CommitResult{}, err
		}
		stored, err := l.Event(ctx, mustSeq(a, writes[0].Path, seqs[logged[0]]))
		if err != nil {
			return CommitResult{}, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		if stored.ID != writes[0].Event.ID {
			r, ok, err := a.storedCommit(ctx, p, req, errRepeat)
			if !ok {
				return CommitResult{}, fmt.Errorf("%w: the log returned another commit's sequence, which could not be read back: %w", ErrUnknownOutcome, err)
			}
			return r, nil
		}
	}
	out := CommitResult{TransactionID: txID, Writes: make([]WriteResult, len(pws))}
	for i, pw := range pws {
		out.Writes[i] = WriteResult{Path: pw.path, Version: seqs[i], EventID: pw.ev.ID, Revision: pw.revision, UpdateTime: pw.ev.Time, TransformResults: pw.results}
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("flyerbase.transaction_id", txID), attribute.Int("flyerbase.writes", len(writes)))
	return out, nil
}

// unchanged commits a batch in which no write changes anything: there is
// nothing to append, only versions to check. Like any batch, it must stay
// in one shard.
func (a *API) unchanged(ctx context.Context, reads []commitlog.Read) error {
	if a.Shards != nil {
		paths := make([]string, len(reads))
		for i, r := range reads {
			paths[i] = r.Path
		}
		if _, err := a.Shards.OneShard(paths); err != nil {
			return err
		}
	}
	return a.unmoved(ctx, reads)
}

// check commits a transaction that only read: it fails with ErrConflict if
// any document it read has changed since, checked against the log, not the
// projection. A read-only transaction thus sees the latest state, as a
// writing one does, rather than a consistent but possibly old one.
//
// Each read is checked on its own, but versions only grow: when all have
// passed, every document was still at its read version when the checks
// began, which is when the transaction took effect. A read of
// an existing document must be allowed by the get rule, as the read was.
//
// Each query's result must also hold up to the end of the log, as it is once
// the documents have been checked. So it held then too.
func (a *API) check(ctx context.Context, p Principal, reads []ReadVersion, queries []QueryRead) (CommitResult, error) {
	qs, err := a.queryReads(queries)
	if err != nil {
		return CommitResult{}, err
	}
	if len(reads) > MaxReads {
		return CommitResult{}, fmt.Errorf("%w: a transaction reads at most %d documents", ErrBadInput, MaxReads)
	}
	for _, r := range reads {
		if err := checkDocPath(r.Path); err != nil {
			return CommitResult{}, err
		}
	}
	seen := map[string]bool{}
	for _, r := range reads {
		if seen[r.Path] {
			return CommitResult{}, fmt.Errorf("%w: %s is read twice", ErrBadInput, r.Path)
		}
		seen[r.Path] = true
	}
	err = each(ctx, reads, func(ctx context.Context, _ int, r ReadVersion) error {
		l, err := a.log(r.Path)
		if err != nil {
			return err
		}
		// From the leader: a follower's answer can trail a write the client
		// already saw acknowledged, and confirming a version that was
		// overwritten would make the transaction lie.
		cur, seq, exists, err := l.Latest(ctx, r.Path)
		if err != nil {
			return err
		}
		version := a.apiVersion(r.Path, seq)
		if exists {
			dd, err := cur.Document()
			if err != nil {
				return err
			}
			if err := a.authorize(withDocTypes(ctx, dd.Types, nil), p, "get", r.Path, dd.New, nil); err != nil {
				return err
			}
		}
		// A read of a missing document saw version 0; a deleted one is
		// missing too, at the delete's version.
		if (r.Version == 0 && exists) || (r.Version != 0 && (!exists || version != r.Version)) {
			return versionConflict(r.Path, version, "%s changed since it was read at version %d", r.Path, r.Version)
		}
		return nil
	})
	if err != nil {
		return CommitResult{}, err
	}
	if err := a.queriesHold(ctx, p, qs); err != nil {
		return CommitResult{}, err
	}
	return CommitResult{Writes: []WriteResult{}}, nil
}

func batchOp(w BatchWrite, expect uint64) (writeOp, error) {
	switch w.Op {
	case "create":
		if expect != commitlog.Any && expect != 0 {
			return writeOp{}, fmt.Errorf("%w: create of %s with version %d", ErrBadInput, w.Path, expect)
		}
		return writeOp{kind: event.DocumentCreated, data: w.Data, transforms: w.Transforms, types: w.Types, expect: 0}, nil
	case "set":
		return writeOp{kind: "set", data: w.Data, transforms: w.Transforms, types: w.Types, expect: expect}, nil
	case "update":
		mask := w.UpdateMask
		if len(mask) == 0 && len(w.Transforms) == 0 {
			mask = topFields(w.Data)
		}
		return writeOp{kind: event.DocumentUpdated, data: w.Data, mask: mask, transforms: w.Transforms, types: w.Types, expect: expect}, nil
	case opMerge:
		mask := w.UpdateMask
		if len(mask) == 0 {
			mask = leafPaths(w.Data)
		}
		return writeOp{kind: opMerge, data: w.Data, mask: mask, transforms: w.Transforms, types: w.Types, expect: expect}, nil
	case "delete":
		if len(w.Transforms) > 0 {
			return writeOp{}, fmt.Errorf("%w: a delete takes no transforms", ErrBadInput)
		}
		if len(w.Types) > 0 {
			return writeOp{}, fmt.Errorf("%w: a delete takes no types", ErrBadInput)
		}
		return writeOp{kind: event.DocumentDeleted, expect: expect}, nil
	}
	return writeOp{}, fmt.Errorf("%w: op %q", ErrBadInput, w.Op)
}

// movedRead finds a transaction read whose document is no longer at the
// version read, for a conflict the log reported without naming it.
func (a *API) movedRead(ctx context.Context, reads []ReadVersion) error {
	err := each(ctx, reads, func(ctx context.Context, _ int, r ReadVersion) error {
		l, err := a.log(r.Path)
		if err != nil {
			return err
		}
		_, seq, exists, err := l.Latest(ctx, r.Path)
		if err != nil {
			return err
		}
		version := a.apiVersion(r.Path, seq)
		if (r.Version == 0 && exists) || (r.Version != 0 && (!exists || version != r.Version)) {
			return versionConflict(r.Path, version, "%s changed since it was read at version %d", r.Path, r.Version)
		}
		return nil
	})
	if errors.Is(err, ErrConflict) {
		return err
	}
	return nil
}

// storedCommit returns the result of the commit that an earlier attempt
// with req's key made, if there was one; otherwise err, which the attempt
// failed with. As the batch was atomic, any of its writes in the log tells.
// The others changed nothing then, and the batch's read checks have the
// versions their documents were at.
func (a *API) storedCommit(ctx context.Context, p Principal, req CommitRequest, err error) (CommitResult, bool, error) {
	unknown := func(err error) (CommitResult, bool, error) {
		return CommitResult{}, false, fmt.Errorf("%w: reading back a committed batch: %w", ErrUnknownOutcome, err)
	}
	seqs := make([]uint64, len(req.Writes))
	first := -1
	for i, w := range req.Writes {
		l, lerr := a.log(w.Path)
		if lerr != nil {
			return CommitResult{}, false, err
		}
		seq, ok, cerr := committed(ctx, l, w.Path, keyedMsgID(p, req.IdempotencyKey, i), err)
		if errors.Is(cerr, ErrUnknownOutcome) || errors.Is(cerr, ErrBadInput) {
			return CommitResult{}, false, cerr
		}
		if ok && first < 0 {
			first = i
		}
		seqs[i] = seq
	}
	if first < 0 {
		return CommitResult{}, false, err
	}
	l, err := a.log(req.Writes[first].Path)
	if err != nil {
		return unknown(err)
	}
	ev, err := l.Event(ctx, seqs[first])
	if err != nil {
		return unknown(err)
	}
	var at map[string]uint64
	if slices.Contains(seqs, 0) {
		if at, err = l.ReadChecks(ctx, seqs[first]); err != nil {
			return unknown(err)
		}
	}
	out := CommitResult{TransactionID: ev.TransactionID, Writes: make([]WriteResult, len(req.Writes))}
	for i, w := range req.Writes {
		seq := seqs[i]
		if seq == 0 {
			if seq = at[w.Path]; seq == 0 {
				return unknown(fmt.Errorf("write %d not found", i))
			}
		}
		r, err := a.storedResult(ctx, l, w.Path, seq, w.Transforms)
		if seqs[i] == 0 && errors.Is(err, jetstream.ErrMsgNotFound) {
			// The document moved on and the log dropped the version it was at.
			r, err = WriteResult{Path: w.Path, Version: a.apiVersion(w.Path, seq)}, nil
		}
		if err != nil {
			return unknown(err)
		}
		out.Writes[i] = r
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("flyerbase.idempotent_repeat", true))
	return out, true, nil
}

func mustSeq(a *API, path string, v uint64) uint64 {
	seq, _ := a.logSeq(path, v)
	return seq
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCopyMap(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopyValue(e)
		}
		return out
	}
	return v
}
