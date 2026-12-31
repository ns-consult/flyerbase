package commitlog

import (
	"context"
	"sync"
)

// maxHeads is how many requests for the stream's last sequence one Log has
// under way at a time. More than one, so that a lost reply doesn't hold up
// every read; few, so that reads that come at once share an answer.
const maxHeads = 2

// heads lets callers of Head that come at about the same time share a request.
type heads struct {
	mu   sync.Mutex
	next *head // not sent yet; nil if nobody waits for one
	sent int
}

type head struct {
	done chan struct{}
	seq  uint64
	err  error
}

// Head returns the stream's last sequence, as its leader has it: every write
// that was acknowledged before the call is at or below it. Calls share a
// request only if it is sent after each of them began.
func (l *Log) Head(ctx context.Context) (uint64, error) {
	l.heads.mu.Lock()
	h := l.heads.next
	if h == nil {
		h = &head{done: make(chan struct{})}
		l.heads.next = h
		if l.heads.sent < maxHeads {
			l.heads.sent++
			// The others still want the answer when this caller has gone.
			go l.askHeads(context.WithoutCancel(ctx))
		}
	}
	l.heads.mu.Unlock()
	select {
	case <-h.done:
		return h.seq, h.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// askHeads sends requests until nobody waits for one.
func (l *Log) askHeads(ctx context.Context) {
	for {
		l.heads.mu.Lock()
		h := l.heads.next
		l.heads.next = nil // whoever comes from here on needs a later one
		if h == nil {
			l.heads.sent--
		}
		l.heads.mu.Unlock()
		if h == nil {
			return
		}
		// Without a deadline, the client gives a request five seconds.
		if s, err := l.JS.Stream(ctx, l.names().Stream()); err != nil {
			h.err = err
		} else {
			h.seq = s.CachedInfo().State.LastSeq // asked for just now
		}
		close(h.done)
	}
}
