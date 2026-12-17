package dataapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.opentelemetry.io/otel/attribute"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
)

// BatchWrite is one write in a batch or transaction.
type BatchWrite struct {
	// Op is create, set, update or delete.
	Op         string         `json:"op"`
	Path       string         `json:"path"`
	Data       map[string]any `json:"data,omitempty"`
	UpdateMask []string       `json:"updateMask,omitempty"`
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
// fail more often, and clients retry them, as with Firestore.
func (a *API) Commit(ctx context.Context, p Principal, req CommitRequest) (_ CommitResult, err error) {
	ctx, span := tracer.Start(ctx, "dataapi.commit")
	defer func() { endSpan(span, err) }()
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
	streamAt := commitlog.Any
	if len(others) > 0 {
		if streamAt, err = a.Log.Head(ctx); err != nil {
			return CommitResult{}, err
		}
		for _, r := range others {
			v, err := a.Log.Version(ctx, r.Path)
			if err != nil {
				return CommitResult{}, err
			}
			if v != r.Version {
				return CommitResult{}, fmt.Errorf("%w: %s changed since it was read (now %d, read at %d)", ErrConflict, r.Path, v, r.Version)
			}
		}
	}

	txID := event.NewID()
	writes := make([]commitlog.Write, len(req.Writes))
	revs := make([]string, len(req.Writes))
	for i, w := range req.Writes {
		op, err := batchOp(w, expect[i])
		if err != nil {
			return CommitResult{}, err
		}
		pw, err := a.prepare(ctx, p, w.Path, op)
		if err != nil {
			return CommitResult{}, fmt.Errorf("write %d (%s): %w", i, w.Path, err)
		}
		pw.ev.TransactionID = txID
		pw.ev.TransactionSize = len(req.Writes)
		writes[i] = commitlog.Write{Path: w.Path, Expect: pw.version, Event: pw.ev}
		revs[i] = pw.revision
	}
	seqs, err := a.Log.AppendBatch(ctx, txID, writes, streamAt)
	if errors.Is(err, commitlog.ErrBatch) {
		return CommitResult{}, fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	if err != nil {
		return CommitResult{}, err
	}
	out := CommitResult{TransactionID: txID, Writes: make([]WriteResult, len(writes))}
	for i, w := range writes {
		out.Writes[i] = WriteResult{Path: w.Path, Version: seqs[i], EventID: w.Event.ID, Revision: revs[i]}
	}
	span.SetAttributes(attribute.String("flyerbase.transaction_id", txID), attribute.Int("flyerbase.writes", len(writes)))
	return out, nil
}

func batchOp(w BatchWrite, expect uint64) (writeOp, error) {
	switch w.Op {
	case "create":
		if expect != commitlog.Any && expect != 0 {
			return writeOp{}, fmt.Errorf("%w: create of %s with version %d", ErrBadInput, w.Path, expect)
		}
		return writeOp{kind: event.DocumentCreated, data: w.Data, expect: 0}, nil
	case "set":
		return writeOp{kind: "set", data: w.Data, expect: expect}, nil
	case "update":
		mask := w.UpdateMask
		if len(mask) == 0 {
			mask = slices.Sorted(maps.Keys(w.Data))
		}
		return writeOp{kind: event.DocumentUpdated, data: w.Data, mask: mask, expect: expect}, nil
	case "delete":
		return writeOp{kind: event.DocumentDeleted, expect: expect}, nil
	}
	return writeOp{}, fmt.Errorf("%w: op %q", ErrBadInput, w.Op)
}
