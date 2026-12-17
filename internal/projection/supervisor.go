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
	// Poll is how often the generations table is read. Default 2 s.
	Poll   time.Duration
	Logger *slog.Logger
	// Archive and ArchivePrefix, if set, let new generations replay events
	// that the stream no longer holds (see Materializer.Archive).
	Archive       archive.Store
	ArchivePrefix string
	// OnStart, if set, is called with each materializer before it runs.
	OnStart func(*Materializer)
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
	runs := map[int]running{}
	defer func() {
		for _, r := range runs {
			r.cancel()
			<-r.done
		}
	}()
	stop := func(gen int) {
		if r, ok := runs[gen]; ok {
			r.cancel()
			<-r.done
			delete(runs, gen)
		}
	}
	for {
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
				if r, ok := runs[g.Gen]; ok {
					select {
					case <-r.done: // stopped on an error: start it again
						delete(runs, g.Gen)
					default:
						continue
					}
				}
				if err := s.Store.EnsureIndexes(ctx, g.Gen, s.Indexes, true); err != nil && ctx.Err() == nil {
					log.Warn("projection supervisor: indexes", "generation", g.Gen, "err", err)
				}
				m := &Materializer{JS: s.JS, Scope: s.Scope, Store: s.Store, Gen: g.Gen, Logger: log, StartSeq: g.StartSeq, StartTime: g.StartTime,
					Archive: s.Archive, ArchivePrefix: s.ArchivePrefix}
				if s.OnStart != nil {
					s.OnStart(m)
				}
				mctx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					if err := m.Run(mctx); err != nil {
						log.Error("materializer stopped", "generation", g.Gen, "err", err)
					}
				}()
				runs[g.Gen] = running{cancel, done}
				log.Info("materializing projection generation", "generation", g.Gen, "state", g.State, "live", g.Live)
			}
		}
		for gen := range runs {
			if !seen[gen] {
				stop(gen)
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
	err := s.JS.DeleteConsumer(ctx, s.Scope.Stream(), Durable(gen))
	if err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return err
	}
	return s.Store.DropGeneration(ctx, gen)
}
