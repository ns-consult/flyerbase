package archive

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	ageGauge, _ = meter.Float64ObservableGauge("flyerbase.archive.age", metric.WithUnit("s"),
		metric.WithDescription("How far the archive is behind its stream: time since it last held every event"))
	newestGauge, _ = meter.Float64ObservableGauge("flyerbase.archive.newest_event.timestamp", metric.WithUnit("s"),
		metric.WithDescription("When the newest archived event was written to the commit log, as a Unix time"))
)

// freshness is how far the archive reaches, in time.
type freshness struct {
	mu     sync.Mutex
	known  bool      // whether the archive has been read
	hw     uint64    // the highest archived sequence
	whole  time.Time // the archive holds every event stored until then
	newest time.Time // when hw was stored; zero if there is none or it can't be told
}

func (f *freshness) reached(hw uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.known, f.hw = true, hw
}

// look compares the archive with the stream. When it can't tell, whole stays
// as it is, so the age grows for as long as the store or the stream can't be
// read, or the stream was lost.
func (f *freshness) look(ctx context.Context, js jetstream.JetStream, stream string) error {
	f.mu.Lock()
	known, hw := f.known, f.hw
	f.mu.Unlock()
	if !known {
		return nil
	}
	now := time.Now()
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return err
	}
	last := s.CachedInfo().State.LastSeq
	if last < hw {
		return nil // lost, and to be restored (ErrBehindArchive)
	}
	whole := now
	if last > hw {
		m, err := s.GetMsg(ctx, hw+1, jetstream.WithGetMsgSubject(">"))
		switch {
		case err == nil:
			whole = m.Time
		case !errors.Is(err, jetstream.ErrMsgNotFound): // not found: all of them are deleted
			return err
		}
	}
	var newest time.Time
	if hw > 0 {
		switch m, err := s.GetMsg(ctx, hw); {
		case err == nil:
			newest = m.Time
		case !errors.Is(err, jetstream.ErrMsgNotFound):
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.whole = whole
	if !newest.IsZero() {
		f.newest = newest
	}
	return nil
}

// Keep runs the archiver until ctx is done, again after an error, and reports
// how far behind the stream the archive is. An archiver that can't start
// reports too: it counts from when it was first tried.
func (a *Archiver) Keep(ctx context.Context) {
	log := a.Logger
	if log == nil {
		log = slog.Default()
	}
	a.fresh.mu.Lock()
	a.fresh.whole = time.Now()
	a.fresh.mu.Unlock()
	attrs := metric.WithAttributes(attribute.String("stream", a.Stream()))
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		a.fresh.mu.Lock()
		defer a.fresh.mu.Unlock()
		o.ObserveFloat64(ageGauge, max(0, time.Since(a.fresh.whole).Seconds()), attrs)
		if !a.fresh.newest.IsZero() {
			o.ObserveFloat64(newestGauge, float64(a.fresh.newest.UnixMilli())/1000, attrs)
		}
		return nil
	}, ageGauge, newestGauge)
	if err != nil {
		log.ErrorContext(ctx, "archive: metrics", "stream", a.Stream(), "err", err)
	} else {
		defer func() { _ = reg.Unregister() }()
	}
	go func() {
		for {
			if err := a.fresh.look(ctx, a.JS, a.Stream()); err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "archive: can't tell how far behind it is", "stream", a.Stream(), "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
	}()
	for ctx.Err() == nil {
		if err := a.Run(ctx); err != nil {
			log.ErrorContext(ctx, "archiver stopped; restarting", "stream", a.Stream(), "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
}
