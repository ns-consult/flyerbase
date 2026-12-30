package commitlog

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	meter          = otel.Meter("github.com/ns-consult/flyerbase/commitlog")
	streamBytes, _ = meter.Int64Gauge("flyerbase.commitlog.stream.size", metric.WithUnit("By"),
		metric.WithDescription("Bytes the commit log stream holds"))
	streamMsgs, _ = meter.Int64Gauge("flyerbase.commitlog.stream.messages",
		metric.WithDescription("Events the commit log stream holds"))
	storeUsed, _ = meter.Int64Gauge("flyerbase.jetstream.storage.used", metric.WithUnit("By"),
		metric.WithDescription("Bytes of all the account's file streams together: the most any one JetStream server holds"))
	storeLimit, _ = meter.Int64Gauge("flyerbase.jetstream.storage.limit", metric.WithUnit("By"),
		metric.WithDescription("JetStream file storage available: the configured volume size, or the account limit"))
	streamLast, _ = meter.Int64Gauge("flyerbase.commitlog.last_sequence",
		metric.WithDescription("Sequence of the commit log stream's newest event"))
	streamPending, _ = meter.Int64Gauge("flyerbase.projection.pending",
		metric.WithDescription("Events that the projection hasn't applied yet"))
	streamLeader, _ = meter.Int64Gauge("flyerbase.stream.leader",
		metric.WithDescription("1 if the stream has a leader, and 0 if it takes no writes for want of one"))
	streamReplicas, _ = meter.Int64Gauge("flyerbase.stream.replicas",
		metric.WithDescription("Copies the stream is configured to have"))
	streamCurrent, _ = meter.Int64Gauge("flyerbase.stream.replicas.current",
		metric.WithDescription("Copies of the stream that are up to date, with the leader's"))
)

// projectionConsumer starts the names of the projection's consumers (projection.Durable).
const projectionConsumer = "projection-"

// Usage reports the size of commit log streams and of the JetStream
// storage they share, for the disk alert (deploy/observability/prometheus).
// Without compaction (archive.Compactor) a stream only grows, and when the
// volume fills, every write fails.
type Usage struct {
	JS      jetstream.JetStream
	Streams []string
	// Env is the start of the names of the environment's streams, such as
	// FB_DEMO_DEV: Usage reports the leader and the copies of each. Empty reports
	// those of Streams.
	Env string
	// Limit is the JetStream volume's size in bytes. 0 uses the account's
	// storage limit, when it has one.
	Limit    int64
	Interval time.Duration

	seen map[string]bool // the streams that there were, by name
}

// Run reports every Interval (default 30s) until ctx is done.
func (u *Usage) Run(ctx context.Context) {
	every := u.Interval
	if every == 0 {
		every = 30 * time.Second
	}
	for {
		u.Report(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Report records the gauges once.
func (u *Usage) Report(ctx context.Context) {
	for _, name := range u.Streams {
		s, err := u.JS.Stream(ctx, name)
		if err != nil {
			slog.DebugContext(ctx, "commit log usage", "stream", name, "err", err)
			continue
		}
		info, err := s.Info(ctx)
		if err != nil {
			continue
		}
		attrs := metric.WithAttributes(attribute.String("stream", name))
		streamBytes.Record(ctx, int64(info.State.Bytes), attrs)
		streamMsgs.Record(ctx, int64(info.State.Msgs), attrs)
		streamLast.Record(ctx, int64(info.State.LastSeq), attrs) //nolint:gosec // a sequence
		// While a new generation is built there are two, and one of them is live:
		// the one that is further.
		pending := int64(-1)
		consumers := s.ListConsumers(ctx)
		for c := range consumers.Info() {
			if n := int64(c.NumPending) + int64(c.NumAckPending); strings.HasPrefix(c.Name, projectionConsumer) && (pending < 0 || n < pending) { //nolint:gosec // a count of messages
				pending = n
			}
		}
		if pending >= 0 {
			streamPending.Record(ctx, pending, attrs)
		}
	}
	// The account's own usage counts every replica, but each server's
	// volume holds at most one replica of each stream, so the sum of the
	// streams' sizes is what one volume holds when every stream has a
	// replica on every server (three servers, three replicas), and an upper
	// bound otherwise.
	var used int64
	streams := u.JS.ListStreams(ctx)
	found := map[string]*jetstream.StreamInfo{}
	for si := range streams.Info() {
		found[si.Config.Name] = si
		if si.Config.Storage == jetstream.FileStorage {
			used += int64(si.State.Bytes)
		}
	}
	u.copies(ctx, found, streams.Err())
	if streams.Err() != nil {
		return
	}
	storeUsed.Record(ctx, used)
	limit := u.Limit
	if limit == 0 {
		if ai, err := u.JS.AccountInfo(ctx); err == nil && ai.Limits.MaxStore > 0 {
			limit = ai.Limits.MaxStore
		}
	}
	if limit > 0 {
		storeLimit.Record(ctx, limit)
	}
}

// copies reports whether each of the environment's streams has a leader, and how many
// copies are up to date. found are the streams that answered. JetStream leaves the
// others out of the list, and only names them.
func (u *Usage) copies(ctx context.Context, found map[string]*jetstream.StreamInfo, err error) {
	if u.seen == nil {
		u.seen = map[string]bool{}
	}
	for _, name := range u.Streams {
		if _, ok := u.seen[name]; !ok {
			u.seen[name] = false // not there before it is seen
		}
	}
	if err == nil {
		names := u.JS.StreamNames(ctx)
		there := map[string]bool{}
		for name := range names.Name() {
			there[name] = true
			if u.Env != "" && (name == u.Env || strings.HasPrefix(name, u.Env+"_")) {
				u.seen[name] = true
			}
		}
		if err = names.Err(); err == nil {
			for name := range u.seen {
				u.seen[name] = there[name]
			}
		}
	}
	for name, there := range u.seen {
		attrs := metric.WithAttributes(attribute.String("stream", name))
		si := found[name]
		if si == nil {
			// Named but silent, or nobody could be asked. One that was deleted, or
			// not made yet, is neither.
			if there {
				streamLeader.Record(ctx, 0, attrs)
				streamCurrent.Record(ctx, 0, attrs)
			}
			continue
		}
		leader, current := int64(1), int64(1)
		if c := si.Cluster; c != nil { // nil on a server by itself
			if c.Leader == "" {
				leader, current = 0, 0
			}
			for _, r := range c.Replicas {
				if r.Current && !r.Offline {
					current++
				}
			}
		}
		streamLeader.Record(ctx, leader, attrs)
		streamReplicas.Record(ctx, int64(max(si.Config.Replicas, 1)), attrs)
		streamCurrent.Record(ctx, current, attrs)
	}
}
