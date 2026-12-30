package commitlog

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
)

// A log that is written to all the time is never at the end that an
// AppendBatchAt has examined: some other write is always on its way. So a
// writer whose batch keeps being too early can ask all others of the log for a
// short hold. It goes over plain NATS, and nothing relies on it: a writer that
// misses it, or is of an older version, only makes the batch fail once more.
const (
	// maxHold is the longest hold, and what a writer waits at most.
	maxHold = 100 * time.Millisecond
	// Writers don't hold again for as long as they last did. So whatever is
	// asked for, they have half of the time.
)

// holds is what a log's writers have been asked for.
type holds struct {
	follow sync.Once
	mu     sync.Mutex
	from   time.Time
	until  time.Time
	rest   time.Time // no other hold begins before
	over   chan struct{}
}

func (h *holds) ask(d time.Duration) {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	held := now.Before(h.until)
	switch {
	case d <= 0 && held:
		h.until, h.rest = now, now.Add(now.Sub(h.from))
		close(h.over)
	case d <= 0, held, now.Before(h.rest):
	default:
		d = min(d, maxHold)
		h.from, h.until, h.rest = now, now.Add(d), now.Add(2*d)
		h.over = make(chan struct{})
	}
}

// wait returns when there is no hold, or ctx ends.
func (h *holds) wait(ctx context.Context) {
	h.mu.Lock()
	d, over := time.Until(h.until), h.over
	h.mu.Unlock()
	if d <= 0 {
		return
	}
	select {
	case <-time.After(d):
	case <-over:
	case <-ctx.Done():
	}
}

// Hold asks the log's other writers to begin no write for d, or, if d is 0, to
// go on. AppendBatchAt doesn't wait for it.
func (l *Log) Hold(d time.Duration) {
	// If it doesn't get there, they go on writing.
	_ = l.JS.Conn().Publish(l.names().Hold(), []byte(strconv.FormatInt(d.Milliseconds(), 10)))
}

// waitHold waits while another writer has asked for it.
func (l *Log) waitHold(ctx context.Context) {
	l.holds.follow.Do(func() {
		_, _ = l.JS.Conn().Subscribe(l.names().Hold(), func(m *nats.Msg) {
			if ms, err := strconv.ParseInt(string(m.Data), 10, 64); err == nil {
				l.holds.ask(time.Duration(min(ms, maxHold.Milliseconds())) * time.Millisecond)
			}
		})
	})
	l.holds.wait(ctx)
}
