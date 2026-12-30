package archive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// Compactor bounds a commit log stream by its number of live documents
// rather than by time (issue #275). Below a floor it removes every event of
// a document except the document's latest, and every transaction read
// check. A document's latest event stays even when it is a delete, as a
// tombstone, so the log still answers Log.Current and the per-subject
// version check exactly as before: writes never see a compacted document as
// missing, and versions never go back.
//
// The floor is the lowest of:
//   - one past the archive's high water, so every removed event is in the
//     archive and replay and rebuilds read it from there;
//   - the oldest event a durable consumer has not acknowledged, so the
//     projection, functions and indexes never miss an event;
//   - the first event younger than Keep, so the hot stream always holds
//     full history for that long (realtime catch-up, replay of recent
//     traffic).
//
// Run one per stream, next to its archiver.
type Compactor struct {
	JS     jetstream.JetStream
	Scope  subject.Scope
	Shard  subject.Shard
	Store  Store
	Prefix string
	// Keep is how long full history stays in the stream (default 7 days).
	Keep time.Duration
	// Interval is the time between passes (default 10 minutes).
	Interval time.Duration
	Logger   *slog.Logger
	// Now, if set, replaces time.Now (tests).
	Now func() time.Time

	// done is the floor of the last pass: every document with an event
	// below it has only its latest event there. Not kept across restarts,
	// so the first pass walks the stream from its first event.
	done uint64
}

var (
	meter           = otel.Meter("github.com/ns-consult/flyerbase/archive")
	compactedSeq, _ = meter.Int64Gauge("flyerbase.commitlog.compacted_sequence",
		metric.WithDescription("Commit log sequence below which only each document's latest event is kept"))
	compactedEvents, _ = meter.Int64Counter("flyerbase.commitlog.compacted_events",
		metric.WithDescription("Commit log events removed by compaction"))
)

// Stream is the stream this compactor bounds.
func (c *Compactor) Stream() string {
	if c.Shard.N > 1 {
		return c.Shard.Stream()
	}
	return c.Scope.Stream()
}

func (c *Compactor) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

// Run compacts every Interval until ctx is done.
func (c *Compactor) Run(ctx context.Context) error {
	every := c.Interval
	if every == 0 {
		every = 10 * time.Minute
	}
	for {
		if _, err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.logger().ErrorContext(ctx, "compaction pass failed", "stream", c.Stream(), "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

// Result says what one pass did.
type Result struct {
	// Floor is the sequence below which the stream is now compacted.
	Floor uint64
	// Removed is the number of events the pass removed.
	Removed uint64
	// PinnedBy names the durable consumer that held the floor down, if
	// one did.
	PinnedBy string
}

// Pass compacts once.
func (c *Compactor) Pass(ctx context.Context) (Result, error) {
	stream := c.Stream()
	s, err := c.JS.Stream(ctx, stream)
	if err != nil {
		return Result{}, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return Result{}, err
	}
	floor, pinned, err := c.floor(ctx, s, info.State)
	if err != nil {
		return Result{}, err
	}
	res := Result{Floor: max(floor, c.done), PinnedBy: pinned}
	attrs := metric.WithAttributes(attribute.String("stream", stream))
	from := max(c.done, info.State.FirstSeq)
	if floor <= from {
		compactedSeq.Record(ctx, int64(res.Floor), attrs)
		return res, nil
	}
	before := info.State.Msgs
	if err := c.compact(ctx, s, from, floor); err != nil {
		return res, err
	}
	c.done = floor
	after, err := s.Info(ctx)
	if err != nil {
		return res, err
	}
	if after.State.Msgs < before {
		res.Removed = before - after.State.Msgs
	}
	compactedSeq.Record(ctx, int64(floor), attrs)
	compactedEvents.Add(ctx, int64(res.Removed), attrs)
	c.logger().InfoContext(ctx, "commit log compacted", "stream", stream, "floor", floor, "removed", res.Removed,
		"pinnedBy", pinned)
	return res, nil
}

// floor is the sequence below which this pass may compact, and the durable
// consumer that limits it, if one does.
func (c *Compactor) floor(ctx context.Context, s jetstream.Stream, st jetstream.StreamState) (uint64, string, error) {
	segs, err := Segments(ctx, c.Store, c.Prefix, c.Stream())
	if err != nil {
		return 0, "", fmt.Errorf("list archive: %w", err)
	}
	floor := HighWater(segs) + 1
	pinned := ""
	cl := s.ListConsumers(ctx)
	for ci := range cl.Info() {
		if ci.Config.Durable == "" || (ci.NumPending == 0 && ci.NumAckPending == 0) {
			// Ordered and other ephemeral consumers, and durables that
			// have handled every event, hold nothing back.
			continue
		}
		if f := ci.AckFloor.Stream + 1; f < floor {
			floor, pinned = f, ci.Name
		}
	}
	if err := cl.Err(); err != nil {
		return 0, "", fmt.Errorf("list consumers: %w", err)
	}
	if f, err := c.firstYoungerThanKeep(ctx, st); err != nil {
		return 0, "", err
	} else if f < floor {
		floor, pinned = f, ""
	}
	return floor, pinned, nil
}

// firstYoungerThanKeep is the sequence of the first event stored after
// now-Keep, or one past the last event if there is none.
func (c *Compactor) firstYoungerThanKeep(ctx context.Context, st jetstream.StreamState) (uint64, error) {
	keep := c.Keep
	if keep == 0 {
		keep = 7 * 24 * time.Hour
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	since := now().Add(-keep)
	if st.Msgs == 0 || !st.LastTime.After(since) {
		return st.LastSeq + 1, nil
	}
	if !st.FirstTime.Before(since) {
		return st.FirstSeq, nil
	}
	cons, err := c.JS.OrderedConsumer(ctx, c.Stream(), jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &since, HeadersOnly: true,
	})
	if err != nil {
		return 0, err
	}
	m, err := cons.Next(jetstream.FetchMaxWait(5 * time.Second))
	if err != nil {
		return 0, fmt.Errorf("find the first event after %s: %w", since.Format(time.RFC3339), err)
	}
	md, err := m.Metadata()
	if err != nil {
		return 0, err
	}
	return md.Sequence.Stream, nil
}

// compact walks the events in [from, floor) and, for each document seen,
// removes its events below min(floor, its latest), then drops read checks
// below floor. Purging a document's subject below a sequence it holds can
// never remove that sequence or anything written after it, so concurrent
// writes are safe.
func (c *Compactor) compact(ctx context.Context, s jetstream.Stream, from, floor uint64) error {
	readCheck := c.Scope.ReadCheckPrefix()
	if c.Shard.N > 1 {
		readCheck = c.Shard.ReadCheckPrefix()
	}
	cons, err := c.JS.OrderedConsumer(ctx, c.Stream(), jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from, HeadersOnly: true,
	})
	if err != nil {
		return err
	}
	const chunk = 5000
	seen := map[string]bool{}
	flush := func() error {
		for subj := range seen {
			if err := c.compactSubject(ctx, s, subj, floor); err != nil {
				return err
			}
		}
		clear(seen)
		return nil
	}
	for {
		batch, err := cons.Fetch(500, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return err
		}
		n, past := 0, false
		for m := range batch.Messages() {
			n++
			md, err := m.Metadata()
			if err != nil {
				continue
			}
			if md.Sequence.Stream >= floor {
				past = true
				continue
			}
			if subj := m.Subject(); subj != readCheck {
				seen[subj] = true
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, nats.ErrTimeout) {
			return err
		}
		if len(seen) >= chunk {
			if err := flush(); err != nil {
				return err
			}
		}
		if past || n == 0 {
			break
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(readCheck), jetstream.WithPurgeSequence(floor))
}

func (c *Compactor) compactSubject(ctx context.Context, s jetstream.Stream, subj string, floor uint64) error {
	last, err := s.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("latest event of %s: %w", subj, err)
	}
	return s.Purge(ctx, jetstream.WithPurgeSubject(subj), jetstream.WithPurgeSequence(min(floor, last.Sequence)))
}
