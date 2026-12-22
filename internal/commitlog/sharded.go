package commitlog

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrCrossShard means a batch or transaction touches documents in more
// than one shard. JetStream commits an atomic batch to one stream only, so
// ADR-0013 rejects these until cross-shard commits are designed.
var ErrCrossShard = errors.New("batch spans shards")

// ErrBadVersion wraps errors from ParseVersion.
var ErrBadVersion = errors.New("bad version")

// Version is a document version in a sharded database: the shard and the
// commit sequence in that shard's stream. In a database with one shard it
// is the plain sequence, as before sharding.
type Version struct {
	Shard int
	Seq   uint64
}

// Format renders v for the API: "{seq}" with one shard, "{shard}.{seq}"
// with more.
func (v Version) Format(shards int) string {
	if shards <= 1 {
		return strconv.FormatUint(v.Seq, 10)
	}
	return strconv.Itoa(v.Shard) + "." + strconv.FormatUint(v.Seq, 10)
}

// ParseVersion reads a version formatted for a database with the given
// number of shards.
func ParseVersion(s string, shards int) (Version, error) {
	k, seq := "0", s
	if shards > 1 {
		var ok bool
		if k, seq, ok = strings.Cut(s, "."); !ok {
			return Version{}, fmt.Errorf("%w: version %q has no shard", ErrBadVersion, s)
		}
	} else if strings.Contains(s, ".") {
		return Version{}, fmt.Errorf("%w: version %q names a shard in an unsharded database", ErrBadVersion, s)
	}
	shard, err := strconv.Atoi(k)
	if err != nil || shard < 0 || shard >= max(shards, 1) || strconv.Itoa(shard) != k {
		return Version{}, fmt.Errorf("%w: bad shard in version %q", ErrBadVersion, s)
	}
	n, err := strconv.ParseUint(seq, 10, 64)
	if err != nil {
		return Version{}, fmt.Errorf("%w: bad sequence in version %q", ErrBadVersion, s)
	}
	return Version{Shard: shard, Seq: n}, nil
}

// Sharded is a database's commit log split over shards (ADR-0013). Each
// document goes to the shard of its top-level document. With one shard it
// is exactly a Log.
type Sharded struct {
	Logs []*Log
}

// NewSharded returns the logs of a database with n shards.
func NewSharded(js jetstream.JetStream, s subject.Scope, n int, timeout time.Duration, retries int) (*Sharded, error) {
	shards, err := s.Shards(n)
	if err != nil {
		return nil, err
	}
	sh := &Sharded{Logs: make([]*Log, n)}
	for k, shard := range shards {
		sh.Logs[k] = &Log{JS: js, Scope: s, Timeout: timeout, Retries: retries, Shard: shard}
	}
	return sh, nil
}

// N is the shard count.
func (s *Sharded) N() int { return len(s.Logs) }

// Ensure creates or updates every shard's stream.
func (s *Sharded) Ensure(ctx context.Context, replicas int) error {
	for _, l := range s.Logs {
		if err := l.Ensure(ctx, replicas); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sharded) shardOf(path string) (int, error) {
	return subject.ShardOf(path, s.N())
}

// Log is the log that holds the document at path.
func (s *Sharded) Log(path string) (*Log, error) {
	k, err := s.shardOf(path)
	if err != nil {
		return nil, err
	}
	return s.Logs[k], nil
}

// Append commits ev to the document's shard. expect is a sequence in that
// shard (0: must not exist, Any: no check).
func (s *Sharded) Append(ctx context.Context, path string, expect uint64, ev *event.Event) (Version, error) {
	k, err := s.shardOf(path)
	if err != nil {
		return Version{}, err
	}
	seq, err := s.Logs[k].Append(ctx, path, expect, ev)
	return Version{Shard: k, Seq: seq}, err
}

// AppendBatch commits all writes or none. Every write and read must be in
// one shard; otherwise it fails with ErrCrossShard before writing.
func (s *Sharded) AppendBatch(ctx context.Context, batchID string, writes []Write, reads []Read) ([]Version, error) {
	if len(writes) == 0 {
		return nil, fmt.Errorf("%w: no writes", ErrBatch)
	}
	k, err := s.shardOf(writes[0].Path)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(writes)+len(reads))
	for _, w := range writes {
		paths = append(paths, w.Path)
	}
	for _, r := range reads {
		paths = append(paths, r.Path)
	}
	for _, p := range paths {
		pk, err := s.shardOf(p)
		if err != nil {
			return nil, err
		}
		if pk != k {
			return nil, fmt.Errorf("%w: %s is in shard %d, %s in shard %d", ErrCrossShard, writes[0].Path, k, p, pk)
		}
	}
	seqs, err := s.Logs[k].AppendBatch(ctx, batchID, writes, reads)
	if err != nil {
		return nil, err
	}
	vs := make([]Version, len(seqs))
	for i, seq := range seqs {
		vs[i] = Version{Shard: k, Seq: seq}
	}
	return vs, nil
}
