package projection

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// readAt is how far the live generation is in tx's snapshot: the log's
// sequence, and on a sharded database, where that one stays 0, the sequence
// of each shard that has applied anything.
func readAt(ctx context.Context, tx pgx.Tx) (seq uint64, shards map[int]uint64, err error) {
	var applied int64
	var ks, seqs []int64
	err = tx.QueryRow(ctx, `
		SELECT g.applied,
			ARRAY(SELECT a.shard::bigint FROM projection_shard_applied a WHERE a.gen = g.gen ORDER BY a.shard),
			ARRAY(SELECT a.applied FROM projection_shard_applied a WHERE a.gen = g.gen ORDER BY a.shard)
		FROM projection_generations g WHERE g.live`).Scan(&applied, &ks, &seqs)
	if err != nil {
		return 0, nil, err
	}
	shards = make(map[int]uint64, len(ks))
	for i, k := range ks {
		shards[int(k)] = uint64(seqs[i])
	}
	return uint64(applied), shards, nil
}
