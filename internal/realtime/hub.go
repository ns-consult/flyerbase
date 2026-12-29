package realtime

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// hub is a gateway replica's one reader of the commit log. It keeps the
// most recent document events in memory, and every listener reads from it,
// so open listeners cost no JetStream consumers. A listener that needs
// older events than the hub holds (a resume from far back) gets a consumer
// of its own.
type hub struct {
	g      *Gateway
	max    int
	cancel context.CancelFunc

	mu      sync.Mutex
	buf     []step        // in log order
	size    int           // how many events buf holds
	changed chan struct{} // closed and replaced on every append
	from    uint64        // the hub has every document event after this
}

// logMsg is one document event from the log.
type logMsg struct {
	seq     uint64
	subject string
	data    []byte
}

// step is how a listener moves through the log: the events for it of one
// atomic batch, or one event that has no batch, and the position after them,
// the batch's end. Nothing in between is a state the database ever had, so
// a listener must not show one. A step without events says that the log has
// been looked at up to pos with nothing for the listener: its position moves
// there, so its syncs (and the resume token they carry) say how far it is
// consistent, not only its last event.
type step struct {
	events []logMsg
	pos    uint64
}

var errTooOld = errors.New("events no longer in the gateway's buffer")

// startHub reads a log stream (the database's, or shard sh's) from up to
// size events back, so that listeners whose snapshot lags the log head a
// little still find their events.
func startHub(g *Gateway, size int, sh subject.Shard) (*hub, error) {
	stream := g.Scope.Stream()
	if sh.N > 1 {
		stream = sh.Stream()
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &hub{g: g, max: size, cancel: cancel, changed: make(chan struct{})}
	s, err := g.JS.Stream(ctx, stream)
	if err != nil {
		cancel()
		return nil, err
	}
	info, err := s.Info(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	start := info.State.FirstSeq
	if last := info.State.LastSeq; last >= uint64(size) && last-uint64(size)+1 > start {
		start = last - uint64(size) + 1
	}
	if start == 0 {
		start = 1
	}
	h.from = start - 1
	if err := g.readLog(ctx, sh, start, h.append); err != nil {
		cancel()
		return nil, err
	}
	return h, nil
}

func (h *hub) stop() { h.cancel() }

// append adds a whole batch of events (or one on its own).
func (h *hub) append(ms []logMsg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buf = append(h.buf, step{events: ms, pos: ms[len(ms)-1].seq})
	h.size += len(ms)
	for h.size > h.max && len(h.buf) > 1 {
		h.from = h.buf[0].pos
		h.size -= len(h.buf[0].events)
		h.buf = slices.Delete(h.buf, 0, 1)
	}
	close(h.changed)
	h.changed = make(chan struct{})
}

// wait returns the steps after pos with events on subjects matching filter,
// waiting until there is at least one, or, when newer events matched none,
// one step without events to the position it has looked up to.
func (h *hub) wait(ctx context.Context, pos uint64, filter string) ([]step, error) {
	for {
		h.mu.Lock()
		if pos < h.from {
			h.mu.Unlock()
			return nil, errTooOld
		}
		i, _ := slices.BinarySearchFunc(h.buf, pos+1, func(s step, seq uint64) int { return cmp.Compare(s.pos, seq) })
		var out []step
		for _, s := range h.buf[i:] {
			if s = s.on(filter, pos); len(s.events) > 0 {
				out = append(out, s)
			}
		}
		// Everything up to the newest buffered event has been looked at.
		last := pos
		if n := len(h.buf); n > 0 {
			last = max(last, h.buf[n-1].pos)
		}
		changed := h.changed
		h.mu.Unlock()
		if len(out) > 0 {
			return out, nil
		}
		if last > pos {
			return []step{{pos: last}}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// on is the step with only its events after pos on subjects matching filter.
func (s step) on(filter string, pos uint64) step {
	var ms []logMsg
	for _, m := range s.events {
		if m.seq > pos && subjectMatches(filter, m.subject) && !subject.IsRestoredMark(m.subject) {
			ms = append(ms, m)
		}
	}
	return step{events: ms, pos: s.pos}
}

// subjectMatches is NATS subject matching: '*' is one token, '>' the rest.
func subjectMatches(filter, subj string) bool {
	for {
		ft, frest, fmore := strings.Cut(filter, ".")
		st, srest, smore := strings.Cut(subj, ".")
		switch {
		case ft == ">":
			return true
		case ft != "*" && ft != st:
			return false
		case !fmore || !smore:
			return fmore == smore
		}
		filter, subj = frest, srest
	}
}
