package dataapi

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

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
	Reads  []ReadVersion `json:"reads,omitempty"`
	Writes []BatchWrite  `json:"writes"`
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
// writes' version preconditions. Any other read is protected by requiring
// that the database's log has not moved at all since the reads were
// checked; that is strict, so under concurrent writes such transactions
// fail more often, and clients retry them, as with Firestore. Reads with no
// writes are only checked; see check.
func (a *API) Commit(ctx context.Context, p Principal, req CommitRequest) (_ CommitResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.commit")
	defer func() { endSpan(span, err) }()
	if len(req.Writes) == 0 && len(req.Reads) > 0 {
		return a.check(ctx, p, req.Reads)
	}
	// A batch with no reads and no ifVersion asked for no precondition. The
	// versions it is appended against are the ones it read to build the
	// events, so a concurrent writer can make it conflict: build it again.
	unconditional := len(req.Reads) == 0
	for _, w := range req.Writes {
		unconditional = unconditional && w.IfVersion == nil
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

func (a *API) commitOnce(ctx context.Context, p Principal, req CommitRequest, unconditional bool) (CommitResult, error) {
	for attempt := 0; ; attempt++ {
		res, err := a.commit(ctx, p, req, attempt > 0)
		if unconditional && errors.Is(err, ErrConflict) && ctx.Err() != nil {
			// Out of time to rebuild: a timeout, not a conflict. The
			// conflicted batch wrote nothing.
			return res, fmt.Errorf("%w: the batch's documents kept changing under concurrent writes: %w", ErrNotCommitted, ctx.Err())
		}
		if !unconditional || !errors.Is(err, ErrConflict) || attempt >= unconditionalRetries {
			return res, err
		}
	}
}

// unconditionalRetries bounds how often a write with no precondition is
// rebuilt after a concurrent write moved its document.
const unconditionalRetries = 20

// commit is one attempt at Commit; latest makes a retry read the written
// documents from the log's leader.
func (a *API) commit(ctx context.Context, p Principal, req CommitRequest, latest bool) (CommitResult, error) {
	if len(req.Writes) == 0 || len(req.Writes) > commitlog.MaxBatch {
		return CommitResult{}, fmt.Errorf("%w: a batch holds 1 to %d writes", ErrBadInput, commitlog.MaxBatch)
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
	for i, r := range others {
		v, ok := a.logSeq(r.Path, r.Version)
		if !ok {
			return CommitResult{}, fmt.Errorf("%w: %s changed since it was read at version %d", errCrossShardRead, r.Path, r.Version)
		}
		if v == 0 {
			// Read as missing: a deleted document is missing too, at the
			// delete's version, so check against that.
			l, err := a.log(r.Path)
			if err != nil {
				return CommitResult{}, err
			}
			_, cur, exists, err := l.Latest(ctx, r.Path)
			if err != nil {
				return CommitResult{}, err
			}
			if !exists {
				v = cur
			}
		}
		reads[i] = commitlog.Read{Path: r.Path, Version: v}
	}

	txID, at := event.NewID(), writeTime()
	writes := make([]commitlog.Write, len(req.Writes))
	revs := make([]string, len(req.Writes))
	results := make([][]any, len(req.Writes))
	for i, w := range req.Writes {
		op, err := batchOp(w, expect[i])
		if err != nil {
			return CommitResult{}, err
		}
		op.latest, op.at = latest, at
		pw, err := a.prepare(ctx, p, w.Path, op)
		if err != nil {
			return CommitResult{}, fmt.Errorf("write %d (%s): %w", i, w.Path, err)
		}
		pw.ev.TransactionID = txID
		pw.ev.TransactionSize = len(req.Writes)
		writes[i] = commitlog.Write{Path: w.Path, Expect: pw.version, Event: pw.ev}
		if req.IdempotencyKey != "" {
			writes[i].MsgID = keyedMsgID(p, req.IdempotencyKey, i)
		}
		revs[i] = pw.revision
		results[i] = pw.results
	}
	seqs, err := a.appendBatch(ctx, txID, writes, reads)
	if errors.Is(err, commitlog.ErrBatch) || errors.Is(err, commitlog.ErrCrossShard) {
		return CommitResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if errors.Is(err, ErrConflict) && len(req.Reads) > 0 {
		// The log says only that a precondition failed: name the read that
		// moved and its version now, for the client's retry.
		if vc := a.movedRead(ctx, req.Reads); vc != nil {
			return CommitResult{}, vc
		}
	}
	if err != nil {
		return CommitResult{}, err
	}
	if req.IdempotencyKey != "" {
		// A repeat of a commit that committed gets the first one's
		// sequences back from the log, not a new commit.
		l, err := a.log(writes[0].Path)
		if err != nil {
			return CommitResult{}, err
		}
		seq, _ := a.logSeq(writes[0].Path, seqs[0])
		stored, err := l.Event(ctx, seq)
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
	out := CommitResult{TransactionID: txID, Writes: make([]WriteResult, len(writes))}
	for i, w := range writes {
		out.Writes[i] = WriteResult{Path: w.Path, Version: seqs[i], EventID: w.Event.ID, Revision: revs[i], UpdateTime: w.Event.Time, TransformResults: results[i]}
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("flyerbase.transaction_id", txID), attribute.Int("flyerbase.writes", len(writes)))
	return out, nil
}

// check commits a transaction that only read: it fails with ErrConflict if
// any document it read has changed since, checked against the log, not the
// projection. A read-only transaction thus sees the latest state, as a
// writing one does, rather than a consistent but possibly old one.
//
// Each read is checked on its own, but versions only grow: when the last
// check passes, every document was still at its read version at the time
// of the first check, which is when the transaction took effect. A read of
// an existing document must be allowed by the get rule, as the read was.
func (a *API) check(ctx context.Context, p Principal, reads []ReadVersion) (CommitResult, error) {
	if len(reads) > commitlog.MaxBatch {
		return CommitResult{}, fmt.Errorf("%w: a transaction reads at most %d documents", ErrBadInput, commitlog.MaxBatch)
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
		l, err := a.log(r.Path)
		if err != nil {
			return CommitResult{}, err
		}
		// From the leader: a follower's answer can trail a write the client
		// already saw acknowledged, and confirming a version that was
		// overwritten would make the transaction lie.
		cur, seq, exists, err := l.Latest(ctx, r.Path)
		if err != nil {
			return CommitResult{}, err
		}
		version := a.apiVersion(r.Path, seq)
		if exists {
			dd, err := cur.Document()
			if err != nil {
				return CommitResult{}, err
			}
			if err := a.authorize(ctx, p, "get", r.Path, dd.New, nil); err != nil {
				return CommitResult{}, err
			}
		}
		// A read of a missing document saw version 0; a deleted one is
		// missing too, at the delete's version.
		if (r.Version == 0 && exists) || (r.Version != 0 && (!exists || version != r.Version)) {
			return CommitResult{}, versionConflict(r.Path, version, "%s changed since it was read at version %d", r.Path, r.Version)
		}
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
	for _, r := range reads {
		l, err := a.log(r.Path)
		if err != nil {
			return nil
		}
		_, seq, exists, err := l.Latest(ctx, r.Path)
		if err != nil {
			return nil
		}
		version := a.apiVersion(r.Path, seq)
		if (r.Version == 0 && exists) || (r.Version != 0 && (!exists || version != r.Version)) {
			return versionConflict(r.Path, version, "%s changed since it was read at version %d", r.Path, r.Version)
		}
	}
	return nil
}

// storedCommit returns the result of the commit that an earlier attempt
// with req's key made, if there was one; otherwise err, which the attempt
// failed with. As the batch was atomic, its first write tells.
func (a *API) storedCommit(ctx context.Context, p Principal, req CommitRequest, err error) (CommitResult, bool, error) {
	first := req.Writes[0]
	l, lerr := a.log(first.Path)
	if lerr != nil {
		return CommitResult{}, false, err
	}
	r, ok, err := a.settled(ctx, l, first.Path, keyedMsgID(p, req.IdempotencyKey, 0), first.Transforms, err)
	if !ok {
		return CommitResult{}, false, err
	}
	out := CommitResult{Writes: make([]WriteResult, len(req.Writes))}
	out.Writes[0] = r
	for i := 1; i < len(req.Writes); i++ {
		w := req.Writes[i]
		l, lerr := a.log(w.Path)
		if lerr != nil {
			return CommitResult{}, false, lerr
		}
		seq, found, ferr := l.Committed(ctx, w.Path, keyedMsgID(p, req.IdempotencyKey, i))
		if ferr != nil {
			return CommitResult{}, false, fmt.Errorf("%w: looking up write %d of a committed batch: %w", ErrUnknownOutcome, i, ferr)
		}
		if !found {
			return CommitResult{}, false, fmt.Errorf("%w: write %d of a committed batch not found", ErrUnknownOutcome, i)
		}
		if out.Writes[i], err = a.storedResult(ctx, l, w.Path, seq, w.Transforms); err != nil {
			return CommitResult{}, false, fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
	}
	if ev, err := l.Event(ctx, mustSeq(a, first.Path, r.Version)); err == nil {
		out.TransactionID = ev.TransactionID
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("flyerbase.idempotent_repeat", true))
	return out, true, nil
}

func mustSeq(a *API, path string, v uint64) uint64 {
	seq, _ := a.logSeq(path, v)
	return seq
}
