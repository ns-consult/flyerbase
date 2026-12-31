package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrMoved is a batch of AppendBatchAt that another write came before.
// Nothing of it was written, and none of its other preconditions was looked at.
var ErrMoved = errors.New("the log has moved on")

// AppendBatchAt is AppendBatch for a batch that must come right after the
// message at sequence last, the end of the log as the caller examined it: the
// batch commits only if nothing at all was written since, and otherwise fails
// with ErrMoved.
//
// A transaction that read a query needs this. Its answer changes with documents
// that it can't name, so no read check covers them. A check on the last
// sequence of all of a collection's subjects would not do: a clustered stream
// compares it with what its leader has stored, and doesn't see a write to the
// collection that it has accepted and not stored yet. The stream's own last
// sequence counts those too.
func (l *Log) AppendBatchAt(ctx context.Context, batchID string, writes []Write, reads []Read, last uint64) ([]uint64, error) {
	return l.appendBatch(ctx, batchID, writes, reads, &last)
}

// movedPast reports whether a wrong-sequence answer is about the end of the
// stream rather than about one subject. Both answers read the same, "wrong last
// sequence: N", and the stream's own is checked first. So a subject's comes only
// when the stream ends at last, and then N, which is in the stream, isn't above.
func movedPast(e *jetstream.APIError, last uint64) bool {
	_, n, ok := strings.Cut(e.Description, "wrong last sequence: ")
	if !ok {
		return false
	}
	seq, err := strconv.ParseUint(n, 10, 64)
	return err == nil && seq > last
}

// LastFromLeader is the sequence of the last message that the stream's leader
// has stored. It asks again when a reply is lost, which Head doesn't.
func (l *Log) LastFromLeader(ctx context.Context) (uint64, error) {
	var last uint64
	err := l.read(ctx, func(ctx context.Context) error {
		s, err := l.JS.Stream(ctx, l.names().Stream())
		if err != nil {
			return err
		}
		last = s.CachedInfo().State.LastSeq
		return nil
	})
	return last, err
}

// Change is a document's event in the log.
type Change struct {
	Path  string
	Seq   uint64
	Event *event.Event
}

// Documents are the documents that a query may read: those of a collection, or
// all of them below a document, or every one.
type Documents struct {
	// Collection is a collection's path.
	Collection string
	// Under is a document's path, for all that is below it.
	Under string
	// Path is one document's path. Without any of the three, it is every
	// document of the log.
	Path string
}

// filter is the subject filter for d in this log, which on a sharded database
// need not have any of them. It may match a restored mark.
func (l *Log) filter(d Documents) (string, error) {
	path, cut, wild := "x/x", ".x.x", ".>"
	switch {
	case d.Path != "":
		path, cut, wild = d.Path, "", ""
	case d.Collection != "":
		path, cut, wild = d.Collection+"/x", ".x", ".*"
	case d.Under != "":
		path, cut = d.Under, ""
	}
	subj, err := l.Scope.Document(path)
	if err != nil {
		return "", err
	}
	subj = strings.TrimSuffix(subj, cut) + wild
	if l.Shard.N > 1 {
		subj, _ = l.Shard.Rebase(subj)
	}
	return subj, nil
}

// ChangedSince returns the sequence of the first message about a document after
// sequence after and up to sequence upTo, 0 if there is none: whether a Read of
// it at after would hold. It reads the stream's leader.
func (l *Log) ChangedSince(ctx context.Context, path string, after, upTo uint64) (uint64, error) {
	if after >= upTo {
		return 0, nil
	}
	filter, err := l.filter(Documents{Path: path})
	if err != nil {
		return 0, err
	}
	m, err := l.msgFromLeader(ctx, map[string]any{"seq": after + 1, "next_by_subj": filter})
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil || m.Sequence > upTo {
		return 0, err
	}
	return m.Sequence, nil
}

// NextChange returns the first event of one of docs after sequence after and up
// to sequence upTo. It reads the stream's leader. found is false if there is none.
func (l *Log) NextChange(ctx context.Context, docs Documents, after, upTo uint64) (_ Change, found bool, err error) {
	filter, err := l.filter(docs)
	if err != nil {
		return Change{}, false, err
	}
	for after < upTo {
		m, err := l.msgFromLeader(ctx, map[string]any{"seq": after + 1, "next_by_subj": filter})
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return Change{}, false, nil
		}
		if err != nil {
			return Change{}, false, err
		}
		if m.Sequence > upTo {
			return Change{}, false, nil
		}
		if subject.IsRestoredMark(m.Subject) {
			after = m.Sequence
			continue
		}
		c := Change{Seq: m.Sequence, Event: &event.Event{}}
		if _, _, c.Path, err = subject.ParseShardDocument(m.Subject); err != nil {
			return Change{}, false, err
		}
		if err := json.Unmarshal(m.Data, c.Event); err != nil {
			return Change{}, false, fmt.Errorf("the message at sequence %d of %s is no event: %w", m.Sequence, l.names().Stream(), err)
		}
		return c, true, nil
	}
	return Change{}, false, nil
}
