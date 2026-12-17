package projection

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/telemetry"
)

var (
	tracer = telemetry.Tracer("projection")
	meter  = otel.Meter("github.com/ns-consult/flyerbase/projection")
)

// Materializer applies a database's commit log to one projection generation.
//
// It is the design measured in the commit-path spike: a durable pull
// consumer feeds a loop that takes whatever is queued (up to MaxBatch), and
// applies it in one transaction that also records the applied sequence. Acks
// go out after commit, and a seq guard makes redelivery a no-op.
type Materializer struct {
	JS     jetstream.JetStream
	Scope  subject.Scope
	Store  *Store
	Gen    int
	Logger *slog.Logger
	// MaxBatch bounds one transaction. Default 2000.
	MaxBatch int
	// StartSeq or StartTime, if set, start a scratch generation part way
	// through the log instead of at the beginning.
	StartSeq  uint64
	StartTime *time.Time
	// OnApplied, if set, is called after each committed batch with the
	// highest sequence applied. Used for lag metrics and tests.
	OnApplied func(seq uint64, n int)
}

// Run consumes until ctx is done.
func (m *Materializer) Run(ctx context.Context) error {
	if m.MaxBatch == 0 {
		m.MaxBatch = 2000
	}
	log := m.Logger
	if log == nil {
		log = slog.Default()
	}
	cfg := jetstream.ConsumerConfig{
		Durable:       Durable(m.Gen),
		AckPolicy:     jetstream.AckAllPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		FilterSubject: m.Scope.Prefix() + ".>",
		MaxAckPending: 20000,
		AckWait:       30 * time.Second,
	}
	switch {
	case m.StartSeq > 0:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, m.StartSeq
	case m.StartTime != nil:
		cfg.DeliverPolicy, cfg.OptStartTime = jetstream.DeliverByStartTimePolicy, m.StartTime
	}
	cons, err := m.JS.CreateOrUpdateConsumer(ctx, m.Scope.Stream(), cfg)
	if err != nil {
		return fmt.Errorf("consumer: %w", err)
	}

	applied, _ := meter.Int64Gauge("flyerbase.projection.applied_sequence",
		metric.WithDescription("Highest commit log sequence applied to the projection"))
	lag, _ := meter.Float64Histogram("flyerbase.projection.lag", metric.WithUnit("s"),
		metric.WithDescription("Time from event creation to being readable in the projection"),
		metric.WithExplicitBucketBoundaries(.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10))
	genAttr := metric.WithAttributes(attribute.String("stream", m.Scope.Stream()), attribute.Int("generation", m.Gen))

	in := make(chan jetstream.Msg, 2*m.MaxBatch)
	cc, err := cons.Consume(func(msg jetstream.Msg) { in <- msg }, jetstream.PullMaxMessages(m.MaxBatch))
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	defer cc.Stop()

	upsert := fmt.Sprintf(`
		INSERT INTO %[1]s (path, collection, data, seq, deleted)
		SELECT DISTINCT ON (path) path, collection, data, seq, deleted
		FROM unnest($1::text[], $2::text[], $3::jsonb[], $4::bigint[], $5::bool[])
		     AS t(path, collection, data, seq, deleted)
		ORDER BY path, seq DESC
		ON CONFLICT (path) DO UPDATE
		SET data = excluded.data, seq = excluded.seq, deleted = excluded.deleted, updated_at = now()
		WHERE %[1]s.seq < excluded.seq`, Table(m.Gen))

	for {
		var msgs []jetstream.Msg
		select {
		case msg := <-in:
			msgs = append(msgs, msg)
		case <-ctx.Done():
			return nil
		}
	drain:
		for len(msgs) < m.MaxBatch {
			select {
			case msg := <-in:
				msgs = append(msgs, msg)
			default:
				break drain
			}
		}

		// Never split an atomic batch across two projection transactions,
		// so readers see all of it or none. The rest of it is already in
		// the stream, so wait for it.
		for need := txRemaining(msgs); need > 0; need-- {
			select {
			case msg := <-in:
				msgs = append(msgs, msg)
			case <-ctx.Done():
				return nil
			}
		}

		var b batch
		var last uint64
		start := time.Now()
		for _, msg := range msgs {
			md, err := msg.Metadata()
			if err != nil {
				continue
			}
			last = max(last, md.Sequence.Stream)
			if err := b.add(msg.Subject(), msg.Data(), md.Sequence.Stream); err != nil {
				// A malformed event can never be applied; skip it rather than
				// wedge the projection, and say so loudly.
				log.Error("projection: skipping event", "seq", md.Sequence.Stream, "subject", msg.Subject(), "err", err)
			}
		}
		err := pgx.BeginFunc(ctx, m.Store.Pool, func(tx pgx.Tx) error {
			if len(b.paths) > 0 {
				if _, err := tx.Exec(ctx, upsert, b.paths, b.colls, b.datas, b.seqs, b.dels); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, `UPDATE projection_generations SET applied = GREATEST(applied, $2) WHERE gen = $1`, m.Gen, int64(last))
			return err
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Warn("projection: batch failed, will retry", "err", err, "n", len(msgs))
			for _, msg := range msgs {
				_ = msg.Nak()
			}
			continue
		}
		_ = msgs[len(msgs)-1].Ack() // AckAll acknowledges the whole batch
		now := time.Now()
		applied.Record(ctx, int64(last), genAttr)
		for i := range b.paths {
			lag.Record(ctx, now.Sub(b.times[i]).Seconds(), genAttr)
			// One span per event, as a child of the writer's span, so the
			// request's trace shows when its write became readable.
			if b.traces[i] != "" {
				pctx := telemetry.FromTraceParent(ctx, b.traces[i])
				_, span := tracer.Start(pctx, "projection.materialize", trace.WithTimestamp(start),
					trace.WithAttributes(attribute.String("flyerbase.path", b.paths[i]), attribute.Int64("flyerbase.version", b.seqs[i]),
						attribute.Int("flyerbase.batch_size", len(msgs))))
				span.End(trace.WithTimestamp(now))
			}
		}
		if m.OnApplied != nil {
			m.OnApplied(last, len(msgs))
		}
	}
}

// txRemaining returns how many events of the transaction that the last
// message belongs to are still missing from msgs. Batches commit with
// consecutive sequences and each materializer pass ends on a whole batch,
// so a pass starts on a batch boundary and the batch is msgs' tail.
func txRemaining(msgs []jetstream.Msg) int {
	var head struct {
		TxID   string `json:"transactionid"`
		TxSize int    `json:"transactionsize"`
	}
	if err := json.Unmarshal(msgs[len(msgs)-1].Data(), &head); err != nil || head.TxID == "" {
		return 0
	}
	id, size, n := head.TxID, head.TxSize, 0
	for i := len(msgs) - 1; i >= 0; i-- {
		head.TxID = ""
		if err := json.Unmarshal(msgs[i].Data(), &head); err != nil || head.TxID != id {
			break
		}
		n++
	}
	return max(size-n, 0)
}

type batch struct {
	paths, colls []string
	datas        []*string
	seqs         []int64
	dels         []bool
	traces       []string
	times        []time.Time
}

func (b *batch) add(subj string, raw []byte, seq uint64) error {
	_, docPath, err := subject.ParseDocument(subj)
	if err != nil {
		return err
	}
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	var data event.DocumentData
	if len(ev.Data) > 0 {
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return err
		}
	}
	deleted := ev.Type == event.DocumentDeleted
	var doc *string
	if !deleted {
		j, err := json.Marshal(data.New)
		if err != nil {
			return err
		}
		s := string(j)
		doc = &s
	}
	b.paths = append(b.paths, docPath)
	b.colls = append(b.colls, Collection(docPath))
	b.datas = append(b.datas, doc)
	b.seqs = append(b.seqs, int64(seq))
	b.dels = append(b.dels, deleted)
	b.traces = append(b.traces, ev.TraceParent)
	b.times = append(b.times, ev.Time)
	return nil
}

// SwitchWhenCaughtUp waits until generation gen has applied everything the
// stream held when it was called, then makes gen live. Run a Materializer
// for gen (on a fresh table from CreateGeneration) before calling it; that
// materializer keeps running afterwards. The previous generation keeps
// serving reads until the switch, and its materializer can be stopped after.
func SwitchWhenCaughtUp(ctx context.Context, js jetstream.JetStream, scope subject.Scope, st *Store, gen int, timeout time.Duration) error {
	stream, err := js.Stream(ctx, scope.Stream())
	if err != nil {
		return err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return err
	}
	target := info.State.LastSeq
	deadline := time.Now().Add(timeout)
	for {
		applied, err := st.Applied(ctx, gen)
		if err != nil {
			return err
		}
		if applied >= target {
			return st.Switch(ctx, gen)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: generation %d at %d, want %d", ErrNotCaughtUp, gen, applied, target)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
