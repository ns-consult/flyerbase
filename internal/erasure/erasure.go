// Package erasure removes documents from the commit log for good
// (ADR-0014, section 3): it appends document.v1.erased through the Data
// API, waits until every reader of the log has passed it, and then
// secure-deletes every earlier event on the document's subject, so their
// bytes are overwritten, not only marked deleted. The erased event stays as
// the subject's last message, so versions and per-subject write checks
// keep working and the path can be created again.
package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Principal is who erasure writes as: the system, which the Data API lets
// erase without asking the rules.
var Principal = dataapi.Principal{AuthType: event.AuthSystem, ID: "flyerbase-erasure"}

// Table is a table over the log archive for other tools, such as the Iceberg one of
// internal/archive/lakehouse. That one isn't named here: this package is also part of the
// flyerbase command, which would load all of Iceberg at each start.
type Table interface {
	// Replace puts the segment next in the place of old.
	Replace(ctx context.Context, old, next string) error
}

// Eraser erases documents of one database.
type Eraser struct {
	API   *dataapi.API
	JS    jetstream.JetStream
	Scope subject.Scope
	// Shards is the database's shard count (0 or 1: not sharded).
	Shards int
	// Archive and Prefix, when set, are the log archive: erasure waits
	// until it holds the erased event too.
	Archive archive.Store
	Prefix  string
	// Table, when set, is the archive's Iceberg table: rewritten segments
	// replace their data file there (RewriteArchive).
	Table Table
	// Timeout bounds the wait for readers (default 5 minutes); Poll is how
	// often it checks (default 1 second).
	Timeout, Poll time.Duration
	Logger        *slog.Logger
}

// ErrReadersBehind means a reader of the log did not pass the erased event
// within Timeout. Erase is idempotent: run it again.
var ErrReadersBehind = errors.New("erasure: a reader of the log has not passed the erased event")

// Result is what Erase did for one path.
type Result struct {
	Path string
	// Erased is false when the document was already erased or missing.
	Erased bool
	// Removed is how many earlier events were secure-deleted.
	Removed int
	// Stream, Subject and ErasedSeq locate the erased event, for
	// RewriteArchive; ErasedSeq is 0 when the path holds none.
	Stream, Subject string
	ErasedSeq       uint64
}

// Erase erases the document at path: it appends document.v1.erased if the
// document exists, then secure-deletes the subject's earlier events. Run it
// again after any failure; it picks up where it stopped.
func (e *Eraser) Erase(ctx context.Context, path string) (Result, error) {
	res := Result{Path: path}
	stream, subj, err := e.names(path)
	if err != nil {
		return res, err
	}
	s, err := e.JS.Stream(ctx, stream)
	if err != nil {
		return res, err
	}
	if _, err := e.API.Erase(ctx, Principal, path, commitlog.Any); err == nil {
		res.Erased = true
	} else if !errors.Is(err, dataapi.ErrNotFound) {
		return res, err
	}
	// The subject's last message is the erased event, whether written now
	// or by an earlier run; anything else (a delete, nothing) is not ours
	// to scrub.
	last, err := s.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if t, _ := eventType(last.Data); t != event.DocumentErased {
		return res, fmt.Errorf("erasure: %s was written again after it was erased; erase it again", path)
	}
	res.Stream, res.Subject, res.ErasedSeq = stream, subj, last.Sequence
	if err := e.waitForReaders(ctx, s, stream, last.Sequence); err != nil {
		return res, err
	}
	res.Removed, err = e.scrub(ctx, s, subj, last.Sequence)
	return res, err
}

// names is the stream and subject that hold path.
func (e *Eraser) names(path string) (stream, subj string, err error) {
	if e.Shards > 1 {
		sh, err := e.Scope.ShardFor(path, e.Shards)
		if err != nil {
			return "", "", err
		}
		subj, err = sh.Document(path)
		return sh.Stream(), subj, err
	}
	subj, err = e.Scope.Document(path)
	return e.Scope.Stream(), subj, err
}

// waitForReaders waits until every durable consumer of the stream has
// acknowledged seq, and the archive, if there is one, holds it. Readers
// that start later (a rebuild, replay) read the erased event, which hides
// the document, so only readers that could still deliver an earlier event
// matter.
func (e *Eraser) waitForReaders(ctx context.Context, s jetstream.Stream, stream string, seq uint64) error {
	timeout, poll := e.Timeout, e.Poll
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	if poll == 0 {
		poll = time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		behind, err := e.behind(ctx, s, stream, seq)
		if err != nil {
			return err
		}
		if behind == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s", ErrReadersBehind, behind)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// behind names a reader that has not passed seq, or is "" if none.
func (e *Eraser) behind(ctx context.Context, s jetstream.Stream, stream string, seq uint64) (string, error) {
	cl := s.ListConsumers(ctx)
	for ci := range cl.Info() {
		if ci.Config.Durable == "" || (ci.NumPending == 0 && ci.NumAckPending == 0) {
			continue // ephemeral, or has handled everything
		}
		if ci.AckFloor.Stream < seq {
			return "consumer " + ci.Name, nil
		}
	}
	if err := cl.Err(); err != nil {
		return "", fmt.Errorf("list consumers: %w", err)
	}
	if e.Archive != nil {
		segs, err := archive.Segments(ctx, e.Archive, e.Prefix, stream)
		if err != nil {
			return "", fmt.Errorf("list archive: %w", err)
		}
		if archive.HighWater(segs) < seq {
			return "the archive", nil
		}
	}
	return "", nil
}

// scrub secure-deletes every message on subj before seq.
func (e *Eraser) scrub(ctx context.Context, s jetstream.Stream, subj string, seq uint64) (int, error) {
	n := 0
	for from := uint64(1); from < seq; {
		m, err := s.GetMsg(ctx, from, jetstream.WithGetMsgSubject(subj))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			return n, err
		}
		if m.Sequence >= seq {
			break
		}
		if err := s.SecureDeleteMsg(ctx, m.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return n, fmt.Errorf("secure delete %d: %w", m.Sequence, err)
		}
		n++
		from = m.Sequence + 1
	}
	if n > 0 {
		e.logger().InfoContext(ctx, "erasure: secure-deleted earlier events", "subject", subj, "events", n, "erased", seq)
	}
	return n, nil
}

func (e *Eraser) logger() *slog.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return slog.Default()
}

func eventType(data []byte) (string, error) {
	var ev struct {
		Type string `json:"type"`
	}
	err := json.Unmarshal(data, &ev)
	return ev.Type, err
}

// RewriteArchive rewrites the archive segments that hold events erased
// documents had before their erased event (ADR-0014, section 4): each
// such segment is written again without them, replaces its data file in
// the Iceberg table if there is one, and the old object is deleted. It
// reads each stream's segments once for all of results and returns how
// many archived events went. Without a rewritable archive it does nothing.
func (e *Eraser) RewriteArchive(ctx context.Context, results []Result) (int, error) {
	st, ok := e.Archive.(archive.RewriteStore)
	if !ok {
		return 0, nil
	}
	erased := map[string]map[string]uint64{} // stream -> subject -> erased seq
	upTo := map[string]uint64{}
	for _, r := range results {
		if r.ErasedSeq == 0 {
			continue
		}
		if erased[r.Stream] == nil {
			erased[r.Stream] = map[string]uint64{}
		}
		erased[r.Stream][r.Subject] = r.ErasedSeq
		upTo[r.Stream] = max(upTo[r.Stream], r.ErasedSeq-1)
	}
	var swap func(ctx context.Context, old, next archive.Segment) error
	if e.Table != nil {
		swap = func(ctx context.Context, old, next archive.Segment) error {
			return e.Table.Replace(ctx, old.Key, next.Key)
		}
	}
	n := 0
	for _, stream := range slices.Sorted(maps.Keys(erased)) {
		subs := erased[stream]
		drop := func(r archive.Record) bool {
			seq, ok := subs[r.Subject]
			return ok && uint64(r.Seq) < seq
		}
		k, err := archive.RewriteStream(ctx, st, e.Prefix, stream, upTo[stream], drop, swap)
		n += k
		if err != nil {
			return n, fmt.Errorf("archive %s: %w", stream, err)
		}
	}
	return n, nil
}
