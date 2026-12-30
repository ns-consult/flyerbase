// Package archive copies a commit log stream to object storage as Parquet
// segments and reads it back, so the hot JetStream tier can be bounded and
// projections can still be rebuilt from the first event (spec section 7,
// "Where state lives"; agents.md A6).
//
// Layout, one directory per stream, partitioned by the day of each
// segment's first event:
//
//	{prefix}/{stream}/date=2026-12-17/00000000000000000001-00000000000000004096.parquet
//
// Keys carry the sequence range, so the object listing is the manifest: the
// archiver resumes after the highest archived sequence, and rewriting a
// range writes the same key. Every segment has the same Parquet schema
// (Record), so an Iceberg table can adopt the files as they are, for
// example with PyIceberg's add_files, and query engines can read the
// directory as a Hive-partitioned dataset. With Archiver.Table set, the
// archiver registers each segment in an Iceberg table itself
// (internal/archive/lakehouse).
package archive

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/parquet-go/parquet-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Store is the object storage the archive needs. storage.S3 satisfies it.
type Store interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	List(ctx context.Context, prefix string) ([]string, error)
}

// Record is one archived event, a row in a segment. Event holds the whole
// CloudEvent as stored in the log, so replay reproduces it exactly; the
// other columns are copies for querying the archive directly.
type Record struct {
	Seq           int64     `parquet:"seq"`
	Subject       string    `parquet:"subject"`
	Time          time.Time `parquet:"time,timestamp(millisecond)"`
	Type          string    `parquet:"type"`
	ID            string    `parquet:"id"`
	Path          string    `parquet:"path,optional"`
	AuthType      string    `parquet:"auth_type,optional"`
	AuthID        string    `parquet:"auth_id,optional"`
	CorrelationID string    `parquet:"correlation_id,optional"`
	TransactionID string    `parquet:"transaction_id,optional"`
	Event         string    `parquet:"event,json"`
}

// Segment is one archived object. Rev counts rewrites: an erasure writes
// the range again without the erased events as {first}-{last}.r{rev}.parquet
// (ADR-0014, section 4), and only the highest revision counts.
type Segment struct {
	Key         string
	First, Last uint64
	Rev         int
}

func segmentKey(prefix, stream string, first, last uint64, day time.Time) string {
	return path.Join(prefix, stream, "date="+day.UTC().Format("2006-01-02"),
		fmt.Sprintf("%020d-%020d.parquet", first, last))
}

// revisionKey is the key of seg's range at revision rev.
func revisionKey(seg Segment, rev int) string {
	dir := path.Dir(seg.Key)
	name := fmt.Sprintf("%020d-%020d", seg.First, seg.Last)
	if rev > 0 {
		name += fmt.Sprintf(".r%d", rev)
	}
	return path.Join(dir, name+".parquet")
}

func parseKey(key string) (Segment, bool) {
	base := strings.TrimSuffix(path.Base(key), ".parquet")
	if base == path.Base(key) {
		return Segment{}, false
	}
	rev := 0
	if r, n, ok := strings.Cut(base, ".r"); ok {
		v, err := strconv.Atoi(n)
		if err != nil || v < 1 {
			return Segment{}, false
		}
		base, rev = r, v
	}
	a, b, ok := strings.Cut(base, "-")
	if !ok {
		return Segment{}, false
	}
	first, err1 := strconv.ParseUint(a, 10, 64)
	last, err2 := strconv.ParseUint(b, 10, 64)
	if err1 != nil || err2 != nil || first == 0 || last < first {
		return Segment{}, false
	}
	return Segment{Key: key, First: first, Last: last, Rev: rev}, true
}

// Segments lists a stream's segments in sequence order, the highest
// revision of each range only. Overlapping segments, left by a crash
// between two different cuts of the same range, are kept; readers skip
// sequences they have already seen.
func Segments(ctx context.Context, st Store, prefix, stream string) ([]Segment, error) {
	keys, err := st.List(ctx, path.Join(prefix, stream)+"/")
	if err != nil {
		return nil, err
	}
	var out []Segment
	for _, k := range keys {
		if s, ok := parseKey(k); ok {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b Segment) int {
		return cmp.Or(cmp.Compare(a.First, b.First), cmp.Compare(a.Last, b.Last), cmp.Compare(b.Rev, a.Rev))
	})
	// Highest revision first within a range: keep it, drop the rest.
	return slices.CompactFunc(out, func(a, b Segment) bool { return a.First == b.First && a.Last == b.Last }), nil
}

// HighWater is the highest archived sequence, 0 if none, counting only an
// unbroken run from the stream's first archived segment.
func HighWater(segs []Segment) uint64 {
	var hw uint64
	for _, s := range segs {
		if hw > 0 && s.First > hw+1 {
			break // a gap: archive again from here
		}
		hw = max(hw, s.Last)
	}
	return hw
}

// Archiver copies one stream to the archive. Run one per stream.
type Archiver struct {
	JS     jetstream.JetStream
	Scope  subject.Scope
	Store  Store
	Prefix string
	// A segment is cut at MaxRecords events (default 10000) or when its
	// oldest event was stored MaxAge ago (default 5 min), whichever is first.
	MaxRecords int
	MaxAge     time.Duration
	Logger     *slog.Logger
	// OnSegment, if set, is called after each segment is written.
	OnSegment func(Segment)
	// Table, if set, registers each segment after it is written, and at
	// start every archived segment it does not hold yet (an Iceberg table,
	// internal/archive/lakehouse).
	Table Registrar
	// Shard, when its N is above 1, archives that shard's stream of a
	// sharded database (ADR-0013). Run one archiver per shard; each
	// shard's segments are keyed by its own stream name.
	Shard subject.Shard

	fresh freshness
}

// Stream is the stream this archiver copies.
func (a *Archiver) Stream() string {
	if a.Shard.N > 1 {
		return a.Shard.Stream()
	}
	return a.Scope.Stream()
}

// Registrar adds archived segments, by key, to a table. Adding a segment
// it already holds is a no-op.
type Registrar interface {
	Register(ctx context.Context, keys []string) (int, error)
}

// ErrBehindArchive means the stream ends before the archive does: it was
// lost and made again, and has to be restored (Restore) before anything
// writes to it.
var ErrBehindArchive = errors.New("the commit log is behind its archive; restore it (flyerbase log restore)")

var archived, _ = otel.Meter("github.com/ns-consult/flyerbase/archive").
	Int64Gauge("flyerbase.archive.archived_sequence", metric.WithDescription("Highest commit log sequence in the archive"))

// Run archives until ctx is done.
func (a *Archiver) Run(ctx context.Context) error {
	log := a.Logger
	if log == nil {
		log = slog.Default()
	}
	maxRecs, maxAge := a.MaxRecords, a.MaxAge
	if maxRecs == 0 {
		maxRecs = 10000
	}
	if maxAge == 0 {
		maxAge = 5 * time.Minute
	}
	stream := a.Stream()
	segs, err := Segments(ctx, a.Store, a.Prefix, stream)
	if err != nil {
		return fmt.Errorf("list archive: %w", err)
	}
	hw := HighWater(segs)
	a.fresh.reached(hw)
	if a.Table != nil && len(segs) > 0 {
		keys := make([]string, len(segs))
		for i, sg := range segs {
			keys[i] = sg.Key
		}
		n, err := a.Table.Register(ctx, keys)
		if err != nil {
			return fmt.Errorf("register archived segments: %w", err)
		}
		if n > 0 {
			log.InfoContext(ctx, "archive: registered segments in the table", "stream", stream, "segments", n)
		}
	}
	s, err := a.JS.Stream(ctx, stream)
	if err != nil {
		return err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return err
	}
	if info.State.LastSeq < hw || info.Config.Metadata[restoreKey] != "" {
		// Not this archive's stream any more: the volumes were lost, and
		// new events would take the sequences of archived ones.
		return fmt.Errorf("%w: %s ends at %d, the archive at %d", ErrBehindArchive, stream, info.State.LastSeq, hw)
	}
	if first := info.State.FirstSeq; hw+1 < first && info.State.Msgs > 0 {
		log.ErrorContext(ctx, "archive: the stream no longer holds events that were never archived",
			"stream", stream, "archived", hw, "streamFirst", first)
		hw = first - 1
		a.fresh.reached(hw)
	}
	cons, err := a.JS.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{
		DeliverPolicy: jetstream.DeliverByStartSequencePolicy,
		OptStartSeq:   hw + 1,
	})
	if err != nil {
		return err
	}
	msgs := commitlog.NewQueue(256)
	cc, err := cons.Consume(func(m jetstream.Msg) { msgs.Put(ctx, m) }, commitlog.PullAtMost(a.JS, jetstream.DefaultMaxMessages))
	if err != nil {
		return err
	}
	defer cc.Stop()
	attrs := metric.WithAttributes(attribute.String("stream", stream))
	archived.Record(ctx, int64(hw), attrs)

	var pos positionsWriter
	savePositions := func() {
		if err := pos.save(ctx, a.Store, a.Prefix, s); err != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "archive: saving the consumers' positions failed", "stream", stream, "err", err)
		}
	}
	savePositions()
	every := time.NewTicker(min(maxAge, time.Minute))
	defer every.Stop()

	var buf []Record
	held := 0
	var timer <-chan time.Time
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		seg, err := a.write(ctx, buf)
		if err != nil {
			return err
		}
		archived.Record(ctx, int64(seg.Last), attrs)
		a.fresh.reached(seg.Last)
		if a.Table != nil {
			// A failure here restarts the archiver, which registers the
			// segment at start.
			if _, err := a.Table.Register(ctx, []string{seg.Key}); err != nil {
				return fmt.Errorf("register %s: %w", seg.Key, err)
			}
		}
		if a.OnSegment != nil {
			a.OnSegment(seg)
		}
		buf, held, timer = buf[:0], 0, nil
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-every.C:
			savePositions()
		case <-timer:
			if err := flush(); err != nil {
				return err
			}
		case m := <-msgs.C():
			held += msgs.Took(m)
			md, err := m.Metadata()
			if err != nil {
				continue
			}
			rec, err := toRecord(m.Subject(), m.Data(), md.Sequence.Stream)
			if err != nil {
				log.WarnContext(ctx, "archive: event is not a CloudEvent; archiving it raw", "seq", md.Sequence.Stream, "err", err)
			}
			if len(buf) == 0 {
				timer = time.After(waitFor(maxAge, time.Since(md.Timestamp)))
			}
			buf = append(buf, rec)
			if len(buf) >= maxRecs || held >= commitlog.MaxHeld {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
}

// waitFor is how long an event that was stored age ago may still wait for its
// segment. An archiver that starts again finds events that waited for the
// one before it: they get only a moment, for the rest of them to arrive. A
// full wait each time would put the copy off for as long as pods come and go.
func waitFor(maxAge, age time.Duration) time.Duration {
	return min(maxAge, max(maxAge-age, time.Second))
}

func toRecord(subj string, data []byte, seq uint64) (Record, error) {
	r := Record{Seq: int64(seq), Subject: subj, Event: string(data)}
	if _, p, err := subject.ParseDocument(subj); err == nil {
		r.Path = p
	}
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		r.Event = string(mustJSON(string(data)))
		return r, err
	}
	r.Time, r.Type, r.ID = ev.Time, ev.Type, ev.ID
	r.AuthType, r.AuthID = string(ev.AuthType), ev.AuthID
	r.CorrelationID, r.TransactionID = ev.CorrelationID, ev.TransactionID
	return r, nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (a *Archiver) write(ctx context.Context, recs []Record) (Segment, error) {
	first, last := uint64(recs[0].Seq), uint64(recs[len(recs)-1].Seq)
	return writeSegment(ctx, a.Store, a.Prefix, a.Stream(), first, last, recs)
}

// writeSegment stores recs as the segment of the range first to last. With
// no records it says that the range holds nothing.
func writeSegment(ctx context.Context, st Store, prefix, stream string, first, last uint64, recs []Record) (Segment, error) {
	var b bytes.Buffer
	w := parquet.NewGenericWriter[Record](&b, parquet.Compression(&parquet.Zstd))
	if _, err := w.Write(recs); err != nil {
		return Segment{}, err
	}
	if err := w.Close(); err != nil {
		return Segment{}, err
	}
	day := time.Now()
	if len(recs) > 0 && !recs[0].Time.IsZero() {
		day = recs[0].Time
	}
	key := segmentKey(prefix, stream, first, last, day)
	if err := st.Put(ctx, key, bytes.NewReader(b.Bytes()), int64(b.Len()), "application/vnd.apache.parquet"); err != nil {
		return Segment{}, fmt.Errorf("put %s: %w", key, err)
	}
	return Segment{Key: key, First: first, Last: last}, nil
}

// ErrStop ends ReadFrom early without an error.
var ErrStop = errors.New("stop")

// ReadFrom calls fn for every archived record with a sequence of at least
// from, in sequence order, until fn returns ErrStop or an error.
func ReadFrom(ctx context.Context, st Store, prefix, stream string, from uint64, fn func(Record) error) error {
	segs, err := Segments(ctx, st, prefix, stream)
	if err != nil {
		return err
	}
	return readSegments(ctx, st, segs, from, func(next, first uint64) error {
		return fmt.Errorf("archive has a gap: next sequence %d, segment starts at %d", next, first)
	}, fn)
}

// readSegments is ReadFrom over segs. gap is told of sequences that no
// segment covers, and ends the read by returning an error.
func readSegments(ctx context.Context, st Store, segs []Segment, from uint64, gap func(next, first uint64) error, fn func(Record) error) error {
	next := from
	for _, s := range segs {
		if s.Last < next {
			continue
		}
		if s.First > next {
			if err := gap(next, s.First); err != nil {
				return err
			}
			next = s.First
		}
		raw, err := st.Get(ctx, s.Key)
		if err != nil {
			return fmt.Errorf("get %s: %w", s.Key, err)
		}
		recs, err := parquet.Read[Record](bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			return fmt.Errorf("read %s: %w", s.Key, err)
		}
		for _, r := range recs {
			if uint64(r.Seq) < next {
				continue
			}
			if err := fn(r); err != nil {
				if errors.Is(err, ErrStop) {
					return nil
				}
				return err
			}
			next = uint64(r.Seq) + 1
		}
		// An erasure can have taken the segment's last events: its range
		// still counts as read.
		next = max(next, s.Last+1)
	}
	return nil
}
