package checker

import (
	"context"
	"slices"
	"sync"
)

// line lets only so many go on at the same time, such as the runs of checks that each need a
// pod. Of those that wait, the one with the lowest turn is the next, and of two with the
// same turn the one that has waited longer.
type line struct {
	mu      sync.Mutex
	at      int
	waiting []*inLine // in the order in which they go on
}

type inLine struct {
	turn int64
	next chan struct{} // closed once it is among those that go on
}

// wait returns once whoever calls it may go on, beside at most most-1 others. It calls done
// once it is through.
func (l *line) wait(ctx context.Context, most int, turn int64) (done func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.at < most { // then nobody waits
		l.at++
		l.mu.Unlock()
		return sync.OnceFunc(l.done), nil
	}
	me := &inLine{turn: turn, next: make(chan struct{})}
	i := slices.IndexFunc(l.waiting, func(w *inLine) bool { return w.turn > turn })
	if i < 0 {
		i = len(l.waiting)
	}
	l.waiting = slices.Insert(l.waiting, i, me)
	l.mu.Unlock()
	select {
	case <-me.next:
		return sync.OnceFunc(l.done), nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	i = slices.Index(l.waiting, me)
	if i >= 0 {
		l.waiting = slices.Delete(l.waiting, i, i+1)
	}
	l.mu.Unlock()
	if i < 0 { // it was its turn at that very moment
		l.done()
	}
	return nil, ctx.Err()
}

// done gives the place of one that is through to the next in line.
func (l *line) done() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.waiting) == 0 {
		l.at--
		return
	}
	close(l.waiting[0].next)
	l.waiting = slices.Delete(l.waiting, 0, 1)
}
