package realtime

import (
	"context"
	"fmt"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// shards is the commit log shards of the gateway's database (ADR-0013).
func (g *Gateway) shards() int {
	if g.API.Shards != nil {
		return g.API.Shards.N()
	}
	return 1
}

// stream is the log stream the listener reads.
func (l *listener) stream() string {
	if l.sh.N > 1 {
		return l.sh.Stream()
	}
	return l.g.Scope.Stream()
}

// toAPI turns a sequence of the listener's stream into the position the
// client sees: the sequence itself, or on a sharded database the shard's
// API version, the same number as the document's version.
func (l *listener) toAPI(seq uint64) uint64 {
	if l.sh.N <= 1 || seq == 0 {
		return seq
	}
	return seq*uint64(l.sh.N) + uint64(l.sh.K)
}

// toLog is the inverse of toAPI. A position of another shard cannot come
// from this listener and is refused.
func (l *listener) toLog(pos uint64) (uint64, error) {
	if l.sh.N <= 1 || pos == 0 {
		return pos, nil
	}
	n := uint64(l.sh.N)
	if pos%n != uint64(l.sh.K) {
		return 0, fmt.Errorf("%w: resume token %d is not a position of %s's shard", dataapi.ErrBadInput, pos, l.docPath)
	}
	return pos / n, nil
}

// applied is how far the projection has applied the listener's stream, as
// a position.
func (l *listener) applied(ctx context.Context) (uint64, error) {
	st := l.g.API.Store
	if l.sh.N <= 1 {
		return st.LiveApplied(ctx)
	}
	gen, err := st.Live(ctx)
	if err != nil {
		return 0, err
	}
	seq, err := st.ShardApplied(ctx, gen, l.sh.K)
	return l.toAPI(seq), err
}
