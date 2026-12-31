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
	JS    jetstream.JetStream
	Scope subject.Scope
	Store *Store
	// Indexes is the index file as it is now, looked at on every poll. nil means that
	// there is none: the indexes that others declared are built all the same.
	Indexes func() *query.IndexConfig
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
	// The indexes that every generation has, in one from an older version. They are
	// built beside the materializer too, or an upgrade would hold up every write.
	layouts := map[int]running{}
	defer func() {
		for _, r := range layouts {
			r.cancel()
			<-r.done
		}
		for _, r := range runs {
			r.cancel()
			<-r.done
		}
	}()
	stop := func(gen int) {
		if r, ok := layouts[gen]; ok {
			r.cancel()
			<-r.done
			delete(layouts, gen)
		}
		for k, r := range runs {
			if k.gen == gen {
				r.cancel()
				<-r.done
				delete(runs, k)
			}
		}
	}
	// Indexes are built beside all this: one can take minutes.
	ib := &IndexBuilder{Store: s.Store, Indexes: s.Indexes, Poll: poll, Logger: log}
	building := make(chan struct{})
	go func() {
		defer close(building)
		ib.Run(ctx)
	}()
	defer func() { <-building }()
	for {
		gens, err := s.Store.Generations(ctx)
		if err != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "projection supervisor: list generations", "err", err)
		}
		seen := map[int]bool{}
		for _, g := range gens {
			seen[g.Gen] = true
			switch g.State {
			case StateDropping:
				stop(g.Gen)
				if err := s.drop(ctx, g.Gen); err != nil && ctx.Err() == nil {
					log.WarnContext(ctx, "projection supervisor: drop", "generation", g.Gen, "err", err)
				} else {
					log.InfoContext(ctx, "projection generation dropped", "generation", g.Gen)
				}
			case StateActive, StateScratch:
				if _, ok := layouts[g.Gen]; !ok {
					lctx, cancel := context.WithCancel(ctx)
					done := make(chan struct{})
					go func() {
						defer close(done)
						s.ensureLayout(lctx, log, g.Gen, poll)
					}()
					layouts[g.Gen] = running{cancel, done}
				}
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
							log.ErrorContext(mctx, "materializer stopped", "generation", g.Gen, "shard", sh.K, "err", err)
						}
					}()
					runs[k] = running{cancel, done}
					log.InfoContext(mctx, "materializing projection generation", "generation", g.Gen, "shard", sh.K, "state", g.State, "live", g.Live)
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

// ensureLayout tries until the generation has the indexes that every one has.
func (s *Supervisor) ensureLayout(ctx context.Context, log *slog.Logger, gen int, wait time.Duration) {
	for {
		err := s.Store.EnsureLayout(ctx, gen)
		if err == nil || ctx.Err() != nil {
			return
		}
		log.WarnContext(ctx, "projection supervisor: indexes", "generation", gen, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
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
