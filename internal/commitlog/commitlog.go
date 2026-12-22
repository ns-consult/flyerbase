// Package commitlog appends document events to a database's commit log on
// JetStream with optimistic concurrency, as measured in the commit-path
// spike (spikes/commit-path).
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
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrConflict means the document changed since the version the writer read.
var ErrConflict = errors.New("document version conflict")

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
}

// names are the stream and subjects the log writes: the database's, or its
// shard's.
type names interface {
	Document(path string) (string, error)
	Stream() string
	ReadCheckPrefix() string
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
		Duplicates:         2 * time.Minute,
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
	_, err := l.JS.CreateOrUpdateStream(ctx, c)
	return err
}

// Append commits ev for the document at path, if the document's current
// version is expect (0 means it must not exist yet, Any skips the check).
// It returns the commit sequence, which is the document's new version.
// Retries reuse the event id, so a commit whose ack was lost is not doubled.
func (l *Log) Append(ctx context.Context, path string, expect uint64, ev *event.Event) (uint64, error) {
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
	opts := []jetstream.PublishOpt{jetstream.WithMsgID(ev.ID)}
	if expect != Any {
		opts = append(opts, jetstream.WithExpectLastSequencePerSubject(expect))
	}
	var lastErr error
	for attempt := range retries {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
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
			// Our own earlier attempt may have landed with its ack lost.
			if attempt > 0 {
				if seq, ok := l.landed(ctx, subj, ev.ID); ok {
					return seq, nil
				}
			}
			return 0, fmt.Errorf("%w: %s", ErrConflict, path)
		}
		lastErr = err
	}
	return 0, lastErr
}

func (l *Log) landed(ctx context.Context, subj, id string) (uint64, bool) {
	s, err := l.JS.Stream(ctx, l.names().Stream())
	if err != nil {
		return 0, false
	}
	m, err := s.GetLastMsgForSubject(ctx, subj)
	if err != nil || m.Header.Get(nats.MsgIdHdr) != id {
		return 0, false
	}
	return m.Sequence, true
}

// Version returns a document's current version from the log itself, 0 if it
// has never been written. It does not depend on the projection.
func (l *Log) Version(ctx context.Context, path string) (uint64, error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return 0, err
	}
	s, err := l.JS.Stream(ctx, l.names().Stream())
	if err != nil {
		return 0, err
	}
	m, err := s.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return m.Sequence, nil
}

// isWrongSeq matches both the stream-wide (10071) and the per-subject
// (10164) expected-sequence errors; we use the per-subject one.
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
func (l *Log) Current(ctx context.Context, path string) (ev *event.Event, version uint64, found bool, err error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return nil, 0, false, err
	}
	s, err := l.JS.Stream(ctx, l.names().Stream())
	if err != nil {
		return nil, 0, false, err
	}
	m, err := s.GetLastMsgForSubject(ctx, subj)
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
	return &e, m.Sequence, e.Type != event.DocumentDeleted, nil
}
