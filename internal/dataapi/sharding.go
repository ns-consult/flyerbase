package dataapi

import (
	"context"
	"fmt"
	"slices"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Sharded databases (ADR-0013). The API speaks one version number per
// document; inside, a version is a shard and a sequence of that shard's
// stream. commitlog.Version.Encode maps between them, and with one shard
// the two are the same number.

func (a *API) shards() int {
	if a.Shards != nil {
		return a.Shards.N()
	}
	return 1
}

// log is the commit log that holds docPath.
func (a *API) log(docPath string) (*commitlog.Log, error) {
	if a.Shards != nil {
		return a.Shards.Log(docPath)
	}
	return a.Log, nil
}

// apiVersion is the API version of a sequence of docPath's shard.
func (a *API) apiVersion(docPath string, seq uint64) uint64 {
	if a.Shards == nil || seq == 0 {
		return seq
	}
	k, err := subject.ShardOf(docPath, a.shards())
	if err != nil {
		return seq
	}
	return commitlog.Version{Shard: k, Seq: seq}.Encode(a.shards())
}

// logSeq is the sequence of docPath's shard that an API version names.
// ok is false for a version of another shard, which no version of this
// document can equal.
func (a *API) logSeq(docPath string, api uint64) (seq uint64, ok bool) {
	if a.Shards == nil || api == 0 {
		return api, true
	}
	v := commitlog.DecodeVersion(api, a.shards())
	k, err := subject.ShardOf(docPath, a.shards())
	if err != nil || k != v.Shard {
		return 0, false
	}
	return v.Seq, true
}

// waitFor waits until the projection has applied the API version
// minVersion: in a sharded database, on the shard the version belongs to.
func (a *API) waitFor(ctx context.Context, minVersion uint64) error {
	if a.Shards == nil {
		return a.Store.WaitFor(ctx, minVersion, a.readWait())
	}
	v := commitlog.DecodeVersion(minVersion, a.shards())
	return a.Store.WaitForShard(ctx, v.Shard, v.Seq, a.readWait())
}

// WaitForShard waits, as long as a read with minVersion would, until the
// projection has applied shard k's stream up to seq (0: no wait).
func (a *API) WaitForShard(ctx context.Context, k int, seq uint64) error {
	if seq == 0 {
		return nil
	}
	return a.Store.WaitForShard(ctx, k, seq, a.readWait())
}

// appendBatch commits a batch to one log, or to one shard of a sharded
// database, and returns API versions. A batch across shards is a bad
// request (ADR-0013 rejects them for now).
func (a *API) appendBatch(ctx context.Context, txID string, writes []commitlog.Write, reads []commitlog.Read) ([]uint64, error) {
	if a.Shards == nil {
		return a.Log.AppendBatch(ctx, txID, writes, reads)
	}
	vs, err := a.Shards.AppendBatch(ctx, txID, writes, reads)
	if err != nil {
		return nil, err
	}
	out := make([]uint64, len(vs))
	for i, v := range vs {
		out[i] = v.Encode(a.shards())
	}
	return out, nil
}

var errCrossShardRead = fmt.Errorf("%w: a version of another shard", ErrConflict)

// queryStore is the projection as queries read it: only on a sharded
// database do they need to know where each shard was.
func (a *API) queryStore() *projection.Store {
	return &projection.Store{Pool: a.Store.Pool, Sharded: a.Shards != nil}
}

// readAt is a query's position as the API gives it. On a sharded database
// that is one sequence per shard, and as a number the lowest of them, which
// every shard has passed, as for realtime listeners.
func (a *API) readAt(seq uint64, applied map[int]uint64) (uint64, []uint64) {
	if a.Shards == nil {
		return seq, nil
	}
	n := a.shards()
	positions := make([]uint64, n)
	for k := range positions {
		positions[k] = applied[k]
	}
	return slices.Min(positions) * uint64(n), positions
}

// waitForPositions waits until the projection has applied each shard's
// stream up to its place in positions, which an earlier query gave.
func (a *API) waitForPositions(ctx context.Context, positions []uint64) error {
	if len(positions) == 0 {
		return nil
	}
	if a.Shards == nil || len(positions) != a.shards() {
		return fmt.Errorf("%w: minPositions has %d positions, and the database has %d shards", ErrBadInput, len(positions), a.shards())
	}
	for k, seq := range positions {
		if err := a.WaitForShard(ctx, k, seq); err != nil {
			return err
		}
	}
	return nil
}
