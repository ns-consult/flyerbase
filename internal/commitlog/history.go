package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrNoLog means that there is no commit log for a database with this number
// of shards.
var ErrNoLog = errors.New("no commit log")

// Next returns the first event of the document at path that the log still has
// at seq or later, and its sequence. found is false if there is none. It asks
// the stream leader with a message get, which leaves no consumer behind.
func (l *Log) Next(ctx context.Context, path string, seq uint64) (ev *event.Event, at uint64, found bool, err error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return nil, 0, false, err
	}
	m, err := l.msgFromLeader(ctx, map[string]any{"seq": max(seq, 1), "next_by_subj": subj})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	var e event.Event
	if err := json.Unmarshal(m.Data, &e); err != nil {
		return nil, 0, false, fmt.Errorf("the message at sequence %d of %s is no event: %w", m.Sequence, l.names().Stream(), err)
	}
	e.Sequence = FormatSeq(m.Sequence)
	return &e, m.Sequence, true, nil
}

// Stored is one stored event of a document, and what the log says about the
// one before it.
type Stored struct {
	Event *event.Event
	Seq   uint64
	// After is the sequence of the document's event before this one, or 0 if
	// it had none. AfterKnown is false if the write didn't say.
	After      uint64
	AfterKnown bool
}

// NextStored is Next, and also returns which event of the document came
// before. The log still says so when compaction has removed that one, as
// each write states the version that it changes.
func (l *Log) NextStored(ctx context.Context, path string, seq uint64) (st Stored, found bool, err error) {
	subj, err := l.names().Document(path)
	if err != nil {
		return Stored{}, false, err
	}
	return l.stored(ctx, map[string]any{"seq": max(seq, 1), "next_by_subj": subj})
}

// stored reads one message. found is false if there is none.
func (l *Log) stored(ctx context.Context, q map[string]any) (st Stored, found bool, err error) {
	m, err := l.msgFromLeader(ctx, q)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return Stored{}, false, nil
	}
	if err != nil {
		return Stored{}, false, err
	}
	var e event.Event
	if err := json.Unmarshal(m.Data, &e); err != nil {
		return Stored{}, false, fmt.Errorf("the message at sequence %d of %s is no event: %w", m.Sequence, l.names().Stream(), err)
	}
	st = Stored{Event: &e, Seq: m.Sequence}
	if h := m.Header.Get(jetstream.ExpectedLastSubjSeqHeader); h != "" {
		st.After, err = strconv.ParseUint(h, 10, 64)
		st.AfterKnown = err == nil
	}
	return st, true, nil
}

// Together returns the events that were committed with st, itself included,
// in the order of the log. A batch has consecutive sequences, so it looks at
// those around st, no further than the batch can reach. Fewer events than the
// transaction's size mean that the log no longer has the others.
func (l *Log) Together(ctx context.Context, st Stored) ([]Stored, error) {
	id, size := st.Event.TransactionID, st.Event.TransactionSize
	if id == "" || size < 2 {
		return []Stored{st}, nil
	}
	size = min(size, MaxBatch)
	all := []Stored{st}
	// look adds the event at seq if it is of this commit. more is false once
	// something else is there: the commit ends before it.
	look := func(seq uint64) (more bool, err error) {
		o, found, err := l.stored(ctx, map[string]any{"seq": seq})
		if err != nil || !found {
			return err == nil, err
		}
		if o.Event.TransactionID != id {
			return false, nil
		}
		all = append(all, o)
		return true, nil
	}
	for d := uint64(1); len(all) < size && d < uint64(size) && d < st.Seq; d++ {
		if more, err := look(st.Seq - d); err != nil {
			return nil, err
		} else if !more {
			break
		}
	}
	slices.Reverse(all)
	first := all[0].Seq
	for seq := st.Seq + 1; len(all) < size && seq < first+uint64(size); seq++ {
		if more, err := look(seq); err != nil {
			return nil, err
		} else if !more {
			break
		}
	}
	return all, nil
}

// Check returns ErrNoLog unless the database has a log for the document at
// path and is split into exactly this number of shards. With another number
// the document would be looked for in the wrong place, and seem not to exist.
func (s *Sharded) Check(ctx context.Context, path string) error {
	l, err := s.Log(path)
	if err != nil {
		return err
	}
	subj, err := l.names().Document(path)
	if err != nil {
		return err
	}
	if err := l.takes(ctx, l.names().Stream(), subj); err != nil {
		return err
	}
	n := s.N()
	if n == 1 {
		return nil
	}
	last := subject.Shard{Scope: l.Scope, K: n - 1, N: n}
	if err := l.takes(ctx, last.Stream(), last.Prefix()+".any.document"); err != nil {
		return err
	}
	next := subject.Shard{Scope: l.Scope, K: n, N: n + 1}
	switch err := l.takes(ctx, next.Stream(), next.Prefix()+".any.document"); {
	case errors.Is(err, ErrNoLog):
		return nil
	case err != nil:
		return err
	}
	return ErrNoLog // there are more shards than that
}

// takes returns ErrNoLog unless there is a stream of this name that takes subj.
// The name alone doesn't tell: the third shard of the database app has the same
// one as the whole database app-s2, and two scopes can have the same one too,
// such as a-b/c and a/b-c.
func (l *Log) takes(ctx context.Context, stream, subj string) error {
	subjects, err := l.subjects(ctx, stream)
	if err == nil && !slices.ContainsFunc(subjects, func(f string) bool { return subject.Matches(f, subj) }) {
		err = ErrNoLog
	}
	return err
}

// subjects are those that the stream takes. It is ErrNoLog if there is no
// such stream.
func (l *Log) subjects(ctx context.Context, stream string) (subjects []string, err error) {
	err = l.read(ctx, func(ctx context.Context) error {
		s, err := l.JS.Stream(ctx, stream)
		if err == nil {
			subjects = s.CachedInfo().Config.Subjects
		}
		return err
	})
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, ErrNoLog
	}
	return subjects, err
}
