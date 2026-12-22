package commitlog

import (
	"context"
	"log/slog"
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
)

// Usage reports the size of commit log streams and of the JetStream
// storage they share, for the disk alert (deploy/observability/prometheus).
// Without compaction (archive.Compactor) a stream only grows, and when the
// volume fills, every write fails.
type Usage struct {
	JS      jetstream.JetStream
	Streams []string
	// Limit is the JetStream volume's size in bytes. 0 uses the account's
	// storage limit, when it has one.
	Limit    int64
	Interval time.Duration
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
			slog.Debug("commit log usage", "stream", name, "err", err)
			continue
		}
		info, err := s.Info(ctx)
		if err != nil {
			continue
		}
		attrs := metric.WithAttributes(attribute.String("stream", name))
		streamBytes.Record(ctx, int64(info.State.Bytes), attrs)
		streamMsgs.Record(ctx, int64(info.State.Msgs), attrs)
	}
	// The account's own usage counts every replica, but each server's
	// volume holds at most one replica of each stream, so the sum of the
	// streams' sizes is what one volume holds when every stream has a
	// replica on every server (three servers, three replicas), and an upper
	// bound otherwise.
	var used int64
	streams := u.JS.ListStreams(ctx)
	for si := range streams.Info() {
		if si.Config.Storage == jetstream.FileStorage {
			used += int64(si.State.Bytes)
		}
	}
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
