package commitlog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErrCrossShard means a batch or transaction touches documents in more
// than one shard. JetStream commits an atomic batch to one stream only, so
// ADR-0013 rejects these until cross-shard commits are designed.
var ErrCrossShard = errors.New("batch spans shards")

// Version is a document version in a sharded database: the shard and the
// commit sequence in that shard's stream.
type Version struct {
	Shard int
	Seq   uint64
}

// Encode packs v into the one number the API calls a version:
// seq*shards + shard. With one shard it is the plain sequence, so
// unsharded databases keep the versions they always had, and clients keep
// treating versions as numbers. Seq 0 ("does not exist") encodes as 0. A
// document's versions still only grow.
func (v Version) Encode(shards int) uint64 {
	if v.Seq == 0 {
		return 0
	}
	n := uint64(max(shards, 1))
	return v.Seq*n + uint64(v.Shard)
}

// DecodeVersion unpacks an API version of a database with the given number
// of shards. 0 decodes as sequence 0 of shard 0.
func DecodeVersion(api uint64, shards int) Version {
	n := uint64(max(shards, 1))
	if api == 0 {
		return Version{}
	}
	return Version{Shard: int(api % n), Seq: api / n}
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

// OneShard is the shard that holds every path, or ErrCrossShard if they
// are in more than one.
func (s *Sharded) OneShard(paths []string) (int, error) {
	k := 0
	for i, p := range paths {
		pk, err := s.shardOf(p)
		if err != nil {
			return 0, err
		}
		if i > 0 && pk != k {
			return 0, fmt.Errorf("%w: %s is in shard %d, %s in shard %d", ErrCrossShard, paths[0], k, p, pk)
		}
		k = pk
	}
	return k, nil
}

// AppendBatch commits all writes or none. Every write and read must be in
// one shard; otherwise it fails with ErrCrossShard before writing.
func (s *Sharded) AppendBatch(ctx context.Context, batchID string, writes []Write, reads []Read) ([]Version, error) {
	if len(writes) == 0 {
		return nil, fmt.Errorf("%w: no writes", ErrBatch)
	}
	paths := make([]string, 0, len(writes)+len(reads))
	for _, w := range writes {
		paths = append(paths, w.Path)
	}
	for _, r := range reads {
		paths = append(paths, r.Path)
	}
	k, err := s.OneShard(paths)
	if err != nil {
		return nil, err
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
