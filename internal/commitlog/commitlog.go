// Package commitlog appends document events to a database's commit log on
// JetStream with optimistic concurrency, as measured in the commit-path
// spike (spikes/commit-path).
package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/natsconn"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrConflict means the document changed since the version the writer read.
var ErrConflict = errors.New("document version conflict")

// ErrUnknownOutcome wraps a failed append that may still have committed:
// an attempt went unanswered (a timeout, a lost connection) and nothing
// after it settled whether it landed. A caller should read the document
// back before retrying anything that is not idempotent.
var ErrUnknownOutcome = errors.New("write outcome unknown")

// ErrBusy means the append was refused for as long as it was retried because
// the log could not take it: it was still busy with another write to the same
// document, as when the stream leader has lost its followers, or with as many
// batches as a stream takes at a time, or it had no leader. Nothing was
// written and nothing says the document changed, so it is not a conflict: the
// same append can be sent again.
var ErrBusy = errors.New("the commit log can't take the write now")

// ErrFull means JetStream refused the append because its storage is full:
// nothing was written. Writes work again once storage is freed (commit log
// compaction, a bigger volume); see docs/operations.md#a-full-commit-log.
var ErrFull = errors.New("commit log storage is full")

// isFull reports whether JetStream refused a publish for lack of storage.
func isFull(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == errCodeInsufficientResources || apiErr.ErrorCode == errCodeStorageExceeded)
}

// JetStream error codes for a server or account out of storage.
const (
	errCodeInsufficientResources jetstream.ErrorCode = 10023
	errCodeStorageExceeded       jetstream.ErrorCode = 10047
)

// answered reports whether the stream answered a publish with an error:
// that attempt was refused, so it did not commit.
func answered(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr)
}

// settled reports whether a failed publish certainly did not commit: it
// reached no stream, or the stream refused it.
func settled(err error) bool { return unsent(err) || answered(err) }

// unsent reports whether a failed publish certainly reached no stream.
func unsent(err error) bool {
	return errors.Is(err, nats.ErrNoResponders) || errors.Is(err, jetstream.ErrNoStreamResponse)
}

// refusal wraps a failed publish in ErrBusy if it certainly did not commit
// and the same one may be taken later: no server took it, JetStream is
// "temporarily unavailable" (503), or an earlier message with the same id is
// still being replicated. Any other error stands as it is.
func refusal(err error) error {
	var apiErr *jetstream.APIError
	if unsent(err) || errors.As(err, &apiErr) && !isFull(err) &&
		(apiErr.Code == http.StatusServiceUnavailable || apiErr.ErrorCode == errCodeDuplicateInProcess) {
		return fmt.Errorf("%w: %w", ErrBusy, err)
	}
	return err
}

// errCodeDuplicateInProcess is JetStream's answer to a message whose id is
// that of one it is still replicating.
const errCodeDuplicateInProcess jetstream.ErrorCode = 10158

// outcome wraps err in ErrUnknownOutcome when an earlier attempt went
// unanswered; otherwise nothing was written and err stands as it is.
func outcome(uncertain bool, err error) error {
	if uncertain && !errors.Is(err, ErrUnknownOutcome) {
		return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
	}
	return err
}

// Any disables the version check on an append.
const Any = ^uint64(0)

// Log is one database's commit log.
type Log struct {
	JS    jetstream.JetStream
	Scope subject.Scope
	// Timeout bounds each publish attempt; Retries bounds attempts. A leader
	// failover stalls appends for seconds, so retries outlast one election.
	Timeout time.Duration
	Retries int
	// Shard, when its N is above 1, makes this the log of one shard of a
	// sharded database (ADR-0013): its stream and subjects are the shard's,
	// and it refuses documents of other shards. Use NewSharded.
	Shard subject.Shard

	holds holds
}

// names are the stream and subjects the log writes: the database's, or its
// shard's.
type names interface {
	Document(path string) (string, error)
	Stream() string
	ReadCheckPrefix() string
	Hold() string
}

func (l *Log) names() names {
	if l.Shard.N > 1 {
		return l.Shard
	}
	return l.Scope
}

// StreamConfig is the commit log stream for a database.
func StreamConfig(s subject.Scope, replicas int) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:               s.Stream(),
		Subjects:           []string{s.Prefix() + ".>", s.ReadCheckPrefix()},
		Storage:            jetstream.FileStorage,
		Replicas:           replicas,
		Duplicates:         DedupeWindow,
		MaxMsgsPerSubject:  -1, // keep every version of every document
		AllowDirect:        true,
		AllowAtomicPublish: true, // batches and transactions
	}
}

// ShardStreamConfig is the commit log stream of one shard. With one shard
// it is StreamConfig.
func ShardStreamConfig(sh subject.Shard, replicas int) jetstream.StreamConfig {
	c := StreamConfig(sh.Scope, replicas)
	if sh.N > 1 {
		c.Name = sh.Stream()
		c.Subjects = []string{sh.Prefix() + ".>", sh.ReadCheckPrefix()}
	}
	return c
}

// Ensure creates or updates the stream.
func (l *Log) Ensure(ctx context.Context, replicas int) error {
	c := StreamConfig(l.Scope, replicas)
	if l.Shard.N > 1 {
		c = ShardStreamConfig(l.Shard, replicas)
	}
	return natsconn.AskAgain(ctx, "create the stream "+c.Name, func(ctx context.Context) error {
		_, err := l.JS.CreateOrUpdateStream(ctx, c)
		return err
	})
}

// Append commits ev for the document at path, if the document's current
// version is expect (0 means it must not exist yet, Any skips the check).
// It returns the commit sequence, which is the document's new version.
// Retries reuse the event id, so a commit whose ack was lost is not doubled.
func (l *Log) Append(ctx context.Context, path string, expect uint64, ev *event.Event) (uint64, error) {
	return l.AppendKeyed(ctx, path, expect, ev, ev.ID)
}

// AppendKeyed is Append with msgID as the deduplication id instead of the
// event's id. Repeating an append with the same msgID, even with another
// event, returns the sequence of the one that committed and writes nothing,
// within the stream's Duplicates window: a caller that derives msgID from
// an idempotency key can repeat a write whose outcome it does not know.
func (l *Log) AppendKeyed(ctx context.Context, path string, expect uint64, ev *event.Event, msgID string) (uint64, error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return 0, err
	}
	if err := ev.Validate(); err != nil {
		return 0, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return 0, err
	}
	timeout, retries := l.Timeout, l.Retries
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	if retries == 0 {
		retries = 8
	}
	m := nats.NewMsg(subj)
	m.Data = body
	m.Header.Set(jetstream.MsgIDHeader, msgID)
	if err := l.checkSize(path, m); err != nil {
		return 0, err
	}
	opts := []jetstream.PublishOpt{jetstream.WithMsgID(msgID)}
	if expect != Any {
		opts = append(opts, jetstream.WithExpectLastSequencePerSubject(expect))
	}
	l.waitHold(ctx)
	var lastErr error
	busy, uncertain := 0, false
	for attempt := 0; attempt < retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, outcome(uncertain, stopped(lastErr, ctx.Err()))
			case <-time.After(time.Duration(min(100*attempt, 1000)) * time.Millisecond):
			}
		}
		pctx, cancel := context.WithTimeout(ctx, timeout)
		ack, err := l.JS.Publish(pctx, subj, body, opts...)
		cancel()
		if err == nil {
			return ack.Sequence, nil
		}
		if isWrongSeq(err) {
			// An unanswered earlier attempt may have landed. If all were
			// refused, none did, and there is nothing to check: the check
			// asks the leader, which may not be able to answer.
			if uncertain {
				seq, ok, err := l.landed(ctx, subj, msgID)
				if err != nil {
					return 0, outcome(uncertain, err)
				}
				if ok {
					return seq, nil
				}
			}
			if isSubjectBusy(err) {
				lastErr = ErrBusy
				if busy++; busy%maxBusyRetries == 0 {
					continue // still busy: a failed attempt, with its longer wait
				}
				if err := busyWait(ctx, busy); err != nil {
					return 0, outcome(uncertain, stopped(lastErr, err))
				}
				attempt-- // a busy subject is not a failed attempt
				continue
			}
			return 0, fmt.Errorf("%w: %s", ErrConflict, path)
		}
		if isFull(err) {
			// Retrying won't free storage; say so now rather than after
			// every retry, and not as an unknown outcome.
			return 0, outcome(uncertain, fmt.Errorf("%w: %w", ErrFull, err))
		}
		if isTooLarge(err) {
			return 0, outcome(uncertain, fmt.Errorf("%w: %s: %w", ErrTooLarge, path, err))
		}
		lastErr, uncertain = refusal(err), uncertain || !settled(err)
	}
	return 0, outcome(uncertain, lastErr)
}

// stopped is the error of an append whose ctx ended between attempts: that
// it kept finding the document busy, if so, or ctx's. A busy one names ctx's
// error without wrapping it, since callers read that as an unknown outcome.
func stopped(last, ctxErr error) error {
	if errors.Is(last, ErrBusy) {
		return fmt.Errorf("%w (%s)", ErrBusy, ctxErr.Error())
	}
	return ctxErr
}

// maxBusyRetries is how often an append retries a subject that the cluster
// reports busy, a few milliseconds apart, before that counts as one failed
// attempt.
const maxBusyRetries = 30

// isSubjectBusy matches the error a clustered stream gives when another
// message to the same subject is still being replicated (10164, "wrong last
// sequence" with no sequence). The leader refuses expected-sequence checks
// on such a subject rather than check against a state about to change, and
// it can still refuse for a moment after the other message was
// acknowledged. Nothing was written, so retrying with the same expected
// version is safe: if the other message did change the document, the retry
// gets a real mismatch (10071), which is the conflict.
func isSubjectBusy(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode == 10164
}

func busyWait(ctx context.Context, n int) error {
	d := time.Duration(min(n, 5)) * time.Millisecond
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// An error means the check itself failed (the leader did not answer, or
// ctx ended), so whether the write landed is unknown: the caller must not
// report a conflict, which would tell the client a committed write failed.
func (l *Log) landed(ctx context.Context, subj, id string) (uint64, bool, error) {
	// Ask the leader: a follower may not have our write yet, and calling it
	// a conflict would tell the client a committed write failed.
	m, err := l.lastFromLeader(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("commitlog: checking whether %s landed: %w", subj, err)
	}
	if m.Header.Get(nats.MsgIdHdr) != id {
		return 0, false, nil
	}
	return m.Sequence, true, nil
}

// DedupeWindow is how long the stream remembers message ids. A write
// repeated with the same id within it is not written again; see AppendKeyed
// and Write.MsgID.
const DedupeWindow = 2 * time.Minute

// Committed looks among path's writes of the last DedupeWindow for the one
// with msgID (see AppendKeyed and Write.MsgID) and returns its sequence.
// Not found means it did not commit and, since a repeat with that id would
// now commit instead, cannot commit later unnoticed.
func (l *Log) Committed(ctx context.Context, path, msgID string) (uint64, bool, error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return 0, false, err
	}
	return l.findMsgID(ctx, subj, msgID)
}

// findMsgID looks for the message with msgID among subj's messages of the
// last DedupeWindow (and a margin), and returns its sequence. It walks the
// subject on the stream leader with message gets, which, unlike a
// consumer, leave nothing behind.
func (l *Log) findMsgID(ctx context.Context, subj, msgID string) (uint64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	since := time.Now().Add(-DedupeWindow - time.Minute).UTC()
	q := map[string]any{"start_time": since, "next_by_subj": subj}
	for range 10000 {
		m, err := l.msgFromLeader(ctx, q)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		if m.Header.Get(nats.MsgIdHdr) == msgID {
			return m.Sequence, true, nil
		}
		q = map[string]any{"seq": m.Sequence + 1, "next_by_subj": subj}
	}
	return 0, false, fmt.Errorf("more than 10000 writes to %s in %s", subj, DedupeWindow)
}

// Event reads the event committed at seq from the stream leader.
func (l *Log) Event(ctx context.Context, seq uint64) (*event.Event, error) {
	m, err := l.msgFromLeader(ctx, map[string]any{"seq": seq})
	if err != nil {
		return nil, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return nil, err
	}
	return &ev, nil
}

// lastFromLeader reads the last message on subj from the stream leader.
// The streams allow direct gets, which any replica answers, including one
// that is behind; the leader has every acknowledged write.
func (l *Log) lastFromLeader(ctx context.Context, subj string) (*jetstream.RawStreamMsg, error) {
	return l.msgFromLeader(ctx, map[string]any{"last_by_subj": subj})
}

// lastFromAny reads the last message on subj with a direct get, which any
// replica may answer, one that is behind too.
func (l *Log) lastFromAny(ctx context.Context, subj string) (*jetstream.RawStreamMsg, error) {
	var m *jetstream.RawStreamMsg
	err := l.read(ctx, func(ctx context.Context) error {
		s, err := l.JS.Stream(ctx, l.names().Stream())
		if err != nil {
			return err
		}
		m, err = s.GetLastMsgForSubject(ctx, subj)
		return err
	})
	return m, err
}

// read runs one read request with the log's per-attempt timeout, and tries
// again when an attempt times out: a lost reply (a cut connection, a dying
// server) would otherwise hold the caller until its own deadline. Reads
// change nothing, so repeating them is safe.
func (l *Log) read(ctx context.Context, f func(context.Context) error) error {
	timeout, retries := l.Timeout, l.Retries
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	if retries == 0 {
		retries = 8
	}
	var err error
	for attempt := range retries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(time.Duration(min(50*attempt, 500)) * time.Millisecond):
			}
		}
		actx, cancel := context.WithTimeout(ctx, timeout)
		err = f(actx)
		cancel()
		timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout) || errors.Is(err, nats.ErrNoResponders)
		if !timedOut || ctx.Err() != nil {
			return err
		}
	}
	return err
}

// msgFromLeader asks the stream leader for one message (a STREAM.MSG.GET
// request; direct gets may be answered by a replica that is behind).
func (l *Log) msgFromLeader(ctx context.Context, q map[string]any) (*jetstream.RawStreamMsg, error) {
	req, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	prefix := l.JS.Options().APIPrefix
	if prefix == "" {
		prefix = jetstream.DefaultAPIPrefix
	} else if !strings.HasSuffix(prefix, ".") {
		prefix += "."
	}
	var res *nats.Msg
	err = l.read(ctx, func(ctx context.Context) error {
		var err error
		res, err = l.JS.Conn().RequestWithContext(ctx, prefix+"STREAM.MSG.GET."+l.names().Stream(), req)
		return err
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Message *struct {
			Subject string    `json:"subject"`
			Seq     uint64    `json:"seq"`
			Header  []byte    `json:"hdrs"`
			Data    []byte    `json:"data"`
			Time    time.Time `json:"time"`
		} `json:"message"`
		Error *jetstream.APIError `json:"error"`
	}
	if err := json.Unmarshal(res.Data, &resp); err != nil {
		return nil, err
	}
	if resp.Error != nil {
		if resp.Error.ErrorCode == jetstream.JSErrCodeMessageNotFound {
			return nil, jetstream.ErrMsgNotFound
		}
		return nil, resp.Error
	}
	if resp.Message == nil {
		return nil, jetstream.ErrInvalidJetStreamResponse
	}
	m := &jetstream.RawStreamMsg{Subject: resp.Message.Subject, Sequence: resp.Message.Seq, Data: resp.Message.Data, Time: resp.Message.Time}
	if len(resp.Message.Header) > 0 {
		if m.Header, err = nats.DecodeHeadersMsg(resp.Message.Header); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Version returns a document's current version from the log itself, 0 if it
// has never been written. It does not depend on the projection.
func (l *Log) Version(ctx context.Context, path string) (uint64, error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return 0, err
	}
	m, err := l.lastFromAny(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return m.Sequence, nil
}

// isWrongSeq matches the expected-sequence errors: a real mismatch (10071,
// which carries the sequence found) and a clustered stream's refusal to
// check a subject with a message in flight (10164, see isSubjectBusy).
func isWrongSeq(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == 10164)
}

// FormatSeq renders a sequence for the envelope's sequence attribute.
func FormatSeq(seq uint64) string { return strconv.FormatUint(seq, 10) }

// Current returns the latest event for a document straight from the log,
// with its version. found is false if the document was never written or its
// latest event is a delete. Writes read through here rather than the
// projection, so a lagging projection never causes a stale read-modify-write.
//
// Any replica may answer, so on a replicated log the result can trail the
// latest acknowledged write by a moment (a follower catching up). That is
// safe as the precondition of an append, which the leader checks, but not as
// proof that a document is still at a version: use Latest for that.
func (l *Log) Current(ctx context.Context, path string) (ev *event.Event, version uint64, found bool, err error) {
	return l.current(ctx, path, false)
}

// Latest is Current answered by the stream leader: it reflects every write
// acknowledged before it was called (linearizable), at the cost of a
// request the leader must serve.
func (l *Log) Latest(ctx context.Context, path string) (ev *event.Event, version uint64, found bool, err error) {
	return l.current(ctx, path, true)
}

func (l *Log) current(ctx context.Context, path string, leader bool) (ev *event.Event, version uint64, found bool, err error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return nil, 0, false, err
	}
	var m *jetstream.RawStreamMsg
	if leader {
		m, err = l.lastFromLeader(ctx, subj)
	} else {
		m, err = l.lastFromAny(ctx, subj)
	}
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	var e event.Event
	if err := json.Unmarshal(m.Data, &e); err != nil {
		return nil, 0, false, err
	}
	e.Sequence = FormatSeq(m.Sequence)
	return &e, m.Sequence, !event.Removes(e.Type), nil
}
