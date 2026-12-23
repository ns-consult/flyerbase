package realtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/subject"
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

// vector reports whether the listener keeps one position per shard: a
// query listener on a sharded database.
func (l *listener) vector() bool { return l.shards > 1 }

// shardList is the shards a vector listener reads, in order.
func (l *listener) shardList() []subject.Shard {
	all, _ := l.g.Scope.Shards(l.shards)
	return all
}

// shardsApplied is how far the live projection generation has applied
// each shard's stream.
func (g *Gateway) shardsApplied(ctx context.Context) ([]uint64, error) {
	st := g.API.Store
	gen, err := st.Live(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]uint64, g.shards())
	for k := range out {
		if out[k], err = st.ShardApplied(ctx, gen, k); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// position is where a listener is in the log: one number (an unsharded
// database's sequence, or a document listener's shard API version), or
// for a query listener on a sharded database one stream sequence per shard.
type position struct {
	n   uint64
	vec []uint64
}

// num is the position as one number, for clients that know only numbers.
// For a vector it is conservative: min(vec) * shards, which every shard has
// passed.
func (p position) num() uint64 {
	if p.vec == nil {
		return p.n
	}
	return slices.Min(p.vec) * uint64(len(p.vec))
}

// token is the resume token: the number, or the shards' sequences joined
// by dots, such as 12.0.7.30.
func (p position) token() string {
	if p.vec == nil {
		return strconv.FormatUint(p.n, 10)
	}
	parts := make([]string, len(p.vec))
	for k, s := range p.vec {
		parts[k] = strconv.FormatUint(s, 10)
	}
	return strings.Join(parts, ".")
}

// advance moves the position past an event at API position seq. For a
// vector only the event's shard moves.
func (p position) advance(seq uint64) position {
	if p.vec == nil {
		p.n = seq
		return p
	}
	n := uint64(len(p.vec))
	vec := slices.Clone(p.vec)
	vec[seq%n] = max(vec[seq%n], seq/n)
	p.vec = vec
	return p
}

// sync is a sync event's data.
func (p position) sync() map[string]any {
	m := map[string]any{"position": p.num()}
	if p.vec != nil {
		m["positions"] = p.vec
	}
	return m
}

// parseVector reads a dotted resume token of n shards.
func parseVector(token string, n int) ([]uint64, error) {
	parts := strings.Split(token, ".")
	if len(parts) != n {
		return nil, fmt.Errorf("%w: resume token %q needs one sequence for each of %d shards", dataapi.ErrBadInput, token, n)
	}
	out := make([]uint64, n)
	for k, s := range parts {
		v, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: bad resume token %q", dataapi.ErrBadInput, token)
		}
		out[k] = v
	}
	return out, nil
}

// openVector is open for a query listener on a sharded database. The
// client needs no snapshot if no shard has a message on the listener's
// subjects between its token and the snapshot.
func (g *Gateway) openVector(ctx context.Context, l *listener, token string) (s Snapshot, start position, fresh bool, err error) {
	var resume []uint64
	if token != "" {
		if resume, err = parseVector(token, l.shards); err != nil {
			return s, start, false, err
		}
	}
	// The client holds the view as of its token. Read the snapshot only
	// once every shard's projection has reached it: a snapshot that lacks
	// documents the client has would become the listener's view, and the
	// events between it and the token are skipped as already sent.
	for k, seq := range resume {
		if err = g.API.WaitForShard(ctx, k, seq); err != nil {
			return s, start, false, err
		}
	}
	if s, err = l.read(ctx, 0); err != nil {
		return s, start, false, err
	}
	l.adopt(s)
	start = position{vec: slices.Clone(s.Positions)}
	if resume == nil {
		return s, start, true, nil
	}
	for k, sh := range l.shardList() {
		if resume[k] >= s.Positions[k] {
			// The client is as far as the snapshot: follow on from where
			// it is.
			start.vec[k] = resume[k]
			l.floors[k] = max(l.floors[k], resume[k])
			continue
		}
		missed, err := g.missed(ctx, sh, l.filter, resume[k], s.Positions[k])
		if err != nil {
			return s, start, false, err
		}
		if missed {
			return s, position{vec: slices.Clone(s.Positions)}, true, nil
		}
	}
	return s, start, false, nil
}

// missed reports whether shard sh's stream has a message on the listener's
// filter after from and up to to, or no longer holds what follows from.
func (g *Gateway) missed(ctx context.Context, sh subject.Shard, filter string, from, to uint64) (bool, error) {
	f, _ := sh.Rebase(filter)
	stream, err := g.JS.Stream(ctx, sh.Stream())
	if err != nil {
		return false, err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return false, err
	}
	if info.State.FirstSeq > from+1 {
		return true, nil
	}
	m, err := stream.GetMsg(ctx, from+1, jetstream.WithGetMsgSubject(f))
	switch {
	case errors.Is(err, jetstream.ErrMsgNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return m.Sequence <= to, nil
}
