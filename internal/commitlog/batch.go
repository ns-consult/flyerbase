package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// MaxBatch is the most writes one batch may hold, as in Firestore. The
// JetStream server's own limit is 1000.
const MaxBatch = 500

// Write is one document event in a batch.
type Write struct {
	Path string
	// Expect is the document's current version (0: must not exist), or Any.
	Expect uint64
	Event  *event.Event
	// MsgID, if set, is the write's deduplication id instead of its event
	// id. A caller that derives it from an idempotency key can repeat a
	// batch whose outcome it does not know: if it committed, the repeat
	// returns the first commit's sequences and writes nothing (within the
	// stream's Duplicates window).
	MsgID string
}

func (w Write) msgID() string {
	if w.MsgID != "" {
		return w.MsgID
	}
	return w.Event.ID
}

// largeBatchWait is how much longer an attempt may take for each MiB.
const largeBatchWait = 100 * time.Millisecond

// ErrBatch wraps errors about a batch's shape.
var ErrBatch = errors.New("invalid batch")

// ErrRepeat is a batch refused because an earlier one committed with some
// of its message ids, but not all: the same request, when fewer of its
// writes changed their document. Nothing was written.
var ErrRepeat = errors.New("a batch with some of these message ids committed before")

// Read is a document a transaction read but does not write, at the version
// it saw (0: it did not exist).
type Read struct {
	Path    string
	Version uint64
}

// AppendBatch commits all writes or none, with JetStream atomic batch
// publish (NATS 2.12+). Each write's version precondition is checked by
// the server as part of the batch.
//
// Each read becomes a small read check message, ahead of the writes, that
// asserts the read document's last sequence with the
// Nats-Expected-Last-Subject-Sequence-Subject header. The server checks it
// inside the batch, so a transaction conflicts only if a document it read
// changed, not when anything else in the database did. A document that is
// written must not also be listed as a read: put its version in Expect.
//
// The writes get consecutive sequences after the read checks; AppendBatch
// returns them in order.
func (l *Log) AppendBatch(ctx context.Context, batchID string, writes []Write, reads []Read) ([]uint64, error) {
	return l.appendBatch(ctx, batchID, writes, reads, nil)
}

// appendBatch is AppendBatch, and AppendBatchAt if end is set.
func (l *Log) appendBatch(ctx context.Context, batchID string, writes []Write, reads []Read, end *uint64) ([]uint64, error) {
	if len(writes) == 0 || len(writes) > MaxBatch {
		return nil, fmt.Errorf("%w: %d writes, want 1 to %d", ErrBatch, len(writes), MaxBatch)
	}
	if len(writes)+len(reads) > 2*MaxBatch {
		return nil, fmt.Errorf("%w: %d writes and reads, want at most %d", ErrBatch, len(writes)+len(reads), 2*MaxBatch)
	}
	if len(batchID) > 64 {
		return nil, fmt.Errorf("%w: batch id longer than 64 bytes", ErrBatch)
	}
	msgs, err := l.batchMsgs(batchID, writes, reads)
	if err != nil {
		return nil, err
	}
	if end != nil {
		msgs[0].Header.Set(jetstream.ExpectedLastSeqHeader, strconv.FormatUint(*end, 10))
	}

	timeout, retries := l.Timeout, l.Retries
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	if retries == 0 {
		retries = 8
	}
	size := 0
	for _, m := range msgs {
		size += len(m.Data)
	}
	timeout += time.Duration(size>>20) * largeBatchWait
	if end == nil {
		l.waitHold(ctx)
	}
	var lastErr error
	busy, uncertain := 0, false
	for attempt := 0; attempt < retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, outcome(uncertain, stopped(lastErr, ctx.Err()))
			case <-time.After(time.Duration(min(100*attempt, 1000)) * time.Millisecond):
			}
		}
		last, err := l.sendBatch(ctx, msgs, timeout)
		if err == nil {
			// The writes are the batch's last messages.
			seqs := make([]uint64, len(writes))
			for i := range seqs {
				seqs[i] = last - uint64(len(writes)-1-i)
			}
			return seqs, nil
		}
		var apiErr *jetstream.APIError
		if errors.As(err, &apiErr) {
			// An unanswered earlier attempt may have committed; the retry
			// then trips over its own message ids or preconditions. If all
			// were refused, none did (see AppendKeyed).
			if uncertain {
				seqs, ok, err := l.batchLanded(ctx, writes)
				if err != nil {
					return nil, outcome(uncertain, err)
				}
				if ok {
					return seqs, nil
				}
			}
			if apiErr.ErrorCode == errCodeBatchDuplicate {
				// Every message id of this batch is in the stream: an earlier
				// attempt (or an earlier request with the same ids)
				// committed it.
				seqs, err := l.findBatch(ctx, writes)
				if errors.Is(err, ErrRepeat) {
					return nil, err
				}
				if err != nil {
					return nil, fmt.Errorf("%w: the batch committed before, but finding it failed: %w", ErrUnknownOutcome, err)
				}
				return seqs, nil
			}
			if apiErr.ErrorCode == errCodeBatchIncomplete {
				// The stream still had this batch open from an attempt whose
				// answer came too late, or lost part of it. It has dropped
				// it now, so the next attempt starts afresh. Attempts share
				// the batch's id for that: under one of its own, each would
				// leave a batch open that counts toward the most a stream
				// takes, until it times out.
				lastErr = ErrBusy
				continue
			}
			if isSubjectBusy(err) || apiErr.ErrorCode == errCodeBatchesInFlight {
				lastErr = ErrBusy
				if busy++; busy%maxBusyRetries == 0 {
					continue
				}
				if err := busyWait(ctx, busy); err != nil {
					return nil, outcome(uncertain, stopped(lastErr, err))
				}
				attempt--
				continue
			}
			if isWrongSeq(err) {
				if end != nil && movedPast(apiErr, *end) {
					return nil, ErrMoved
				}
				return nil, fmt.Errorf("%w: %s", ErrConflict, apiErr.Description)
			}
			if isFull(err) {
				return nil, outcome(uncertain, fmt.Errorf("%w: %w", ErrFull, err))
			}
			if lastErr = refusal(err); errors.Is(lastErr, ErrBusy) {
				continue
			}
			return nil, outcome(uncertain, err)
		}
		lastErr, uncertain = refusal(err), uncertain || !unsent(err)
	}
	return nil, outcome(uncertain, lastErr)
}

// errCodeBatchDuplicate is JetStream's answer to an atomic batch holding a
// message id that is already in the stream (within its Duplicates window).
// Nothing of the batch is written.
const errCodeBatchDuplicate = 10201

// JetStream's answers to a batch it did not take. Nothing of it is written.
const (
	// errCodeBatchIncomplete: its messages did not come one after another,
	// such as when a second attempt starts while the first is still open.
	errCodeBatchIncomplete = 10176
	// errCodeBatchesInFlight: the stream has as many batches open as it
	// takes at a time, which is 50 unless the server is set up otherwise.
	errCodeBatchesInFlight = 10210
)

// findBatch returns the sequences at which writes' message ids were stored,
// or ErrRepeat if only some of them were.
func (l *Log) findBatch(ctx context.Context, writes []Write) ([]uint64, error) {
	seqs := make([]uint64, len(writes))
	found := 0
	for i, w := range writes {
		subj, err := l.names().Document(w.Path)
		if err != nil {
			return nil, err
		}
		seq, ok, err := l.findMsgID(ctx, subj, w.msgID())
		if err != nil {
			return nil, err
		}
		if ok {
			seqs[i] = seq
			found++
		}
	}
	switch found {
	case len(writes):
		return seqs, nil
	case 0:
		return nil, errors.New("none of its messages were found")
	}
	return nil, ErrRepeat
}

// ReadChecks returns the read checks of the batch whose first write is at
// seq: the version of each document it relied on. They come right before
// it, after the last write of whatever was committed before.
func (l *Log) ReadChecks(ctx context.Context, seq uint64) (map[string]uint64, error) {
	out := map[string]uint64{}
	for seq--; seq > 0; seq-- {
		m, err := l.msgFromLeader(ctx, map[string]any{"seq": seq})
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		if m.Subject != l.names().ReadCheckPrefix() {
			break
		}
		var c readCheck
		if err := json.Unmarshal(m.Data, &c); err != nil {
			return nil, err
		}
		out[c.Path] = c.Version
	}
	return out, nil
}

// batchMsgs builds the messages of one batch: read checks first, then the
// writes, the last carrying the commit.
func (l *Log) batchMsgs(batchID string, writes []Write, reads []Read) ([]*nats.Msg, error) {
	msgs := make([]*nats.Msg, 0, len(reads)+len(writes))
	written := map[string]bool{}
	for _, w := range writes {
		if written[w.Path] {
			return nil, fmt.Errorf("%w: %s is written twice", ErrBatch, w.Path)
		}
		written[w.Path] = true
	}
	read := map[string]bool{}
	for i, r := range reads {
		if written[r.Path] {
			return nil, fmt.Errorf("%w: %s is both read and written; use its write's Expect", ErrBatch, r.Path)
		}
		if read[r.Path] {
			continue
		}
		read[r.Path] = true
		subj, err := l.names().Document(r.Path)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(readCheck{Batch: batchID, Path: r.Path, Version: r.Version})
		if err != nil {
			return nil, err
		}
		m := nats.NewMsg(l.names().ReadCheckPrefix())
		m.Data = body
		m.Header.Set(jetstream.MsgIDHeader, batchID+"-r"+strconv.Itoa(i))
		m.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(r.Version, 10))
		m.Header.Set(expectedLastSubjSeqSubjHeader, subj)
		msgs = append(msgs, m)
	}
	for _, w := range writes {
		subj, err := l.names().Document(w.Path)
		if err != nil {
			return nil, err
		}
		if err := w.Event.Validate(); err != nil {
			return nil, err
		}
		body, err := json.Marshal(w.Event)
		if err != nil {
			return nil, err
		}
		m := nats.NewMsg(subj)
		m.Data = body
		m.Header.Set(jetstream.MsgIDHeader, w.msgID())
		if w.Expect != Any {
			m.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(w.Expect, 10))
		}
		msgs = append(msgs, m)
	}
	for i, m := range msgs {
		m.Header.Set("Nats-Batch-Id", batchID)
		m.Header.Set("Nats-Batch-Sequence", strconv.Itoa(i+1))
		if i == len(msgs)-1 {
			m.Header.Set("Nats-Batch-Commit", "1")
		}
		if i >= len(reads) {
			if err := l.checkSize(writes[i-len(reads)].Path, m); err != nil {
				return nil, err
			}
		}
	}
	return msgs, nil
}

// expectedLastSubjSeqSubjHeader names the subject that
// Nats-Expected-Last-Subject-Sequence applies to, when it is not the
// message's own subject.
const expectedLastSubjSeqSubjHeader = "Nats-Expected-Last-Subject-Sequence-Subject"

// readCheck is the body of a read check message. Nothing consumes it; it
// makes the log say what a transaction relied on.
type readCheck struct {
	Batch   string `json:"batch"`
	Path    string `json:"path"`
	Version uint64 `json:"version"`
}

// batchAck is the server's answer to a batch commit.
type batchAck struct {
	Seq   uint64              `json:"seq"`
	Batch string              `json:"batch"`
	Count int                 `json:"count"`
	Error *jetstream.APIError `json:"error,omitempty"`
}

// sendBatch publishes one attempt. The first message and the commit go as
// requests, so the server can refuse a batch early and answer the commit;
// the rest are plain publishes.
func (l *Log) sendBatch(ctx context.Context, msgs []*nats.Msg, timeout time.Duration) (uint64, error) {
	nc := l.JS.Conn()
	for i, m := range msgs {
		if i > 0 && i < len(msgs)-1 {
			if err := nc.PublishMsg(m); err != nil {
				return 0, err
			}
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := nc.RequestMsgWithContext(rctx, m)
		cancel()
		if err != nil {
			return 0, err
		}
		if len(resp.Data) == 0 {
			continue // flow control ack for the first message
		}
		var ack batchAck
		if err := json.Unmarshal(resp.Data, &ack); err != nil {
			return 0, fmt.Errorf("batch ack: %w", err)
		}
		if ack.Error != nil {
			return 0, ack.Error
		}
		if i == len(msgs)-1 {
			if ack.Count != len(msgs) {
				return 0, fmt.Errorf("batch committed %d of %d messages", ack.Count, len(msgs))
			}
			return ack.Seq, nil
		}
	}
	return 0, errors.New("batch had no commit")
}

// batchLanded reports whether every write is the latest message on its
// subject, which means an earlier attempt committed the batch.
// An error means the check failed and the outcome is unknown.
func (l *Log) batchLanded(ctx context.Context, writes []Write) ([]uint64, bool, error) {
	seqs := make([]uint64, len(writes))
	for i, w := range writes {
		subj, err := l.names().Document(w.Path)
		if err != nil {
			return nil, false, err
		}
		seq, ok, err := l.landed(ctx, subj, w.msgID())
		if err != nil || !ok {
			return nil, false, err
		}
		seqs[i] = seq
	}
	return seqs, true, nil
}

// Head returns the stream's last sequence.
func (l *Log) Head(ctx context.Context) (uint64, error) {
	s, err := l.JS.Stream(ctx, l.names().Stream())
	if err != nil {
		return 0, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.LastSeq, nil
}
