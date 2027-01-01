package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Place is a run as the cluster has it.
type Place struct {
	Job, ID   string
	State     State
	Reason    string
	Cancel    bool // it was told to stop
	StartedAt *time.Time
	EndedAt   *time.Time
}

// Cluster runs containers.
type Cluster interface {
	// List has every run that the cluster was given and hasn't forgotten.
	List(ctx context.Context) ([]Place, error)
	// Run gives it a run. One that it has already isn't an error.
	Run(ctx context.Context, job, id, data string) error
	// Cancel tells it to stop a run.
	Cancel(ctx context.Context, job, id string) error
}

// Runner has the cluster run what was started, and writes down how it goes.
// Several may run beside each other: each step can be done twice.
type Runner struct {
	Env     Env
	Cluster Cluster
	// Every is how often it looks at the cluster while something runs there. 0
	// means 2 s.
	Every time.Duration
}

// Run works until ctx ends.
func (rn *Runner) Run(ctx context.Context) error {
	every := rn.Every
	if every == 0 {
		every = 2 * time.Second
	}
	kv, err := rn.Env.kv(ctx)
	if err != nil {
		return err
	}
	w, err := kv.WatchAll(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = w.Stop() }()
	open := map[string]record{} // by key, what hasn't ended as far as we know
	loaded := false
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case en, ok := <-w.Updates():
			switch {
			case !ok:
				if err := ctx.Err(); err != nil { // which ends the watch as well
					return err
				}
				return errors.New("the watch of the runs has ended")
			case en == nil: // all that was there has been read
				loaded = true
			case en.Operation() != jetstream.KeyValuePut:
				delete(open, en.Key())
				continue
			default:
				r, err := parse(en)
				if err != nil {
					slog.ErrorContext(ctx, "job run", "err", err)
					continue
				}
				if r.State.Final() {
					delete(open, en.Key())
				} else {
					open[en.Key()] = r
				}
			}
			if !loaded || len(w.Updates()) > 0 {
				continue
			}
		case <-tick.C:
		}
		if loaded && len(open) > 0 {
			if err := rn.look(ctx, kv, open); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "job runs: trying again", "err", err)
			}
		}
	}
}

// look compares the open runs with what the cluster has.
func (rn *Runner) look(ctx context.Context, kv jetstream.KeyValue, open map[string]record) error {
	list, err := rn.Cluster.List(ctx)
	if err != nil {
		return fmt.Errorf("what runs: %w", err)
	}
	places := map[string]Place{}
	for _, p := range list {
		places[key(p.Job, p.ID)] = p
	}
	var errs []error
	for k, r := range open {
		var p *Place
		if at, ok := places[k]; ok {
			p = &at
		}
		next, err := rn.step(ctx, kv, r, p)
		switch {
		case errors.Is(err, errChanged):
			// The watch brings what it is now.
		case err != nil:
			errs = append(errs, fmt.Errorf("run %s of %s: %w", r.ID, r.Job, err))
		case next.State.Final():
			delete(open, k)
		default:
			open[k] = next
		}
	}
	return errors.Join(errs...)
}

// step takes one run on by what the cluster has of it, which is nothing if p is
// nil.
func (rn *Runner) step(ctx context.Context, kv jetstream.KeyValue, r record, p *Place) (record, error) {
	was := r
	switch {
	case p == nil && r.Placed:
		// Only a person removes one that hasn't ended.
		r.end(Failed, "it was removed from the cluster", nil)
		if r.CancelRequested {
			r.State, r.Reason = Canceled, ""
		}
	case p == nil && r.CancelRequested:
		// It never ran. Another runner that is just giving it to the cluster finds
		// out below.
		r.end(Canceled, "", nil)
	case p == nil:
		if err := rn.Cluster.Run(ctx, r.Job, r.ID, string(r.Data)); err != nil {
			return was, err
		}
		r.Placed = true
		err := write(ctx, kv, &r)
		if errors.Is(err, errChanged) {
			// Canceled just now, maybe by a runner that saw nothing in the cluster.
			if now, rerr := read(ctx, kv, key(r.Job, r.ID)); rerr == nil && now.State == Canceled {
				return now, rn.Cluster.Cancel(ctx, r.Job, r.ID)
			}
		}
		return r, err
	case p.State.Final():
		r.end(p.State, p.Reason, p.EndedAt)
		r.StartedAt = p.StartedAt
	default:
		if r.CancelRequested && !p.Cancel {
			if err := rn.Cluster.Cancel(ctx, r.Job, r.ID); err != nil {
				return was, err
			}
		}
		if r.State == p.State && r.Reason == p.Reason && r.Placed {
			return r, nil
		}
		r.State, r.Reason, r.StartedAt, r.Placed = p.State, p.Reason, p.StartedAt, true
	}
	if r.State.Final() {
		// First the event: if we end here, it is published again with the same id.
		if err := rn.Env.publishEnd(ctx, r); err != nil {
			return was, err
		}
		slog.InfoContext(ctx, "job run ended", "job", r.Job, "run", r.ID, "state", r.State, "reason", r.Reason)
	}
	return r, write(ctx, kv, &r)
}

func (r *record) end(s State, reason string, at *time.Time) {
	if at == nil {
		now := time.Now().UTC()
		at = &now
	}
	r.State, r.Reason, r.EndedAt = s, reason, at
}
