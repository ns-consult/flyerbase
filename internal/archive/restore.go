package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Restore writes a stream back from its archive after every copy of it was
// lost (docs/operations.md, "All NATS volumes lost"). Each event gets the
// sequence it had, because a document's version is its event's sequence:
// JetStream numbers messages itself, so the sequences with nothing to
// restore are filled with empty messages, which are purged again.
//
// Nothing else may write to the stream while it runs. If it is cut short,
// running it again goes on where it stopped.
type Restore struct {
	JS       jetstream.JetStream
	Scope    subject.Scope
	Shard    subject.Shard // as in Archiver
	Store    Store
	Prefix   string
	Replicas int
	// Keep is how far back the full history goes, as in Compactor. Of
	// older events only each document's latest is written. 0 writes all.
	Keep time.Duration
	// Margin is how many sequences after the last known one stay unused,
	// so that the version of a write that was lost never comes back as the
	// version of another. 0 means DefaultMargin.
	Margin uint64
	// Replace deletes a stream that already holds events.
	Replace bool
	// AllowGaps restores what there is from an archive that lacks part of
	// the log, instead of refusing.
	AllowGaps bool
	Logger    *slog.Logger
}

// DefaultMargin is more than a shard takes in the time between two copies.
const DefaultMargin = 1_000_000

// Restored is what a Restore did, or with Plan would do.
type Restored struct {
	Stream   string `json:"stream"`
	Archived int    `json:"archived"` // events in the archive
	Events   int    `json:"events"`   // events written back
	// LastArchived is the last sequence the archive holds and LastKnown the
	// last one the stream was seen at: writes between them, and any after
	// LastKnown, are lost.
	LastArchived uint64 `json:"lastArchived"`
	LastKnown    uint64 `json:"lastKnown"`
	// AsOf is the time of the last archived event: which moment the
	// documents are restored to.
	AsOf time.Time `json:"asOf"`
	// Next is the sequence of the first new event.
	Next      uint64   `json:"next"`
	Consumers []string `json:"consumers"` // put back where they stood
	// NoPositions is true if the archive doesn't say where consumers stood.
	NoPositions bool        `json:"noPositions,omitempty"`
	Gaps        [][2]uint64 `json:"gaps,omitempty"`
}

// ErrNotEmpty means the stream to restore already holds events.
var ErrNotEmpty = errors.New("the stream already holds events")

// ErrOtherWriter means something else wrote to the stream during a restore.
var ErrOtherWriter = errors.New("something else wrote to the stream during the restore: stop every service, then restore again, replacing the stream")

// restoreKey marks a stream whose restore isn't done, in its metadata.
const restoreKey = "flyerbase-restore"

// restoreMark is its value: what a second run must not work out differently.
type restoreMark struct {
	Next  uint64    `json:"next"`
	Since time.Time `json:"since"`
}

func (r *Restore) stream() string {
	if r.Shard.N > 1 {
		return r.Shard.Stream()
	}
	return r.Scope.Stream()
}

func (r *Restore) config() jetstream.StreamConfig {
	if r.Shard.N > 1 {
		return commitlog.ShardStreamConfig(r.Shard, r.Replicas)
	}
	return commitlog.StreamConfig(r.Scope, r.Replicas)
}

func (r *Restore) filler() string {
	if r.Shard.N > 1 {
		return r.Shard.ReadCheckPrefix()
	}
	return r.Scope.ReadCheckPrefix()
}

// marker is the subject of the message that a restore ends with, right before
// the first new event. The projection and listeners pass it like a document's
// event, so they count as up to date with the log, which otherwise would end
// in sequences that hold nothing. It parses as no document.
func (r *Restore) marker() string {
	if r.Shard.N > 1 {
		return subject.RestoredMark(r.Shard.Prefix())
	}
	return subject.RestoredMark(r.Scope.Prefix())
}

func (r *Restore) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

// plan is what the archive says to write.
type plan struct {
	Restored
	segs   []Segment
	pos    Positions
	mark   restoreMark
	marker []byte
	latest map[string]uint64 // each document's last event
	first  uint64            // the first event to write, 0 if none
}

func (p *plan) keeps(rec Record) bool {
	at, ok := p.latest[rec.Subject]
	return ok && (at == uint64(rec.Seq) || !rec.Time.Before(p.mark.Since))
}

func (r *Restore) plan(ctx context.Context, mark *restoreMark) (*plan, error) {
	p := &plan{Restored: Restored{Stream: r.stream(), Consumers: []string{}}, latest: map[string]uint64{}}
	var err error
	if p.segs, err = Segments(ctx, r.Store, r.Prefix, p.Stream); err != nil {
		return nil, fmt.Errorf("list archive: %w", err)
	}
	if len(p.segs) == 0 {
		return nil, fmt.Errorf("the archive holds nothing of %s", p.Stream)
	}
	for _, s := range p.segs {
		p.LastArchived = max(p.LastArchived, s.Last)
	}
	var found bool
	if p.pos, found, err = ReadPositions(ctx, r.Store, r.Prefix, p.Stream); err != nil {
		return nil, err
	}
	p.NoPositions = !found
	p.LastKnown = max(p.LastArchived, p.pos.LastSeq)
	for _, c := range p.pos.Consumers {
		p.Consumers = append(p.Consumers, c.Config.Durable)
	}
	if mark != nil {
		p.mark = *mark
	} else {
		margin := r.Margin
		if margin == 0 {
			margin = DefaultMargin
		}
		p.mark.Next = p.LastKnown + margin + 1
		if r.Keep > 0 {
			p.mark.Since = time.Now().Add(-r.Keep).UTC()
		}
	}
	p.Next = p.mark.Next
	if p.marker, err = json.Marshal(map[string]any{"restored": p.mark}); err != nil {
		return nil, err
	}
	filler, marker := r.filler(), r.marker()
	err = readSegments(ctx, r.Store, p.segs, 1, func(next, first uint64) error {
		p.Gaps = append(p.Gaps, [2]uint64{next, first - 1})
		if !r.AllowGaps {
			return fmt.Errorf("the archive lacks the events %d to %d", next, first-1)
		}
		return nil
	}, func(rec Record) error {
		// Read checks matter only to the transaction they belong to, and an
		// earlier restore's marker to nobody any more.
		if rec.Subject != filler && rec.Subject != marker {
			p.Archived++
			p.latest[rec.Subject] = uint64(rec.Seq)
			p.AsOf = rec.Time.UTC()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = r.records(ctx, p, func(rec Record) error {
		if p.keeps(rec) {
			if p.first == 0 {
				p.first = uint64(rec.Seq)
			}
			p.Events++
		}
		return nil
	})
	return p, err
}

func (r *Restore) records(ctx context.Context, p *plan, fn func(Record) error) error {
	return readSegments(ctx, r.Store, p.segs, 1, func(uint64, uint64) error { return nil }, fn)
}

// Plan says what Run would do, and changes nothing.
func (r *Restore) Plan(ctx context.Context) (Restored, error) {
	p, err := r.plan(ctx, nil)
	if err != nil {
		return Restored{}, err
	}
	return p.Restored, nil
}

// Run restores the stream.
func (r *Restore) Run(ctx context.Context) (Restored, error) {
	mark, err := r.unfinished(ctx)
	if err != nil {
		return Restored{}, err
	}
	p, err := r.plan(ctx, mark)
	if err != nil {
		return Restored{}, err
	}
	cfg := r.config()
	if mark == nil {
		if err := r.JS.DeleteStream(ctx, p.Stream); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			return Restored{}, fmt.Errorf("delete the old stream: %w", err)
		}
		b, err := json.Marshal(p.mark)
		if err != nil {
			return Restored{}, err
		}
		cfg.Metadata = map[string]string{restoreKey: string(b)}
		cfg.FirstSeq = p.first
		if p.first == 0 {
			cfg.FirstSeq = p.Next - 1
		}
		if _, err := r.JS.CreateStream(ctx, cfg); err != nil {
			return Restored{}, fmt.Errorf("create the stream: %w", err)
		}
	}
	s, err := r.JS.Stream(ctx, p.Stream)
	if err != nil {
		return Restored{}, err
	}
	if err := r.fill(ctx, s, p); err != nil {
		return Restored{}, err
	}

	// The archive must say that the unused sequences hold nothing, or it
	// would have a gap there.
	covered := append([][2]uint64{}, p.Gaps...)
	if p.LastArchived+1 < p.Next-1 { // the archiver copies the marker, at Next-1
		covered = append(covered, [2]uint64{p.LastArchived + 1, p.Next - 2})
	}
	for _, g := range covered {
		if _, err := writeSegment(ctx, r.Store, r.Prefix, p.Stream, g[0], g[1], nil); err != nil {
			return Restored{}, err
		}
	}
	for _, c := range p.pos.Consumers {
		cc := c.Config
		cc.DeliverPolicy, cc.OptStartSeq, cc.OptStartTime = jetstream.DeliverByStartSequencePolicy, c.AckFloor+1, nil
		if _, err := s.CreateOrUpdateConsumer(ctx, cc); err != nil {
			return Restored{}, fmt.Errorf("consumer %s: %w", cc.Durable, err)
		}
	}
	// Last: without the mark the stream counts as restored.
	info, err := s.Info(ctx)
	if err != nil {
		return Restored{}, err
	}
	done := info.Config
	delete(done.Metadata, restoreKey)
	if _, err := r.JS.UpdateStream(ctx, done); err != nil {
		return Restored{}, fmt.Errorf("finish the stream: %w", err)
	}
	return p.Restored, nil
}

// unfinished returns the mark of a restore that was cut short. It refuses a
// stream that something else has written to, unless it is to be replaced.
func (r *Restore) unfinished(ctx context.Context) (*restoreMark, error) {
	s, err := r.JS.Stream(ctx, r.stream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info := s.CachedInfo()
	if r.Replace {
		return nil, nil
	}
	if m := info.Config.Metadata[restoreKey]; m != "" {
		var mark restoreMark
		if err := json.Unmarshal([]byte(m), &mark); err != nil {
			return nil, fmt.Errorf("the stream's restore mark: %w", err)
		}
		return &mark, nil
	}
	if info.State.LastSeq > 0 {
		return nil, fmt.Errorf("%w: %s ends at %d", ErrNotEmpty, r.stream(), info.State.LastSeq)
	}
	return nil, nil // made by a service that started before the restore
}

const (
	windowMsgs  = 2000
	windowBytes = 16 << 20
	// purgeEvery bounds the disk that fillers take.
	purgeEvery = 500_000
)

// item is one message to write at a sequence.
type item struct {
	seq  uint64
	subj string
	data []byte
}

// fill writes everything up to the sequence before p.Next.
func (r *Restore) fill(ctx context.Context, s jetstream.Stream, p *plan) error {
	info, err := s.Info(ctx)
	if err != nil {
		return err
	}
	// An empty stream's last sequence is the one before its first.
	next, from := max(info.State.LastSeq, info.Config.FirstSeq-1)+1, info.Config.FirstSeq
	filler := r.filler()
	var win []item
	size, fillers, logged := 0, 0, time.Now()
	purge := func() error {
		if err := s.Purge(ctx, jetstream.WithPurgeSubject(filler)); err != nil {
			return fmt.Errorf("purge the fillers: %w", err)
		}
		fillers = 0
		return nil
	}
	flush := func() error {
		if err := r.publish(ctx, s, win); err != nil {
			return err
		}
		if len(win) > 0 && time.Since(logged) > 10*time.Second {
			logged = time.Now()
			r.logger().InfoContext(ctx, "restoring the commit log", "stream", p.Stream, "at", win[len(win)-1].seq, "to", p.Next-1)
		}
		win, size = win[:0], 0
		if fillers >= purgeEvery {
			return purge()
		}
		return nil
	}
	add := func(it item) error {
		win = append(win, it)
		size += len(it.data)
		if it.subj == filler {
			fillers++
		}
		if len(win) >= windowMsgs || size >= windowBytes {
			return flush()
		}
		return nil
	}
	fillTo := func(end uint64) error { // exclusive
		for ; next < end; next++ {
			if err := add(item{seq: next, subj: filler}); err != nil {
				return err
			}
		}
		return nil
	}
	err = r.records(ctx, p, func(rec Record) error {
		seq := uint64(rec.Seq)
		if seq < from || !p.keeps(rec) {
			return nil
		}
		data, err := rec.message()
		if err != nil {
			return fmt.Errorf("event %d: %w", seq, err)
		}
		it := item{seq: seq, subj: rec.Subject, data: data}
		if seq < next {
			if seq == next-1 {
				// Written by the run that was cut short, or by a service?
				return check(ctx, s, it)
			}
			return nil
		}
		if err := fillTo(seq); err != nil {
			return err
		}
		next++
		return add(it)
	})
	if err != nil {
		return err
	}
	if next < p.Next {
		if err := fillTo(p.Next - 1); err != nil {
			return err
		}
		if err := add(item{seq: next, subj: r.marker(), data: p.marker}); err != nil {
			return err
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return purge()
}

// message is the archived event as the log held it.
func (r Record) message() ([]byte, error) {
	if len(r.Event) > 0 && r.Event[0] == '"' { // archived raw, see toRecord
		var s string
		err := json.Unmarshal([]byte(r.Event), &s)
		return []byte(s), err
	}
	return []byte(r.Event), nil
}

// check fails unless the stream holds it.
func check(ctx context.Context, s jetstream.Stream, it item) error {
	m, err := s.GetMsg(ctx, it.seq)
	if err != nil {
		return fmt.Errorf("read event %d back: %w", it.seq, err)
	}
	if m.Subject != it.subj || !bytes.Equal(m.Data, it.data) {
		return fmt.Errorf("%w (event %d)", ErrOtherWriter, it.seq)
	}
	return nil
}

// publish writes win, each message at its sequence. The server refuses a
// message that would land elsewhere, so sending again after a lost answer
// can't write one twice.
func (r *Restore) publish(ctx context.Context, s jetstream.Stream, win []item) error {
	for try := 0; len(win) > 0; try++ {
		acks := make([]jetstream.PubAckFuture, len(win))
		var failed error
		sent := 0
		for i, it := range win {
			m := nats.NewMsg(it.subj)
			m.Data = it.data
			m.Header.Set(jetstream.ExpectedStreamHeader, r.stream())
			m.Header.Set(jetstream.ExpectedLastSeqHeader, strconv.FormatUint(it.seq-1, 10))
			if acks[i], failed = r.JS.PublishMsgAsync(m); failed != nil {
				break
			}
			sent++
		}
		var unsure []item
		wait := time.After(30 * time.Second)
	answers:
		for i, it := range win[:sent] {
			select {
			case a := <-acks[i].Ok():
				if a.Sequence != it.seq {
					return fmt.Errorf("event %d was written at %d", it.seq, a.Sequence)
				}
			case err := <-acks[i].Err():
				unsure = append(unsure, it)
				if failed == nil {
					failed = err
				}
			case <-wait:
				unsure = append(unsure, win[i:sent]...)
				failed = errors.New("no answer from JetStream")
				break answers
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if failed == nil {
			return nil
		}
		if try == 5 {
			return fmt.Errorf("write events %d to %d: %w", win[0].seq, win[len(win)-1].seq, failed)
		}
		r.logger().WarnContext(ctx, "restore: writing again what wasn't answered", "stream", r.stream(), "from", win[0].seq, "err", failed)
		select {
		case <-time.After(time.Duration(try+1) * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
		info, err := s.Info(ctx)
		if err != nil {
			continue
		}
		last := info.State.LastSeq
		if last > win[len(win)-1].seq {
			return ErrOtherWriter
		}
		for _, it := range unsure {
			if it.seq <= last {
				if err := check(ctx, s, it); err != nil {
					return err
				}
			}
		}
		for len(win) > 0 && win[0].seq <= last {
			win = win[1:]
		}
	}
	return nil
}
