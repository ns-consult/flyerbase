package projection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/nulchar"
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
//
// Every flyerbase-data pod runs a materializer, but only one applies a
// generation (or shard) at a time: it holds a Postgres advisory lock on the
// connection it applies with, so if that connection dies no commit can land
// after another pod took over. Each holder starts by resetting the consumer
// to just after the applied sequence, and any failure ends its turn, so
// events are applied in log order with none skipped. (A consumer shared by
// several pods, or one carrying on past a failed batch, acknowledged events
// it had not applied: docs/consistency.md.)
type Materializer struct {
	JS     jetstream.JetStream
	Scope  subject.Scope
	Store  *Store
	Gen    int
	Logger *slog.Logger
	// MaxBatch bounds one transaction. Default 2000.
	MaxBatch int
	// TxWait bounds the wait for the rest of an atomic batch whose first
	// events arrived (default 2s). It all lands together, so only
	// compaction makes it this long.
	TxWait time.Duration
	// StartSeq or StartTime, if set, start a scratch generation part way
	// through the log instead of at the beginning.
	StartSeq  uint64
	StartTime *time.Time
	// Archive, if set, is where the log's older events are (see package
	// archive). A new generation of a stream whose retention has dropped its
	// first events replays them from the archive before reading the stream.
	Archive       archive.Store
	ArchivePrefix string
	// OnApplied, if set, is called after each committed batch with the
	// highest sequence applied. Used for lag metrics and tests.
	OnApplied func(seq uint64, n int)
	// Shard, when its N is above 1, makes this the materializer of one
	// shard of a sharded database (ADR-0013): it reads that shard's stream
	// and records its applied sequence per shard. Run one per shard.
	Shard subject.Shard

	// db is where batches are applied: the locked connection during Run.
	db interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	}
}

func (m *Materializer) sharded() bool { return m.Shard.N > 1 }

// lockKey names the advisory lock of this generation (or shard) of this
// database, in this schema.
func (m *Materializer) lockKey() string {
	return fmt.Sprintf("flyerbase-projection:%s:%d:%d", m.stream(), m.Gen, m.Shard.K)
}

func (m *Materializer) stream() string {
	if m.sharded() {
		return m.Shard.Stream()
	}
	return m.Scope.Stream()
}

func (m *Materializer) prefix() string {
	if m.sharded() {
		return m.Shard.Prefix()
	}
	return m.Scope.Prefix()
}

// applied is the highest sequence of the materializer's stream applied to
// its generation.
func (m *Materializer) applied(ctx context.Context) (uint64, error) {
	if m.sharded() {
		return m.Store.ShardApplied(ctx, m.Gen, m.Shard.K)
	}
	return m.Store.Applied(ctx, m.Gen)
}

// Run consumes until ctx is done. It waits its turn behind other
// materializers of the same generation, and starts a new turn after any
// failure to apply.
func (m *Materializer) Run(ctx context.Context) error {
	if m.MaxBatch == 0 {
		m.MaxBatch = 2000
	}
	log := m.Logger
	if log == nil {
		log = slog.Default()
	}
	wait := 50 * time.Millisecond
	for {
		err := m.turn(ctx, log)
		if ctx.Err() != nil {
			return nil
		}
		// Everything is retried, consumer setup too: during a leader
		// election the consumer lookup times out, and a materializer that
		// gave up then would leave the projection behind for good.
		log.WarnContext(ctx, "projection: materializer stopped; starting again", "generation", m.Gen, "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, 5*time.Second)
	}
}

// lockPoll is how often a materializer that stands by asks for the generation's lock.
const lockPoll = 250 * time.Millisecond

// turn takes the generation's lock, resets the consumer to the applied
// sequence and applies events until ctx is done or something fails.
func (m *Materializer) turn(ctx context.Context, log *slog.Logger) error {
	// A connection of its own, outside the pool, so holding it does not
	// starve the pool's readers.
	conn, err := pgx.ConnectConfig(ctx, m.Store.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer func() {
		// Closing the session releases the lock, also when the connection is
		// already gone.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		_ = conn.Close(cctx)
		cancel()
	}()
	log.DebugContext(ctx, "projection: waiting for the generation's lock", "generation", m.Gen)
	// Asked for again and again: a statement that waits for the lock holds a snapshot all
	// that time, so no index would ever be built concurrently and no row vacuumed.
	for {
		var mine bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended(current_schema() || ':' || $1, 0))`, m.lockKey()).Scan(&mine); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		if mine {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockPoll):
		}
	}
	m.db = conn
	defer func() { m.db = nil }()

	cons, err := m.consumer(ctx, log)
	if err != nil {
		return err
	}
	delivered, err := m.reset(ctx)
	if err != nil {
		return fmt.Errorf("reset consumer: %w", err)
	}
	log.DebugContext(ctx, "projection: turn started", "generation", m.Gen, "delivered", delivered)

	applied, _ := meter.Int64Gauge("flyerbase.projection.applied_sequence",
		metric.WithDescription("Highest commit log sequence applied to the projection"))
	lag, _ := meter.Float64Histogram("flyerbase.projection.lag", metric.WithUnit("s"),
		metric.WithDescription("Time from event creation to being readable in the projection"),
		metric.WithExplicitBucketBoundaries(.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10))
	genAttr := metric.WithAttributes(attribute.String("stream", m.stream()), attribute.Int("generation", m.Gen))

	turn, done := context.WithCancel(ctx)
	defer done()
	in := commitlog.NewQueue(2 * m.MaxBatch)
	cc, err := cons.Consume(func(msg jetstream.Msg) { in.Put(turn, msg) },
		commitlog.PullAtMost(m.JS, m.MaxBatch),
		// A pull request lost with its consumer leader (a step-down, a
		// killed server) is noticed only after two missed heartbeats, and
		// the client then asks again. The default heartbeat is 15 seconds,
		// which left the projection stalled for 30; ask for one a second.
		jetstream.PullExpiry(5*time.Second),
		jetstream.PullHeartbeat(time.Second),
		jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
			log.WarnContext(turn, "projection: consumer", "generation", m.Gen, "err", err)
		}))
	if err != nil {
		return fmt.Errorf("consume: %w", err)
	}
	defer cc.Stop()

	for {
		var msgs []jetstream.Msg
		held := 0
		select {
		case msg := <-in.C():
			msgs, held = append(msgs, msg), in.Took(msg)
		case <-ctx.Done():
			return nil
		}
	drain:
		for len(msgs) < m.MaxBatch && held < commitlog.MaxHeld {
			select {
			case msg := <-in.C():
				msgs, held = append(msgs, msg), held+in.Took(msg)
			default:
				break drain
			}
		}

		// Never split an atomic batch across two projection transactions,
		// so readers see all of it or none. The rest of it is already in
		// the stream, so wait for it. A batch ends at its size or at the
		// first event that is not part of it. Compaction (archive.Compactor)
		// can have removed members of an old batch that a document later
		// overwrote, so a remainder that does not arrive soon is not coming.
		for rest := txRemaining(msgs); rest > 0; {
			select {
			case msg := <-in.C():
				in.Took(msg)
				msgs = append(msgs, msg)
				// To count the whole batch again for each event reads a large
				// one hundreds of times.
				if sameTx(msgs[len(msgs)-2:]) {
					rest--
				} else {
					rest = txRemaining(msgs[len(msgs)-1:])
				}
				continue
			case <-time.After(m.txWait()):
				// Slow is not gone: a cut connection or a new consumer
				// leader can hold the rest back for longer than the wait.
				// Apply part of the batch only if the stream no longer has
				// the next member; otherwise start the turn again.
				pending, err := m.txPending(ctx, msgs)
				if err != nil {
					return fmt.Errorf("atomic batch incomplete after %s: %w", m.txWait(), err)
				}
				if pending {
					return fmt.Errorf("atomic batch incomplete after %s: the rest is in the stream but was not delivered; starting again from the applied sequence", m.txWait())
				}
				log.WarnContext(turn, "projection: atomic batch incomplete in the stream; applying what it holds (compacted)",
					"have", len(msgs))
			case <-ctx.Done():
				return nil
			}
			break
		}

		var b batch
		var last uint64
		start := time.Now()
		for _, msg := range msgs {
			md, err := msg.Metadata()
			if err != nil {
				continue
			}
			switch {
			case md.Sequence.Consumer <= delivered:
				continue // delivered before, to this turn
			case md.Sequence.Consumer > delivered+1:
				return fmt.Errorf("delivery %d went missing (got %d); starting again from the applied sequence", delivered+1, md.Sequence.Consumer)
			}
			delivered++
			last = max(last, md.Sequence.Stream)
			if err := b.add(msg.Subject(), msg.Data(), md.Sequence.Stream); err != nil {
				// A malformed event can never be applied; skip it rather than
				// wedge the projection, and say so loudly.
				log.ErrorContext(turn, "projection: skipping event", "seq", md.Sequence.Stream, "subject", msg.Subject(), "err", err)
			}
		}
		if err := m.apply(ctx, &b, last); err != nil {
			// Not Nak and carry on: later events would be applied and
			// acknowledged (AckAll) before these came back. The next turn
			// starts again from the applied sequence.
			return fmt.Errorf("apply %d events: %w", len(msgs), err)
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

func (m *Materializer) txWait() time.Duration {
	if m.TxWait > 0 {
		return m.TxWait
	}
	return 2 * time.Second
}

// txRemaining returns how many events of the transaction that the last
// message belongs to are still missing from msgs. Batches commit with
// consecutive sequences and each materializer pass ends on a whole batch,
// so a pass starts on a batch boundary and the batch is msgs' tail.
func txRemaining(msgs []jetstream.Msg) int {
	if len(msgs) == 0 {
		return 0
	}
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

// sameTx reports whether two events belong to one transaction.
func sameTx(msgs []jetstream.Msg) bool {
	var a, b struct {
		TxID string `json:"transactionid"`
	}
	return json.Unmarshal(msgs[0].Data(), &a) == nil && json.Unmarshal(msgs[1].Data(), &b) == nil && a.TxID == b.TxID
}

// txPending reports whether the stream still holds the event after the
// last of msgs as part of the same atomic batch: batches commit with
// consecutive sequences, so that is where the next missing member is. It
// asks the stream leader, as a lagging replica answering a direct get
// could miss an event that is there.
func (m *Materializer) txPending(ctx context.Context, msgs []jetstream.Msg) (bool, error) {
	last := msgs[len(msgs)-1]
	md, err := last.Metadata()
	if err != nil {
		return false, err
	}
	var head struct {
		TxID string `json:"transactionid"`
	}
	if err := json.Unmarshal(last.Data(), &head); err != nil {
		return false, err
	}
	data, found, err := m.leaderGet(ctx, md.Sequence.Stream+1)
	if err != nil || !found {
		return false, err
	}
	var next struct {
		TxID string `json:"transactionid"`
	}
	_ = json.Unmarshal(data, &next)
	return next.TxID == head.TxID, nil
}

// leaderGet reads the message at seq from the stream leader.
func (m *Materializer) leaderGet(ctx context.Context, seq uint64) ([]byte, bool, error) {
	req, err := json.Marshal(map[string]uint64{"seq": seq})
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	prefix := m.JS.Options().APIPrefix
	if prefix == "" {
		prefix = jetstream.DefaultAPIPrefix
	} else if !strings.HasSuffix(prefix, ".") {
		prefix += "."
	}
	res, err := m.JS.Conn().RequestWithContext(ctx, prefix+"STREAM.MSG.GET."+m.stream(), req)
	if err != nil {
		return nil, false, err
	}
	var resp struct {
		Message *struct {
			Data []byte `json:"data"`
		} `json:"message"`
		Error *jetstream.APIError `json:"error"`
	}
	if err := json.Unmarshal(res.Data, &resp); err != nil {
		return nil, false, err
	}
	switch {
	case resp.Error != nil && resp.Error.ErrorCode == jetstream.JSErrCodeMessageNotFound:
		return nil, false, nil
	case resp.Error != nil:
		return nil, false, resp.Error
	case resp.Message == nil:
		return nil, false, jetstream.ErrInvalidJetStreamResponse
	}
	return resp.Message.Data, true, nil
}

func upsertSQL(gen int) string {
	return fmt.Sprintf(`
		INSERT INTO %[1]s (path, collection, data, seq, deleted, create_time, update_time, types)
		SELECT DISTINCT ON (path) path, collection, data, seq, deleted, create_time, update_time, types
		FROM unnest($1::text[], $2::text[], $3::jsonb[], $4::bigint[], $5::bool[], $6::timestamptz[], $7::timestamptz[], $8::jsonb[])
		     AS t(path, collection, data, seq, deleted, create_time, update_time, types)
		ORDER BY path, seq DESC
		ON CONFLICT (path) DO UPDATE
		SET data = excluded.data, seq = excluded.seq, deleted = excluded.deleted, updated_at = now(),
		    update_time = excluded.update_time, types = excluded.types,
		    -- A create in the batch (a re-create after a delete included)
		    -- sets the create time; otherwise the document keeps its own.
		    create_time = COALESCE(excluded.create_time, %[1]s.create_time)
		WHERE %[1]s.seq < excluded.seq`, Table(gen))
}

// apply writes a batch and the applied sequence in one transaction.
func (m *Materializer) apply(ctx context.Context, b *batch, last uint64) error {
	for {
		err := m.write(ctx, b, last)
		if again, derr := m.Store.dropTooLong(ctx, m.Gen, err); derr != nil {
			return errors.Join(err, derr)
		} else if !again {
			return err
		}
	}
}

func (m *Materializer) write(ctx context.Context, b *batch, last uint64) error {
	var db interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	} = m.Store.Pool
	if m.db != nil {
		db = m.db
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if len(b.paths) > 0 {
			if _, err := tx.Exec(ctx, upsertSQL(m.Gen), b.paths, b.colls, b.datas, b.seqs, b.dels, b.ctimes, b.utimes, b.types); err != nil {
				return err
			}
		}
		if m.sharded() {
			_, err := tx.Exec(ctx, `
				INSERT INTO projection_shard_applied (gen, shard, applied) VALUES ($1, $2, $3)
				ON CONFLICT (gen, shard) DO UPDATE SET applied = GREATEST(projection_shard_applied.applied, excluded.applied)`,
				m.Gen, m.Shard.K, int64(last))
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE projection_generations SET applied = GREATEST(applied, $2) WHERE gen = $1`, m.Gen, int64(last))
		return err
	})
}

// reset makes the consumer deliver from just after the applied sequence.
// Events delivered to an earlier turn but never applied would otherwise come
// back only after the ack wait, behind newer ones.
//
// It returns the consumer's delivery sequence after the reset. Every
// delivery after it raises it by one, whichever pull request it went to, so
// a turn that sees a gap knows an event went elsewhere (a pull request left
// over from the previous turn) and must start again.
func (m *Materializer) reset(ctx context.Context) (uint64, error) {
	applied, err := m.applied(ctx)
	if err != nil {
		return 0, err
	}
	stream, name := m.stream(), Durable(m.Gen)
	// Nothing applied resets to the start of the log too: the database may
	// be a new, empty one (the old one was lost), while the consumer has
	// acknowledged everything the old one applied. Its acknowledged floor
	// would skip all of that.
	r, err := answered(ctx, func(ctx context.Context) (*jetstream.ConsumerResetResponse, error) {
		return m.JS.ResetConsumerToSequence(ctx, stream, name, applied+1)
	})
	// Invalid: before the consumer's start (a scratch generation started
	// part way through the log), where its acknowledged floor is right.
	if err != nil && !errors.Is(err, jetstream.ErrConsumerInvalidReset) {
		return 0, err
	}
	if err != nil {
		r = nil
	}
	if r == nil {
		if r, err = answered(ctx, func(ctx context.Context) (*jetstream.ConsumerResetResponse, error) {
			return m.JS.ResetConsumer(ctx, stream, name)
		}); err != nil {
			return 0, err
		}
	}
	if r.ConsumerInfo == nil {
		return 0, jetstream.ErrConsumerResetResponseEmpty
	}
	return r.Delivered.Consumer, nil
}

// answered asks for a reset again if no answer comes, and waits twice as long
// each time. A cluster can lose one without a word: right after the consumer
// was created, the server that the client is connected to may not know yet
// which of them leads it. Waiting for as long as the client waits for any
// answer would hold the projection up for all of that time.
func answered(ctx context.Context, reset func(ctx context.Context) (*jetstream.ConsumerResetResponse, error)) (*jetstream.ConsumerResetResponse, error) {
	for wait := time.Second; ; wait *= 2 {
		once, cancel := context.WithTimeout(ctx, wait)
		r, err := reset(once)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || wait >= 8*time.Second {
			return r, err
		}
	}
}

// consumer returns the generation's durable consumer, creating it on the
// first run. An existing consumer is used as it is, so a restart continues
// where the generation left off whatever it was started from.
func (m *Materializer) consumer(ctx context.Context, log *slog.Logger) (jetstream.Consumer, error) {
	stream := m.stream()
	cons, err := m.JS.Consumer(ctx, stream, Durable(m.Gen))
	if err == nil {
		return cons, nil
	}
	if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, fmt.Errorf("consumer: %w", err)
	}
	cfg := jetstream.ConsumerConfig{
		Durable:       Durable(m.Gen),
		AckPolicy:     jetstream.AckAllPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		FilterSubject: m.prefix() + ".>",
		MaxAckPending: 20000,
		AckWait:       30 * time.Second,
	}
	switch {
	case m.StartSeq > 0:
		cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, m.StartSeq
	case m.StartTime != nil:
		cfg.DeliverPolicy, cfg.OptStartTime = jetstream.DeliverByStartTimePolicy, m.StartTime
	case m.Archive != nil:
		s, err := m.JS.Stream(ctx, stream)
		if err != nil {
			return nil, err
		}
		info, err := s.Info(ctx)
		if err != nil {
			return nil, err
		}
		applied, err := m.applied(ctx)
		if err != nil {
			return nil, err
		}
		// A compacted stream (archive.Compactor) keeps only each document's
		// latest event below the archive's high water, so a new generation
		// reads everything the archive holds from the archive, and the rest
		// from the stream.
		segs, err := archive.Segments(ctx, m.Archive, m.ArchivePrefix, stream)
		if err != nil {
			return nil, fmt.Errorf("list archive: %w", err)
		}
		if hw := archive.HighWater(segs); len(segs) > 0 && segs[0].First <= applied+1 && applied < hw && hw+1 >= info.State.FirstSeq {
			log.InfoContext(ctx, "projection: replaying archived events", "generation", m.Gen, "from", applied+1, "to", hw)
			if _, err := m.Backfill(ctx, m.Archive, m.ArchivePrefix, hw); err != nil {
				return nil, fmt.Errorf("backfill from archive: %w", err)
			}
			cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, hw+1
		} else if first := info.State.FirstSeq; applied+1 < first {
			log.InfoContext(ctx, "projection: replaying archived events", "generation", m.Gen, "from", applied+1, "to", first-1)
			last, err := m.Backfill(ctx, m.Archive, m.ArchivePrefix, first-1)
			if err != nil {
				return nil, fmt.Errorf("backfill from archive: %w", err)
			}
			if last < first-1 {
				return nil, fmt.Errorf("the archive ends at %d but the stream starts at %d; archive the gap first", last, first)
			}
			cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, last+1
		}
	}
	cons, err = m.JS.CreateConsumer(ctx, stream, cfg)
	if err != nil {
		return nil, fmt.Errorf("consumer: %w", err)
	}
	return cons, nil
}

// Backfill applies archived events after the generation's applied
// sequence, up to and including upTo, in batches that never split an
// atomic batch. It returns the last sequence applied.
func (m *Materializer) Backfill(ctx context.Context, st archive.Store, prefix string, upTo uint64) (uint64, error) {
	if m.MaxBatch == 0 {
		m.MaxBatch = 2000
	}
	applied, err := m.applied(ctx)
	if err != nil {
		return 0, err
	}
	var b batch
	var last uint64
	n, txLeft := 0, 0
	flush := func() error {
		if n == 0 {
			return nil
		}
		if err := m.apply(ctx, &b, last); err != nil {
			return err
		}
		b, n = batch{}, 0
		return nil
	}
	err = archive.ReadFrom(ctx, st, prefix, m.stream(), applied+1, func(r archive.Record) error {
		seq := uint64(r.Seq)
		if seq > upTo {
			return archive.ErrStop
		}
		if !strings.HasPrefix(r.Subject, m.prefix()+".") {
			return nil // a transaction's read check, not a document event
		}
		if err := b.add(r.Subject, []byte(r.Event), seq); err != nil {
			slog.ErrorContext(ctx, "projection: skipping archived event", "seq", seq, "err", err)
		}
		last, n = seq, n+1
		if r.TransactionID != "" {
			if txLeft == 0 {
				var head struct {
					Size int `json:"transactionsize"`
				}
				_ = json.Unmarshal([]byte(r.Event), &head)
				txLeft = head.Size
			}
			txLeft--
		}
		if n >= m.MaxBatch && txLeft <= 0 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return last, err
	}
	if err := flush(); err != nil {
		return last, err
	}
	if last == 0 {
		last = applied
	}
	return last, nil
}

type batch struct {
	paths, colls []string
	datas        []*string
	types        []*string
	seqs         []int64
	dels         []bool
	ctimes       []*time.Time // set on a create, or carried from one earlier in the batch
	utimes       []time.Time
	traces       []string
	times        []time.Time
}

func (b *batch) add(subj string, raw []byte, seq uint64) error {
	if subject.IsRestoredMark(subj) {
		return nil // only its sequence counts
	}
	_, docPath, err := subject.ParseDocument(subj)
	if err != nil {
		return err
	}
	var ev event.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	data, err := ev.Document()
	if err != nil {
		return err
	}
	deleted := event.Removes(ev.Type)
	// As with a NUL below: bytes that aren't UTF-8 would stop the projection, too.
	docPath = strings.ToValidUTF8(nulchar.Clean(docPath), "\uFFFD")
	var doc, types *string
	if !deleted {
		if bytes.Contains(ev.Data, []byte(`\u0000`)) {
			// Postgres can't store a NUL, and refusing the event would stop
			// the projection here for good.
			data.New, _ = nulchar.CleanValue(data.New).(map[string]any)
			for f, t := range data.Types {
				delete(data.Types, f)
				data.Types[nulchar.Clean(f)] = t
			}
		}
		j, err := json.Marshal(data.New)
		if err != nil {
			return err
		}
		s := string(j)
		doc = &s
		if len(data.Types) > 0 {
			j, _ := json.Marshal(data.Types)
			t := string(j)
			types = &t
		}
	}
	b.paths = append(b.paths, docPath)
	b.colls = append(b.colls, Collection(docPath))
	b.datas = append(b.datas, doc)
	b.types = append(b.types, types)
	b.seqs = append(b.seqs, int64(seq))
	b.dels = append(b.dels, deleted)
	var created *time.Time
	if ev.Type == event.DocumentCreated {
		t := ev.Time
		created = &t
	} else if !deleted {
		// Only the batch's last row for a path is written: carry a create
		// from earlier in the batch.
		for i := len(b.paths) - 2; i >= 0; i-- {
			if b.paths[i] == docPath {
				if !b.dels[i] {
					created = b.ctimes[i]
				}
				break
			}
		}
	}
	b.ctimes = append(b.ctimes, created)
	b.utimes = append(b.utimes, ev.Time)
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
