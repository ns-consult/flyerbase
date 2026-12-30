package projection

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Supervisor keeps one materializer running for every active or scratch
// generation, builds their declared indexes, and tears down generations
// marked dropping. Operators change generations through the Store (the
// `flyerbase projection` CLI); every Supervisor picks the change up on its
// next poll.
type Supervisor struct {
	JS      jetstream.JetStream
	Scope   subject.Scope
	Store   *Store
	Indexes []query.Index
	// Exempt says which single-field indexes not to build (query.IndexConfig).
	Exempt func(query.Index) bool
	// Poll is how often the generations table is read. Default 2 s.
	Poll   time.Duration
	Logger *slog.Logger
	// Archive and ArchivePrefix, if set, let new generations replay events
	// that the stream no longer holds (see Materializer.Archive).
	Archive       archive.Store
	ArchivePrefix string
	// OnStart, if set, is called with each materializer before it runs.
	OnStart func(*Materializer)
	// Shards is the database's shard count (ADR-0013). Above 1, every
	// generation gets one materializer per shard. A generation's StartSeq
	// is a sequence of one stream, so sharded generations ignore it and
	// start from StartTime or the beginning.
	Shards int
}

// shards lists the shards to materialize: the unsharded database as one
// zero Shard, or each shard.
func (s *Supervisor) shards() []subject.Shard {
	if s.Shards <= 1 {
		return []subject.Shard{{}}
	}
	all, err := s.Scope.Shards(s.Shards)
	if err != nil {
		return []subject.Shard{{}}
	}
	return all
}

// Run supervises until ctx is done.
func (s *Supervisor) Run(ctx context.Context) error {
	log := s.Logger
	if log == nil {
		log = slog.Default()
	}
	poll := s.Poll
	if poll == 0 {
		poll = 2 * time.Second
	}
	type running struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	type key struct{ gen, shard int }
	runs := map[key]running{}
	defer func() {
		for _, r := range runs {
			r.cancel()
			<-r.done
		}
	}()
	stop := func(gen int) {
		for k, r := range runs {
			if k.gen == gen {
				r.cancel()
				<-r.done
				delete(runs, k)
			}
		}
	}
	// The indexes that queries want are built beside all this: one can take minutes.
	building, retry := make(chan error, 1), time.Time{}
	idle := true
	defer func() {
		if !idle {
			if err := <-building; err != nil {
				log.Debug("projection supervisor: single-field indexes", "err", err)
			}
		}
	}()
	for {
		select {
		case err := <-building:
			idle = true
			if err != nil && ctx.Err() == nil {
				log.Warn("projection supervisor: single-field indexes", "err", err)
				retry = time.Now().Add(30 * time.Second)
			}
		default:
		}
		if idle && time.Now().After(retry) {
			idle = false
			go func() { building <- s.Store.BuildSingleIndexes(ctx, s.Exempt, log) }()
		}
		gens, err := s.Store.Generations(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("projection supervisor: list generations", "err", err)
		}
		seen := map[int]bool{}
		for _, g := range gens {
			seen[g.Gen] = true
			switch g.State {
			case StateDropping:
				stop(g.Gen)
				if err := s.drop(ctx, g.Gen); err != nil && ctx.Err() == nil {
					log.Warn("projection supervisor: drop", "generation", g.Gen, "err", err)
				} else {
					log.Info("projection generation dropped", "generation", g.Gen)
				}
			case StateActive, StateScratch:
				indexed := false
				for _, sh := range s.shards() {
					k := key{g.Gen, sh.K}
					if r, ok := runs[k]; ok {
						select {
						case <-r.done: // stopped on an error: start it again
							delete(runs, k)
						default:
							continue
						}
					}
					if !indexed {
						indexed = true
						if err := s.Store.EnsureIndexes(ctx, g.Gen, s.Indexes, true); err != nil && ctx.Err() == nil {
							log.Warn("projection supervisor: indexes", "generation", g.Gen, "err", err)
						}
					}
					m := &Materializer{JS: s.JS, Scope: s.Scope, Store: s.Store, Gen: g.Gen, Logger: log, StartSeq: g.StartSeq, StartTime: g.StartTime,
						Archive: s.Archive, ArchivePrefix: s.ArchivePrefix, Shard: sh}
					if sh.N > 1 {
						m.StartSeq = 0
					}
					if s.OnStart != nil {
						s.OnStart(m)
					}
					mctx, cancel := context.WithCancel(ctx)
					done := make(chan struct{})
					go func() {
						defer close(done)
						if err := m.Run(mctx); err != nil {
							log.Error("materializer stopped", "generation", g.Gen, "shard", sh.K, "err", err)
						}
					}()
					runs[k] = running{cancel, done}
					log.Info("materializing projection generation", "generation", g.Gen, "shard", sh.K, "state", g.State, "live", g.Live)
				}
			}
		}
		for k := range runs {
			if !seen[k.gen] {
				stop(k.gen)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

func (s *Supervisor) drop(ctx context.Context, gen int) error {
	for _, sh := range s.shards() {
		stream := s.Scope.Stream()
		if sh.N > 1 {
			stream = sh.Stream()
		}
		err := s.JS.DeleteConsumer(ctx, stream, Durable(gen))
		if err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return err
		}
	}
	if _, err := s.Store.Pool.Exec(ctx, `DELETE FROM projection_shard_applied WHERE gen = $1`, gen); err != nil {
		return err
	}
	return s.Store.DropGeneration(ctx, gen)
}
